package gateway

import (
	"encoding/json"
	"log/slog"

	"context"
	"net/http"
	"reflect"
	"strconv"

	"github.com/redis/go-redis/v9"

	"github.com/danielgtaylor/huma/v2"
)

// The paths of the API's documentation, served outside production only.
const (
	DocsPath    = "/docs"
	OpenAPIPath = "/docs/openapi"
)

const apiDescription = "The API of the blog: accounts, posts and comments, with live posts and comments over Server-Sent Events.\n\n" +
	"- **Auth**: log in with `POST /auth/login`, which sets HTTP-only `" + AccessTokenCookie + "` and `" + RefreshTokenCookie + "` cookies. On `401`, call `POST /auth/refresh` once, then retry.\n" +
	"- **CSRF**: a request that changes data (`POST`, `PUT`, `PATCH`, `DELETE`) must be JSON (`content-type: application/json`) or carry an `x-csrf-protection` header.\n" +
	"- **Lists** are paged with cursors (`first`/`after`, `last`/`before`, from `pageInfo`), and take `q` (a search), and `where` and `orderBy` as JSON, in the style of Prisma Client's filters.\n" +
	"- **Errors** answer with an `Error` body: a `code` for programs, a `message` for people, and for unexpected errors the `requestId` to quote (also in every response's `x-request-id` header)."

// errorDescriptions describe the error responses.
var errorDescriptions = map[int]string{
	http.StatusBadRequest:          "Invalid input (BAD_USER_INPUT, BAD_REQUEST)",
	http.StatusUnauthorized:        "Not signed in, or the session has ended (UNAUTHENTICATED)",
	http.StatusForbidden:           "Another user's record, or a request that failed CSRF prevention (FORBIDDEN)",
	http.StatusNotFound:            "The record does not exist, or is not yours (NOT_FOUND)",
	http.StatusConflict:            "A conflicting change (CONFLICT)",
	http.StatusTooManyRequests:     "Too many attempts: retry after the Retry-After header (TOO_MANY_REQUESTS)",
	http.StatusInternalServerError: "An unexpected error, logged with the requestId (INTERNAL_SERVER_ERROR)",
	http.StatusServiceUnavailable:  "Search is down for a while: retry later (SERVICE_UNAVAILABLE)",
}

// errorDescriptionInvalidSession describes the 401 of the operations open to visitors: a request without an access
// token is a visitor's, so only one whose access token is invalid or has expired is answered 401 (see authenticate).
const errorDescriptionInvalidSession = "An access token cookie that is invalid or has expired: refresh the session, or send none to read as a visitor (UNAUTHENTICATED)"

// The security requirements of the operations.
var (
	signedIn           = []map[string][]string{{AccessTokenCookie: {}}}
	optionallySignedIn = []map[string][]string{{}, {AccessTokenCookie: {}}}
	withRefreshToken   = []map[string][]string{{RefreshTokenCookie: {}}}
)

// optional tells whether an operation is open to visitors, while it reads the access token when there is one.
func optional(op *huma.Operation) bool {
	return len(op.Security) > 1
}

// humaConfig is the configuration of the API: JSON only, with no $schema links in the responses, unknown query
// parameters refused, and Swagger UI outside production.
func (g *Gateway) humaConfig() huma.Config {
	config := huma.DefaultConfig("REST Blog API", "1.0.0")
	config.CreateHooks = nil
	config.SchemasPath = ""
	config.DocsRenderer = huma.DocsRendererSwaggerUI
	config.RejectUnknownQueryParameters = true
	config.OpenAPIPath = OpenAPIPath
	config.DocsPath = DocsPath

	if g.config.Environment.IsProduction() {
		config.OpenAPIPath = ""
		config.DocsPath = ""
	}

	config.Info.Description = apiDescription
	config.Tags = []*huma.Tag{
		{Name: "auth", Description: "Accounts and sessions"},
		{Name: "me", Description: "The signed-in user's account"},
		{Name: "users"},
		{Name: "posts"},
		{Name: "comments"},
		{Name: "search", Description: "Search over posts, comments and users"},
		{Name: "health", Description: "Probes"},
	}
	config.Components.SecuritySchemes = map[string]*huma.SecurityScheme{
		AccessTokenCookie:  {Type: "apiKey", In: "cookie", Name: AccessTokenCookie, Description: "Set by POST /auth/login and POST /auth/refresh"},
		RefreshTokenCookie: {Type: "apiKey", In: "cookie", Name: RefreshTokenCookie, Description: "Set by POST /auth/login and POST /auth/refresh"},
	}

	// Lists are never null
	huma.DefaultArrayNullable = false

	// Every error Huma answers itself (validation, a body that is not JSON or too large, ...) is an Error
	huma.NewError = newHumaError

	return config
}

