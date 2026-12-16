// Package gateway is the REST API of the blog: it serves the web app's HTTP requests (JSON, cookies, Server-Sent
// Events) by calling the microservices over gRPC, and keeps the state of sessions and rate limits in Redis.
package gateway

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	commentsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/comments/v1"
	mailerv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/mailer/v1"
	postsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/posts/v1"
	searchv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/search/v1"
	usersv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/users/v1"
)

// Clients are the gRPC clients of the microservices.
type Clients struct {
	Users    usersv1.UserServiceClient
	Posts    postsv1.PostServiceClient
	Comments commentsv1.CommentServiceClient
	Mailer   mailerv1.MailerServiceClient
	Search   searchv1.SearchServiceClient
	// Health are the health clients of the microservices, by name (users, posts, ...), for the readiness probe. Not
	// search-svc's: the gateway serves everything else while search is down.
	Health map[string]healthpb.HealthClient
}

// Gateway is the REST API.
type Gateway struct {
	config    Config
	logger    *slog.Logger
	clients   Clients
	api       huma.API
	mux       *http.ServeMux
	handler   http.Handler
	auth      *Auth
	limiter   *RateLimiter
	resets    *PasswordResets
	passwords *Passwords
	mailer    *Mailer
	bus       *EventBus
	streams   *Streams
	expander  *Expander
	trust     TrustProxy

	// errorStatuses are the error statuses each operation documents (besides 500), by operation id.
	errorStatuses map[string][]int
}

// New is the gateway of a configuration, with its Redis client and the clients of the microservices.
func New(config Config, logger *slog.Logger, client redis.UniversalClient, clients Clients) (*Gateway, error) {
	resetURL, err := ParsePasswordResetURL(config.PasswordResetURL)
	if err != nil {
		return nil, err
	}

	trust, err := ParseTrustProxy(config.TrustProxy)
	if err != nil {
		return nil, err
	}

	g := &Gateway{
		config:        config,
		logger:        logger,
		clients:       clients,
		mux:           http.NewServeMux(),
		auth:          NewAuth(client, config),
		limiter:       &RateLimiter{redis: client, logger: logger},
		resets:        &PasswordResets{redis: client, url: resetURL},
		passwords:     &Passwords{},
		mailer:        &Mailer{client: clients.Mailer, logger: logger},
		bus:           NewEventBus(client, string(config.Environment)+":events:", logger),
		streams:       NewStreams(logger),
		expander:      &Expander{users: clients.Users, posts: clients.Posts},
		trust:         trust,
		errorStatuses: map[string][]int{},
	}

	g.api = humago.New(g.mux, g.humaConfig())

	g.registerHealth()
	g.registerAuth()
	g.registerMe()
	g.registerUsers()
	g.registerPosts()
	g.registerComments()
	g.registerSearch()
	g.finishOpenAPI()

	g.mux.HandleFunc("/", g.notFound)

	// The span of a request is named after its route (GET /posts/{id}), which the mux finds below the middleware
	handler := otelhttp.RouteMiddleware(g.mux)
	handler = withListParams(handler)
	handler = withCSRF(handler)
	handler = withCORS(ParseOrigins(config.CORSOrigins), handler)
	handler = securityHeaders(config.Environment.IsProduction(), handler)
	handler = withRequest(logger, trust, handler)
	g.handler = otelhttp.NewHandler(handler, "api-gateway",
		otelhttp.WithRouteTracking(),
		// Probes are not traced: they come every few seconds and say nothing about the users' requests
		otelhttp.WithFilter(func(r *http.Request) bool { return r.URL.Path != "/healthz" && r.URL.Path != "/readyz" }),
		// The trace context of a request continues the caller's trace only when it comes from a trusted proxy (the
		// Gateway API's data plane, a mesh). From anyone else it starts a new trace, linked to the one it claims: a
		// client must not pick the trace ids, nor force sampling, of the services' spans.
		otelhttp.WithPublicEndpointFn(func(r *http.Request) bool { return !trust.TrustsPeer(r) }),
	)

	return g, nil
}

// ServeHTTP serves the API.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) { g.handler.ServeHTTP(w, r) }

// OpenAPI is the API's OpenAPI document.
func (g *Gateway) OpenAPI() *huma.OpenAPI { return g.api.OpenAPI() }

// Shutdown ends the event streams, so that the HTTP server's shutdown need not wait for them.
func (g *Gateway) Shutdown() { g.streams.Close() }

// Wait waits for the mails being sent, once the HTTP server has shut down.
func (g *Gateway) Wait() { g.mailer.Wait() }

// notFound answers the requests that no operation takes: 405 for a path that other methods have, 404 otherwise.
func (g *Gateway) notFound(w http.ResponseWriter, r *http.Request) {
	var allowed []string

	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		probe := r.Clone(r.Context())
		probe.Method = method

		if _, pattern := g.mux.Handler(probe); pattern != "/" && pattern != "" {
			allowed = append(allowed, method)
		}
	}

	if len(allowed) > 0 {
		w.Header().Set("Allow", strings.Join(allowed, ", "))
		writeError(w, r, apiError(CodeMethodNotAllowed, "Method "+r.Method+" is not allowed on "+r.URL.Path))

		return
	}

	writeError(w, r, apiError(CodeNotFound, "Cannot "+r.Method+" "+r.URL.Path))
}
