# Go REST microservices blog

Go: a huma v2 REST gateway and gRPC microservices (users, posts, comments, search, mailer) in one module, pgx and PostgreSQL behind PgBouncer, goose migrations, Redis, OpenSearch, a React web app. The API is REST (OpenAPI, huma).

This repository is one of four implementations of the same blog, with `react-nestjs-rest-microservices`, `react-nestjs-graphql-microservices` and `react-golang-graphql-microservices`. They keep the same behaviour,
limits and conventions, listed below. When you change one of them here, make the same change in the other three, or say why not.

## Layout

- `cmd/*`: the binaries: `api-gateway` and each `*-svc`
- `internal/gateway`: the REST gateway: `handlers_*.go`, `auth.go`, `errors.go` (error codes and messages), `limits.go` (input limits), the comment visibility filters in `handlers_comments.go` and `handlers_posts.go`
- `internal/platform`: what every service shares: `logging`, `telemetry`, `store`, `query`, `entitycache`, `grpcserver`, `grpcclient`, `health`
- `internal/mailer`: the mailer: `templates/*.html` and `templates/*.txt`
- `internal/search`: search-svc: the OpenSearch index (`index.json`, aliases), the indexer and the queries; `internal/platform/searchfeed`: the change feeds users, posts and comments serve it
- `proto`, `gen`: the .proto files (buf) and the Go code generated from them (`make proto`)
- `web-app`: React app; `src/app/limits.constants.ts` mirrors the gateway's limits

## Commands

- `make test`: unit tests with the race detector
- `make test-integration`: every test, against PostgreSQL, Redis and OpenSearch in Docker (Testcontainers; `TEST_OPENSEARCH_URL` to use your own); `internal/gateway/gateway_integration_test.go` covers every endpoint
- `make lint`, `make fmt`, `make vuln`: golangci-lint (`.golangci.yml`), buf lint and the web app's ESLint; formatting; govulncheck
- `make proto`, `make openapi`: regenerate the gRPC code, or the OpenAPI document and the web app's API types (CI fails when they are stale)
- `make docker-start`: the whole stack in Docker Compose

CI runs `go mod tidy`, golangci-lint, the race detector with the integration tests, govulncheck, buf lint and breaking-change checks, generated code and OpenAPI being current, the web app's lint, type check, tests and `npm audit --omit=dev --audit-level=high`, and a Compose smoke test. Dependabot opens weekly grouped updates for every ecosystem.

## Shared rules

### Input limits

The gateway refuses a longer value with `BAD_USER_INPUT`, and the web app's forms set the same `maxLength`/`max`:

| Field | Limit |
| ----- | ----- |
| name | 1 to 100 characters |
| email | at most 254 characters |
| password | 8 characters to 72 bytes (bcrypt reads 72 bytes at most: a longer password is refused, never cut short) |
| age | 0 to 150 |
| post title | 1 to 200 characters |
| post body | at most 20000 characters |
| comment | 1 to 2000 characters |
| search query | 1 to 200 characters |

### Drafts and their comments