// register adds an operation to the API. Its handler's errors reach clients as their own mistakes, or masked as
// "Unexpected error." (see mask); errorStatuses are the error responses it documents, besides 500.
func register[I, O any](g *Gateway, op huma.Operation, errorStatuses []int, handler func(context.Context, *I) (*O, error)) {
	if op.MaxBodyBytes == 0 {
		op.MaxBodyBytes = BodyLimit
	}

	g.errorStatuses[op.OperationID] = errorStatuses

	// The operations that read the access token check it first (see authenticate)
	for _, requirement := range op.Security {
		if _, ok := requirement[AccessTokenCookie]; ok {
			op.Middlewares = append(op.Middlewares, g.authenticate(optional(&op)))
		}
	}

	huma.Register(g.api, op, func(ctx context.Context, input *I) (*O, error) {
		output, err := handler(ctx, input)
		if err != nil {
			return nil, mask(ctx, g.logger, err, op.Path)
		}

		return output, nil
	})
}

// jsonParams are the query parameters whose values are JSON, with the schema of their value, by name.
var jsonParams = map[string]map[string]reflect.Type{
	"getUsers":        {"where": reflect.TypeFor[UserWhereInput](), "orderBy": reflect.TypeFor[[]UserOrderByInput]()},
	"getUserCount":    {"where": reflect.TypeFor[UserWhereInput]()},
	"getPosts":        {"where": reflect.TypeFor[PostWhereInput](), "orderBy": reflect.TypeFor[[]PostOrderByInput]()},
	"getMyPosts":      {"where": reflect.TypeFor[PostWhereInput](), "orderBy": reflect.TypeFor[[]PostOrderByInput]()},
	"getUserPosts":    {"where": reflect.TypeFor[PostWhereInput](), "orderBy": reflect.TypeFor[[]PostOrderByInput]()},
	"getPostCount":    {"where": reflect.TypeFor[PostWhereInput]()},
	"getComments":     {"where": reflect.TypeFor[CommentWhereInput](), "orderBy": reflect.TypeFor[[]CommentOrderByInput]()},
	"getPostComments": {"where": reflect.TypeFor[CommentWhereInput](), "orderBy": reflect.TypeFor[[]CommentOrderByInput]()},
	"getUserComments": {"where": reflect.TypeFor[CommentWhereInput](), "orderBy": reflect.TypeFor[[]CommentOrderByInput]()},
	"getCommentCount": {"where": reflect.TypeFor[CommentWhereInput]()},
}

// finishOpenAPI completes the document once every operation is registered: the JSON query parameters are described
// by the schema of their value, and the error responses by the Error schema, with what each status means.
func (g *Gateway) finishOpenAPI() {
	registry := g.api.OpenAPI().Components.Schemas
	errorSchema := registry.Schema(reflect.TypeFor[Error](), true, "Error")

	for _, item := range g.api.OpenAPI().Paths {
		for _, op := range []*huma.Operation{item.Get, item.Post, item.Put, item.Patch, item.Delete} {
			if op == nil {
				continue
			}

			for _, param := range op.Parameters {
				if valueType, ok := jsonParams[op.OperationID][param.Name]; ok {
					// Param has no content field: it goes in as an extension, which the document inlines
					if param.Extensions == nil {
						param.Extensions = map[string]any{}
					}

					param.Extensions["content"] = map[string]*huma.MediaType{"application/json": {Schema: registry.Schema(valueType, true, "")}}
					param.Schema = nil
				}
			}

			delete(op.Responses, "default")
			delete(op.Responses, "422")

			for _, status := range append(g.errorStatuses[op.OperationID], http.StatusInternalServerError) {
				description := errorDescriptions[status]
				if status == http.StatusUnauthorized && optional(op) {
					description = errorDescriptionInvalidSession
				}

				op.Responses[strconv.Itoa(status)] = &huma.Response{
					Description: description,
					Content:     map[string]*huma.MediaType{"application/json": {Schema: errorSchema}},
				}
			}
		}
	}
}

// OpenAPIDocument is the API's OpenAPI document, as JSON, built without any configuration or backend.
func OpenAPIDocument() ([]byte, error) {
	g, err := New(Config{ //nolint:gosec // placeholders: the document needs no secrets
		Environment:        "production",
		AccessTokenSecret:  "-",
		RefreshTokenSecret: "-",
		PasswordResetURL:   "http://localhost/reset-password",
	}, slog.New(slog.DiscardHandler), redis.NewClient(&redis.Options{}), Clients{})
	if err != nil {
		return nil, err
	}

	return json.MarshalIndent(g.OpenAPI(), "", "  ")
}