- A draft (an unpublished post) is visible to its author only: to everyone else it does not exist (`NOT_FOUND`).
- The comments of a draft are visible to the post's author only. Comments carry their post's `postDraft` and `postAuthor`,
  and every read of comments (lists, counts, by id, a user's comments, the new-comment stream or subscription) filters by
  them. Unpublishing a post hides its comments (`setPostVisibility`) before the post changes; publishing shows them after.
- Commenting on a post the user cannot see is `BAD_USER_INPUT` ("Post not found."). After creating a comment the gateway
  checks the post again, in case it was unpublished meanwhile.
- Comments from before comments carried `postDraft` and `postAuthor` (they have no `postAuthor`) are brought in line with
  their posts by the gateway, in the background each time it starts; those of a post deleted meanwhile are deleted.

### Deletes cascade

- Deleting a post deletes its comments.
- Deleting an account deletes the comments on the user's posts, the user's comments, the user's posts, then the user;
  then it clears the auth cookies and revokes every session.
- A cascade step that fails after the main delete is logged with the ids, not returned to the client.

### Search

- One search operation (`GET /search` in the REST APIs, the `search` query in the GraphQL ones) over posts, comments and
  users, answered by search-svc from OpenSearch: an index versioned by its mapping (`blog-search-v<n>`) behind a read
  alias and a write alias, filled again and swapped in at once when the mapping changes.
- Users are found by name only: emails are never indexed.
- Every document carries `draft` and `owner` (a post: unpublished, its author; a comment: its post's `postDraft` and
  `postAuthor`), and a search matches drafts only for their owner. The gateway checks each record it returns again.
- users-svc, posts-svc and comments-svc record every change to a searchable field in a `search_outbox` table, from a
  trigger, in the change's own transaction, and serve it as a feed (`SearchFeedService`). search-svc indexes each change
  with its sequence as an external version and acknowledges only what it indexed, so no change is lost or applied out of
  order.
- Searches are rate limited per client address (120 a minute). While OpenSearch is down only search fails
  (`SERVICE_UNAVAILABLE`), and the gateway's readiness leaves search-svc out.
- Each OpenSearch request is a client span named after its operation and index, never with the query's text; the feeds'
  polls are not traced.

### Errors

- Clients see a stable `code` (`BAD_USER_INPUT`, `UNAUTHENTICATED`, `FORBIDDEN`, `NOT_FOUND`, `CONFLICT`,
  `TOO_MANY_REQUESTS`, `INTERNAL_SERVER_ERROR`, ...) and a message written for them, kept in one place in the gateway.
- Unexpected errors are logged with their stack and trace, and reach clients with no detail: `INTERNAL_SERVER_ERROR` in
  the REST APIs, "Unexpected error." with the request id in the GraphQL ones.
- Microservices answer with gRPC status codes (`INVALID_ARGUMENT`, `NOT_FOUND`, `ALREADY_EXISTS`, `UNAVAILABLE`...),
  which the gateway maps to the codes above.

### Logging

- Structured JSON in production (pino in NestJS, slog in Go), readable text in development.
- Every line of a request carries its request id (`x-request-id`, taken from the client when usable, else new, and sent
  back) and, when traced, `trace_id` and `span_id`.
- Passwords, tokens, cookies and authorization headers are redacted wherever they appear. The mailer never logs the
  recipient or the template data (it can hold a password reset link), and replaces every email address in an SMTP
  error (servers quote the recipient) before it is logged or recorded on a span.

### Tracing

- OpenTelemetry in every service, exported over OTLP; the W3C trace context crosses gRPC calls and pub/sub events, so a
  request is one trace from the gateway to every service it reaches.
- Live events carry their publisher's trace context in their JSON (`_traceContext`): publishing is a `send <topic>`
  producer span, and each delivery a `process <topic>` consumer span of the same trace, linked to the stream's or
  subscription's own; an event a filter drops is marked `messaging.event.filtered`.
- Redis commands are spans by name only, never their arguments.
- Spans name what was done, never personal data (no emails, passwords or tokens in attributes); sending a mail is a
  client span of its own (`smtp send`, with `app.mail.template`).

### Security

- Auth cookies are HttpOnly and SameSite=Strict, and Secure in production. An access token lasts 30 minutes and a
  refresh token 48 hours, each as long as its cookie; refresh tokens are single use, and carry no email. Changing the
  password or email revokes every session; a password reset revokes them again once the password has changed.
- CSRF: a request that changes data must be JSON or carry the CSRF header; CORS allows only the configured origins.
- Signups, logins, token refreshes and password reset requests are rate limited per client address, and reset requests
  per account too, with the same answer whether or not the account exists. Failed logins count per account and client
  address (10 in 15 minutes) and per account (100), reserved before the check and cleared by a successful login, so
  that someone else's wrong passwords do not lock the owner out.
- A user's email is theirs alone: everyone else sees their name and profile without it (`PublicUser` in the REST APIs,
  a null `email` in the GraphQL ones).
- Mail: one plain recipient per message, only the fields a template declares, `http(s)` links only, and a plain text
  alternative with every HTML mail.

### Code

- Comments say why, in full sentences; names say what.
- Type checks run TypeScript 7 (`@typescript/native`), named by its path as TypeScript 6 installs a `tsc` too. `typescript`
  is TypeScript 6's API (`@typescript/typescript6`), which typescript-eslint and the code generators still need.
- Every bug fix comes with a test that fails without it; new behaviour comes with tests at the level that shows it works
  (unit, integration or end to end).
- Generated files (gRPC code, OpenAPI or GraphQL schema, the web app's API types, proto docs) are committed and
  regenerated in the same change as their source.
- No build outputs or binaries in the repository.
