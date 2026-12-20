# React + Go REST Microservices

A full-stack blogging app in one repository: a [React](https://react.dev/) web app, a REST API gateway with an [OpenAPI](https://www.openapis.org/) document generated from its code, and [gRPC](https://grpc.io/) microservices, all written in [Go](https://go.dev/) on the back end. It is meant for learning and as a starting point for new projects.

## Features

- **Web app**: a React single-page app built with [Vite](https://vite.dev/): sign up, log in, reset a forgotten password, manage the account, and write, edit and comment on posts, with new posts and comments appearing live.
- **REST API gateway**: code first with [Huma](https://huma.rocks/) on the standard library's `net/http`: the Go types of the operations are the single source of the request validation and the OpenAPI 3.1 document (Swagger UI included), with live updates over server-sent events, embedding of related records with one lookup per page, Prisma-style filtering and sorting, and cursor pagination.
- **Search**: one `GET /search` over posts, comments and authors (by name, never by email) with [OpenSearch](https://opensearch.org/): ranked by relevance or date, typo tolerant, with `"exact phrases"`, `-exclusions` and alternatives, highlighted matches, filters by type, author and date, and cursor pages. Drafts and their comments are found by their author only. The index follows every change through a transactional outbox, so a write is never lost on its way to it.
- **gRPC microservices**: users, posts, comments, search and mail, each its own binary with its own PostgreSQL database, behind [Protocol Buffers](https://protobuf.dev/) contracts managed with [buf](https://buf.build/).
- **Security**: HTTP-only cookie auth with rotating refresh tokens, CSRF and CORS protection, Redis-backed rate limits, request validation and limits, and error masking.
- **Operations**: structured JSON logs (`log/slog`) with request and trace ids across services, distributed tracing with [OpenTelemetry](https://opentelemetry.io/) through an OpenTelemetry Collector to [Jaeger](https://www.jaegertracing.io/), gRPC and HTTP health checks, PgBouncer connection pooling and a Redis read cache.
- **Delivery**: unit tests and end-to-end integration tests against real PostgreSQL and Redis ([Testcontainers](https://golang.testcontainers.org/)), [golangci-lint](https://golangci-lint.run/), [GitHub Actions](https://github.com/features/actions) CI, distroless images, Docker Compose for local runs, and [Kustomize](https://kustomize.io/) manifests deployed to dev, staging and prod.

## Tech Stack

| Layer | Technologies |
| --- | --- |
| Web app | React, Vite, [TanStack Query](https://tanstack.com/query), [React Router](https://reactrouter.com/), [openapi-typescript](https://openapi-ts.dev/) and [openapi-fetch](https://openapi-ts.dev/openapi-fetch/), nginx |
| API gateway | Go, [Huma v2](https://huma.rocks/) (code-first OpenAPI 3.1 and validation) on `net/http`, [golang-jwt](https://github.com/golang-jwt/jwt), [rs/cors](https://github.com/rs/cors), server-sent events |
| Microservices | Go, [grpc-go](https://github.com/grpc/grpc-go), Protocol Buffers with [buf](https://buf.build/), [pgx](https://github.com/jackc/pgx), [goose](https://github.com/pressly/goose) (migrations), `html/template` and [go-mail](https://github.com/wneessen/go-mail) |
| Data | [PostgreSQL](https://www.postgresql.org/), [PgBouncer](https://www.pgbouncer.org/), [Redis](https://redis.io/) with [go-redis](https://github.com/redis/go-redis), [OpenSearch](https://opensearch.org/) 3 with [opensearch-go](https://github.com/opensearch-project/opensearch-go) |
| Observability | `log/slog` (JSON, or [tint](https://github.com/lmittmann/tint) for a terminal), OpenTelemetry traces over OTLP (HTTP, gRPC, pgx, Redis and SMTP instrumented), the [OpenTelemetry Collector](https://opentelemetry.io/docs/collector/), [Jaeger](https://www.jaegertracing.io/) v2 |
| Tooling | [golangci-lint](https://golangci-lint.run/) v2, [govulncheck](https://go.dev/doc/security/vuln/), [testify](https://github.com/stretchr/testify), [Testcontainers](https://golang.testcontainers.org/), [miniredis](https://github.com/alicebob/miniredis), [caarlos0/env](https://github.com/caarlos0/env), GNU Make; ESLint and Vitest for the web app |
| Delivery | Docker ([distroless](https://github.com/GoogleContainerTools/distroless) static images), Docker Compose, [Mailpit](https://mailpit.axllent.org), GitHub Actions, GitHub Container Registry, Kubernetes with Kustomize |

## Contents

- [Getting Started](#getting-started)
- [Project Structure](#project-structure)
- [Architecture](#architecture)
- [Layers](#layers)
- [Logging, Tracing and Errors](#logging-tracing-and-errors)
- [Distributed Tracing](#distributed-tracing)
- [Health Checks](#health-checks)
- [Testing](#testing)
- [Deployment](#deployment)
- [License](#license)

## Getting Started

### Prerequisites

1. [Docker](https://www.docker.com/) with Docker Compose
2. GNU Make (preinstalled on macOS and most Linux distributions; on Windows, use WSL)
3. To work on the code: [Go](https://go.dev/dl/) 1.27 or later, and [Node.js](https://nodejs.org/) 26 or later for the web app

### Running

1. In the project's root folder, run `make start`. It builds the Docker images and starts everything with Docker Compose.

2. The web app then runs on [http://localhost:8080](http://localhost:8080), the REST API on [http://localhost:3000](http://localhost:3000), and its documentation, Swagger UI, on [http://localhost:3000/docs](http://localhost:3000/docs), where every operation can be tried (log in with `POST /auth/login` first: the cookies then go with the other calls). The OpenAPI document itself is at [`/docs/openapi.json`](http://localhost:3000/docs/openapi.json) and [`/docs/openapi.yaml`](http://localhost:3000/docs/openapi.yaml), and committed as [`api/openapi.json`](api/openapi.json).

   Mailpit catches every email the app sends: read them on [http://localhost:8025](http://localhost:8025). Password reset links lead to the web app.

   Jaeger shows the trace of every request, across the gateway and the microservices, on [http://localhost:16686](http://localhost:16686) (see [Distributed Tracing](#distributed-tracing)).

3. To work on the web app with hot reload, keep the stack running and run `make web-install web-dev`: the Vite dev server on [http://localhost:5173](http://localhost:5173) forwards `/api` to the gateway on port 3000 (or `GATEWAY_URL`).

4. To call the API from another client, send JSON (`content-type: application/json`) or add an `x-csrf-protection` header to a request that changes data (see [Security](#security)), and keep the cookies it answers with. With `curl`: `curl -c cookies -b cookies -H 'content-type: application/json' -d '{"email":"jane@example.com","password":"..."}' http://localhost:3000/auth/login`, then `curl -b cookies http://localhost:3000/me`.

5. Run `make docker-teardown` to stop and remove the containers.

### Make Targets

Run `make help` to list them.

| Target | What it does |
| --- | --- |
| `make tools` | Installs buf, protoc-gen-go, protoc-gen-go-grpc, golangci-lint and govulncheck at the versions CI uses |
| `make proto` | Lints and formats the `.proto` files and regenerates the Go code in `gen/` |
| `make build` | Builds every service into `bin/` |
| `make test` | Runs the unit tests with the race detector and coverage |
| `make test-integration` | Runs every test, the integration ones included (PostgreSQL and Redis start in Docker) |
| `make lint` | Lints the Go code, the `.proto` files and the web app |
| `make fmt` | Formats the Go code and the `.proto` files |
| `make vuln` | Checks the Go dependencies for known vulnerabilities |
| `make openapi` | Writes the gateway's OpenAPI document to `api/openapi.json` and regenerates the web app's API types |
| `make web-install`, `make web-dev` | Installs the web app's dependencies; runs its dev server on port 5173, forwarding `/api` to the gateway |
| `make docker-build`, `make docker-start`, `make docker-teardown` | Builds the images; starts the stack; stops and removes it |
| `make start` | Builds the images and starts the stack |
| `make jwt-secret` | Prints a random secret for the `JWT_*_SECRET` variables |

## Project Structure

```text
.
├── cmd/                     # One main package per binary
│   ├── api-gateway/         # The REST API (also: `openapi` prints the document, `healthcheck` probes it)
│   ├── users-svc/           # Accounts and credentials
│   ├── posts-svc/           # Posts
│   ├── comments-svc/        # Comments
│   ├── search-svc/          # Keeps the OpenSearch index current and answers searches
│   └── mailer-svc/          # Renders and sends account emails over SMTP
├── internal/
│   ├── gateway/             # The REST gateway: operations, auth, rate limits, events, OpenAPI
│   ├── users/ posts/ comments/   # The gRPC services and their SQL migrations
│   ├── mailer/              # Templates (html/template) and the SMTP sender
│   ├── search/              # The index (mapping, aliases), the indexer and the search queries
│   └── platform/            # Shared: config, logging, tracing, gRPC server and client, health, Postgres,
│                            # the Prisma-style query translator, the entity cache, the search change feeds,
│                            # error mapping, test helpers
├── proto/                   # Protocol Buffers contracts (buf module)
├── gen/                     # Go code generated from proto/ by `make proto` (committed)
├── api/openapi.json         # The gateway's OpenAPI document (generated by `make openapi`, committed)
├── web-app/                 # React + Vite single-page app, served by nginx
├── k8s/                     # Kustomize base (with the OpenTelemetry Collector), a Jaeger component, and
│                            # dev, staging and prod overlays
├── docs/                    # Diagrams
├── .github/workflows/       # CI, Kubernetes manifest checks and deployment
├── Dockerfile               # One multi-stage build for every Go service (--build-arg SERVICE=...)
├── docker-compose.yaml      # Runs the whole stack locally
└── Makefile                 # Project-wide tasks (`make help` lists them)
```

## Architecture

The web app talks only to the REST API gateway, which exposes the microservices behind it as one API of resources. The gateway calls the gRPC microservices, whose services and messages are defined with [Protocol Buffers](https://protobuf.dev/) in `proto/` (package `blog.<service>.v1`, linted and checked for breaking changes with buf). Each microservice fulfills its requests, whether they are database operations or calls to other systems such as an SMTP server.

### Architecture Diagram

![Architecture Diagram](docs/img/archi-diagram.png)

This architecture implements the following microservice design patterns:

1. [Microservice Architecture](https://microservices.io/patterns/microservices.html)
2. [Subdomain Decomposition](https://microservices.io/patterns/decomposition/decompose-by-subdomain.html)
3. [Externalized Configuration](https://microservices.io/patterns/externalized-configuration.html)
4. [Remote Procedure Invocation](https://microservices.io/patterns/communication-style/rpi.html)
5. [API Gateway](https://microservices.io/patterns/apigateway.html)
6. [Database per Service](https://microservices.io/patterns/data/database-per-service.html)

### Data Model

The API's resources are users, posts and comments, and the relations between them.

![Data Model](docs/img/graph-model.png)

1. Users write both posts and comments (`/users/{id}/posts`, `/users/{id}/comments`, and the signed-in user's `/me/posts`).
2. A post is authored by a user, and comments can be submitted on it (`/posts/{id}/comments`).
3. A comment is authored by a user and belongs to a post.

A record names its relations by id (`authorId`, `postId`); `expand` embeds them instead (see [Embedding related records](#embedding-related-records)).

## Layers

### Web Layer

`web-app/` is a single-page blog built with React and Vite: sign up, log in and out, forgot and reset password, the account (profile, email, password, deletion), the feed of published posts with title search, a post with its comments, writing, editing, drafting and deleting posts, editing and deleting comments, and each author's page. New posts and comments appear live, through the gateway's `post-added` and `comment-added` event streams.

- **Same origin.** The app calls the API under `/api` on its own origin, so the `SameSite=Strict` auth cookies go with every request and no CORS is needed. The Vite dev server, nginx (Docker Compose) and the Kubernetes HTTPRoute forward `/api/...` to the gateway's `/...`, event streams included.
- **Typed calls.** [openapi-typescript](https://openapi-ts.dev/) turns [`api/openapi.json`](api/openapi.json) into `web-app/src/api/generated/openapi.ts`, and [openapi-fetch](https://openapi-ts.dev/openapi-fetch/) types every call against it: a path, parameter, body or response that the gateway does not have fails the type check. CI fails when either file is out of date; after changing the gateway's API, run `make openapi`.
- **Sessions.** A request refused with `UNAUTHENTICATED` (401) triggers one `POST /auth/refresh`, however many failed together (a refresh token works only once), and is sent again.
- **Data.** TanStack Query caches the results; lists load a page at a time with the pages' cursors, and ask for the authors with `expand=author`.
- **Serving.** The image is nginx-unprivileged: non-root, read-only root filesystem, a Content-Security-Policy that allows only the app's own origin, hashed assets cached for a year and `index.html` revalidated on every visit.

### API Layer

`internal/gateway/` is the REST API, served by `cmd/api-gateway`. It listens for client requests and calls the right microservices to fulfill them.

| Resource | Operations |
| --- | --- |
| Auth | `POST /auth/signup`, `/auth/login`, `/auth/refresh`, `/auth/logout`, `/auth/forgot-password`, `/auth/reset-password` |
| The signed-in user | `GET`, `PATCH` and `DELETE /me`, `PUT /me/email`, `PUT /me/password`, `GET /me/posts` |
| Users (signed-in users only) | `GET /users`, `/users/count`, `/users/{id}`, `/users/{id}/posts`, `/users/{id}/comments` |
| Posts | `GET` and `POST /posts`, `GET /posts/count`, `GET`, `PATCH` and `DELETE /posts/{id}`, `GET /posts/{id}/comments` |
| Comments | `GET` and `POST /comments`, `GET /comments/count`, `GET`, `PATCH` and `DELETE /comments/{id}` |
| Event streams | `GET /posts/events` (`post-added`), `GET /posts/{id}/comments/events` (`comment-added`) |
| Health | `GET /healthz`, `GET /readyz` |

#### Code-first OpenAPI

Each operation is registered with [Huma](https://huma.rocks/) as a Go function whose input and output types declare its path, query and body parameters, with their validation in struct tags (`format:"email"`, `minLength:"8"`, `format:"uuid"`, ...). The same types are the single source of the request validation and the [OpenAPI 3.1](https://spec.openapis.org/oas/v3.1.0) document:

- **Validation.** Bodies and query strings are validated against their schemas before a handler runs, and anything they do not declare is refused (`additionalProperties: false`, unknown query parameters refused), with HTTP 400 and one message per invalid field.
- **Document.** Every operation has its summary, parameters, body, responses (each error response with the shared `Error` schema) and the cookies it needs. Outside production the gateway serves it with Swagger UI at `/docs`, as JSON at `/docs/openapi.json` and as YAML at `/docs/openapi.yaml`.
- **Committed.** `api-gateway openapi` prints the document without any configuration or backend; `make openapi` writes it to [`api/openapi.json`](api/openapi.json) and regenerates the web app's types. CI fails when the committed document no longer matches the code, so a change to the API shows in review as a diff of that file.

#### Lists, Filtering and Sorting

Lists answer a page: `{ "data": [...], "pageInfo": { "startCursor", "endCursor", "hasNextPage", "hasPreviousPage" } }`. Page forward with `first` and `after` (the previous page's `endCursor`), or back with `last` and `before` (mixing the two directions, or `last` without `before`, is refused with 400); pages hold 1 to 100 records, 25 by default. `q` searches the main text field (`name`, `title` or `text`), case-insensitively.

Each email has one account: users-svc keeps a unique index on it, so two signups racing for one email get `Email taken` for the second. Drafts are private: `GET /posts`, `/posts/count`, `/posts/{id}` and `/users/{id}/posts` show a draft only to its author (sign-in is optional there). The comments of a draft are its author's alone too, including those left while it was published: the comment lists, counts, `/comments/{id}` and the `comment-added` stream leave them out for everyone else, and they come back when the post is published again. comments-svc keeps, on each comment, whether its post is a draft and who wrote it; the gateway updates them when a post is published or unpublished (`SetPostVisibility`), and brings comments written before comments-svc kept them in line with their posts, in the background each time it starts, which takes one query once none is left. A user's email is shown only to themselves, on `/me`.

`where` and `orderBy` filter and sort, as JSON in the query string, in the style of [Prisma Client](https://www.prisma.io/docs/orm/reference/prisma-client-reference#filter-conditions-and-operators)'s inputs. The counts take `q` and `where` too:

```http
GET /posts?first=10&where={"published":{"equals":true},"title":{"contains":"go","mode":"insensitive"}}&orderBy=[{"createdAt":"desc"}]
```

Each model has its own `*WhereInput` (`AND`, `OR`, `NOT` and a filter per field: `StringFilter`, `UuidFilter`, `IntFilter`, `BoolFilter` or `DateTimeFilter`) and `*OrderByInput`, validated like a body and described in the OpenAPI document; a filter nests at most 10 levels. Scoping that the gateway adds, such as the author in `/me/posts`, is combined with the client's `where` using `AND`. The gateway passes them on as JSON in the `blog.common.v1.Query` message, and the services translate them into parameterized SQL (`internal/platform/query`): every field is checked against an allow-list of columns and types, values are always bind parameters, and pagination is keyset (cursor) based. An invalid filter is answered with `INVALID_ARGUMENT`, which the gateway shows as `BAD_USER_INPUT`.

#### Embedding Related Records

`expand=author` (and `expand=post` for comments) embeds the related records instead of their ids, on lists, single records, writes and event streams alike (`expand=author,post` or `expand=author&expand=post`). The related records of a whole page are looked up together with the services' `BatchGet*` calls, so a page costs one call per relation, not one per record (the N+1 problem). Nothing is kept between requests, so a record is never shown as it was before a change.

#### Event Streams

The gateway announces new records over [server-sent events](https://html.spec.whatwg.org/multipage/server-sent-events.html), which browsers read with `EventSource`:

- `GET /posts/events`: a `post-added` event for each post published (created published, or a draft published).
- `GET /posts/{id}/comments/events`: a `comment-added` event for each comment on that post.

Each event's `data` is the record as JSON, with `expand` applied. The gateway asks clients to reconnect after 3 seconds (`retry`) and sends a comment every 25 seconds to keep idle connections open through proxies. Events go through Redis pub/sub, so a client connected to any gateway replica gets the events of every replica. Streams end when the gateway shuts down, before the HTTP server waits for the requests in flight.

#### Security

- **CSRF**: a request that changes data (`POST`, `PUT`, `PATCH`, `DELETE`) must be JSON (`content-type: application/json`) or carry an `x-csrf-protection` header (any value), or it is refused with 403 before its body is read. Browsers send neither cross-site without a CORS preflight.
- **CORS**: only the origins in `CORS_ORIGINS` (comma-separated, e.g. `https://app.example.com`) may call the API from a browser, with credentials. None by default.
- **Cookies**: `HttpOnly`, `SameSite=Strict`, and `Secure` when `APP_ENV=production`. The OpenAPI document declares them as the `access-token` and `refresh-token` security schemes.
- **Tokens**: HS256 JWTs with issuer and audience. Access tokens last 30 minutes and refresh tokens 48 hours. Each login starts a session in Redis that holds its one valid refresh token; refreshing replaces it, so each works once, and a token used a second time (a copy, possibly stolen) revokes its session. Logging out revokes the session.
- **Forgotten password**: `POST /auth/forgot-password` always answers 202, before the account is even looked up, so that neither the answer nor its timing tells whether an email has an account. The link carries a 256-bit random token that Redis keeps only as a SHA-256 hash; it works once, for 30 minutes, and a newer link, a password change or an email change revokes it. Resetting the password revokes every session and access token of the account.
- **Email or password change**: revokes every session and every access token of the account at once, on every device, through a per-account token version in Redis that each token carries (`ver` claim) and every authenticated request checks. The session that made the change gets new cookies.
- **Passwords**: bcrypt (cost 10), at least 8 characters. Logins to unknown emails compare against a dummy hash, so the response time does not reveal which accounts exist.
- **Rate limits** (Lua scripts in Redis, shared by every replica): login 50 attempts per client address, and failed logins only: 10 per account and address, and 100 per account from every address, per 15 minutes; signup 10 per address per hour; refresh 120 per address per 15 minutes; email and password changes together 10 per account per 15 minutes; forgot-password 10 per address and 3 per account per hour; reset-password 20 per address per 15 minutes; search 120 per address per minute. Over a limit, the API answers 429 with `Retry-After`. Behind a proxy, set `TRUST_PROXY` (a hop count such as `1`, or the proxies' addresses or CIDRs) so that the client's address is taken from `X-Forwarded-For`.
- **Limits**: request bodies up to 1 MiB; pages of 1 to 100 records; `where` and `orderBy` nested at most 10 levels.
- **Errors**: every error has the same JSON body, the `Error` schema: `{ "statusCode", "code", "message", "requestId"? }`. Errors the client caused show their own message; anything else is answered 500 with `Unexpected error.` and the request's id, and logged in full.
- **Production** (`APP_ENV=production`): no Swagger UI and no OpenAPI document served, and a Content-Security-Policy on top of the security headers every response has.

### Microservice Layer

`users-svc`, `posts-svc` and `comments-svc` each own one part of the data model and its database; `search-svc` owns the search index; `mailer-svc` sends email. Each is a small `main` package in `cmd/` around a gRPC service in `internal/`, started by `internal/platform/service`: configuration from the environment, logging, tracing, migrations, the connection pool, the cache and the gRPC server, stopped in order on `SIGTERM`. Ownership checks (only its author may edit a post or comment) are made by the services, from the `actor_id` the gateway sends.

#### Mail

The gateway emails users about what happens to their account, through `mailer-svc`, which renders an `html/template` template with a plain-text alternative (in `internal/mailer/templates`) and sends it over SMTP with [go-mail](https://github.com/wneessen/go-mail):

| Action | Template | To |
| --- | --- | --- |
| `POST /auth/signup` | `welcome` | the new account |
| `POST /auth/forgot-password` | `password-reset` (the reset link) | the account, if the email has one |
| `POST /auth/reset-password`, `PUT /me/password` | `password-changed` | the account |
| `PUT /me/email` | `email-changed` and `email-changed-previous` | the new address and the previous one |
| `PATCH /me` | `profile-updated` (the fields that changed) | the account |

Emails never hold up or fail the user's action: the gateway sends them after answering, and an email that cannot be sent is logged with its template and the reason, never with the address or the data. `mailer-svc` sends only its known templates, to a single address, with the fields each template declares, and escapes what users typed. SMTP is configured with `SMTP_HOST`, `SMTP_PORT`, `SMTP_SECURE` (`true` for TLS from the start, usually port 465; otherwise STARTTLS, port 587), `SMTP_USER`, `SMTP_PASS` and `MAIL_FROM`.

#### Search

`GET /search?q=...` searches posts, comments and users with [OpenSearch](https://opensearch.org/), through `search-svc`:

| Parameter | Meaning | Default |
| --- | --- | --- |
| `q` | What to look for, 1 to 200 characters: words (each must match, misspellings forgiven, the last one as a prefix while typing), `"exact phrases"`, `-excluded` words, `this \| that` for either, and `prefix*` | required |
| `type` | `post`, `comment` or `user`, repeated or comma separated | all three |
| `author` | Only what this user wrote (a user id) | anyone |
| `from`, `to` | Only what was created from this time, and before that one (RFC 3339) | any time |
| `sort` | `relevance`, or `newest` first | `relevance` |
| `first`, `after` | Page size (1 to 50) and the cursor of the last result already read | 20 |

Each result has its `type`, its `score`, a `cursor`, its `highlights` (the matching parts of the title, body, text or name, as a list of parts with `match` set on the matches, so a client never has to render HTML) and the record itself as `post`, `comment` or `user`, with the author embedded; the page has `totalCount` and `pageInfo`. Users are found by name only: emails are never indexed. Over 120 searches per minute from one client address, the API answers 429; while OpenSearch is unreachable, 503 `SERVICE_UNAVAILABLE`, and every other route keeps working.

- **Visibility.** Every indexed record carries whether it is a draft and who may see it: a post its author, a comment the author of its post. Searches match drafts only for that user, and the gateway checks again each record it returns, as it does for every read.
- **Never losing a change.** users-svc, posts-svc and comments-svc record each change to a searchable field in a `search_outbox` table, from a database trigger, in the transaction of the change itself. Each serves its outbox as a change feed (`SearchFeedService`); search-svc reads the feeds every second (`SEARCH_POLL_INTERVAL_MS`), loads each changed record from the database, indexes it with its change number as an external version (so an older change never overwrites a newer one, and indexing twice is harmless), and only then acknowledges the changes, which deletes them. A change made while search-svc or OpenSearch is down waits in the outbox. Every replica of search-svc can follow the feeds at once.
- **Reindexing.** The index is versioned (`blog-search-v1`), behind a read alias (`blog-search`) and a write alias. When search-svc starts with a mapping version the cluster does not have yet, it creates the new index, points the write alias at it, has every service queue all its records again, and swaps the read alias over in one step once they are indexed, so searches use the old index until the new one is full. The same happens when the index is missing, such as on a new cluster. A version is marked filled (in its mapping's `_meta`) only once every record is in, so a fill cut short, by a service that was down or a restart, starts over at the next start.
- **Configuration.** `OPENSEARCH_URL` (`http://localhost:9200`), `OPENSEARCH_USERNAME`, `OPENSEARCH_PASSWORD`, `SEARCH_INDEX` (`blog-search`), and `USERS_SVC_URL`, `POSTS_SVC_URL` and `COMMENTS_SVC_URL` for the feeds.

### Persistence Layer

[PostgreSQL](https://www.postgresql.org/) is the database, reached with [pgx](https://github.com/jackc/pgx) and plain SQL. Each database-backed service owns its own database, with its migrations as SQL files embedded in its binary (`internal/<service>/migrations`), applied by [goose](https://github.com/pressly/goose) when the service starts, under an advisory lock so that replicas don't race. Set `DB_MIGRATE=false` to run them separately instead. Ids are UUIDv7, so new records sort by time and index well.

The services read the connection from `DATABASE_URL`, or build it from `DB_HOST`, `DB_PORT`, `DB_USERNAME`, `DB_PASSWORD`, `DB_DATABASE` and `DB_SCHEMA`.

#### Connection Pooling

[PgBouncer](https://www.pgbouncer.org/) sits between the services and PostgreSQL, in transaction pooling mode, so many service replicas share a small, capped number of server connections. pgx's prepared statements work through it (PgBouncer 1.21+, `max_prepared_statements`).

| Variable | Points at | Used by |
| --- | --- | --- |
| `DB_HOST`/`DB_PORT` (or `DATABASE_URL`) | PgBouncer | the pgx pool at runtime |
| `DB_DIRECT_HOST`/`DB_DIRECT_PORT` (or `DIRECT_DATABASE_URL`) | PostgreSQL | the migrations, which hold a session-level lock |

Docker Compose runs one pooler per database; Kubernetes runs a `pgbouncer` Deployment (see [k8s/README.md](k8s/README.md#connection-pooling)).

#### Caching

users-svc, posts-svc and comments-svc cache their records by id in Redis, for `CACHE_TTL_SECONDS` (300 by default): `Get*` and `BatchGet*` read through it, a batch with one `MGET` and one database query for the misses. These are the reads made most: the gateway looks up the signed-in user on every authenticated request, and the authors and posts it embeds.

- **Writes** mark the records they change in Redis before writing (for 60 seconds, renewed after the write); a marked record is neither served from the cache nor cached again, so a read that started before a write cannot cache what it read, on any replica.
- **Failures.** Reads fail open: while Redis is down or slow (500 ms), they read the database. Writes that change cached records fail closed (`UNAVAILABLE`), so that Redis coming back can never serve a record from before them.
- **Not cached, on purpose:** the password hash (read only by `FindUser`, from the database, for logins and password checks), the gateway's revocation state, and lists and counts.
- **Separate Redis.** The cache uses a Redis of its own, bounded with `maxmemory` and `allkeys-lru`, without persistence. The gateway's Redis must never evict (`noeviction`): an evicted token version would make revoked tokens valid again. Keys are prefixed with the service and a version (`users-svc:user:v1:<id>`).

## Logging, Tracing and Errors

Every service logs with `log/slog`: one JSON object per line on stdout, with the level, the time, the service's name, the host, the request id and, when the request is traced, its `trace_id`, `span_id` and `trace_flags`.

| Variable | Values | Default |
| --- | --- | --- |
| `APP_ENV` | `production`, `development`, or anything else (`test`) | `production` |
| `LOG_LEVEL` | `fatal`, `error`, `warn`, `info`, `debug`, `trace`, `silent` | `info` |
| `LOG_FORMAT` | `json`, or `pretty` for a terminal | `pretty` when `APP_ENV=development`, `json` otherwise |
| `GRPC_TIMEOUT_MS` (gateway) | Deadline of each call to a microservice, in milliseconds | `10000` |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | An OTLP endpoint, such as the OpenTelemetry Collector (and the other standard `OTEL_*` variables: see [Distributed Tracing](#distributed-tracing)) | unset: no spans exported |

- **Request ids**: the gateway takes the id from an `X-Request-Id` header when it is usable (up to 128 letters, digits and `._:-`), or makes one, answers it in the `X-Request-Id` response header and sends it to the microservices in the `x-request-id` gRPC metadata, so every log line of a request, in every service, carries the same `requestId`.
- **Tracing**: with `OTEL_EXPORTER_OTLP_ENDPOINT` set, every service exports OpenTelemetry traces (see [Distributed Tracing](#distributed-tracing)), and every log line written while handling a request names its trace and span, so the logs of a trace and the trace of a log line are one search away.
- **Gateway**: one line per HTTP request once it is answered (method, path, client address, status, duration), at `warn` for 4xx and `error` for 5xx; the health probes are not logged.
- **Microservices**: one line per gRPC call (method, status, duration), at `debug` for health checks and the reads of the search change feeds, which search-svc makes every second. Requests and responses are never logged.
- **Redaction**: passwords, tokens, cookies and authorization headers are replaced with `[Redacted]` wherever they appear in a log line.
- **Errors**: the microservices answer every error with a gRPC status (an invalid query `INVALID_ARGUMENT`, a missing record `NOT_FOUND`, a duplicate `ALREADY_EXISTS`, a missing related record `FAILED_PRECONDITION`, a serialization failure `ABORTED`, an unreachable database `UNAVAILABLE`, anything else `INTERNAL`), with their own messages, never the database's.
- **Shutdown**: on `SIGTERM` the services stop taking requests, finish the ones in flight, and close their connections before exiting; a failure to start is logged at `fatal`, with exit status 1.

## Distributed Tracing

Every request is traced from the gateway to the database with [OpenTelemetry](https://opentelemetry.io/): one trace per request, across every service it reaches, viewed in [Jaeger](https://www.jaegertracing.io/).

```text
api-gateway ─┐
users-svc   ─┤
posts-svc   ─┼─(OTLP/gRPC)─> OpenTelemetry Collector ─(OTLP/gRPC)─> Jaeger (storage, query API, UI)
comments-svc─┤                memory limit, scrubbing,
search-svc  ─┤                batching, retries
mailer-svc  ─┘
```

**What is traced**

| Where | Spans | Notes |
| --- | --- | --- |
| Gateway, HTTP | One server span per request, named after its route (`GET /posts/{id}`), with the method, route, status and the request id (`app.request.id`) | `otelhttp`. The probes (`/healthz`, `/readyz`) are not traced. |
| gRPC, both ends | A client span in the gateway and a server span in the microservice for every call, with the method and status code | `otelgrpc` stats handlers. The trace context travels in the call's metadata (W3C `traceparent`). Health checks are not traced. Server errors record their cause on the span, which the caller's status hides. |
| PostgreSQL | One span per query (`SELECT`, `INSERT`, ...) with the statement and its placeholders, never the values, plus the wait for a pooled connection | `otelpgx`. Errors that are the caller's mistake (a taken email, invalid data) do not mark the span as failed. |
| Redis | One span per command or pipeline (`get`, `mget`, `evalsha`), in the gateway and the entity cache | `redisotel`, without the arguments (they hold sessions, reset tokens and cached personal data) or the code that sent them. Dialing, which the pool does outside any request, is not traced. |
| Live events | `send post-added` when a request publishes an event, and `process post-added` for each stream that sends it, in the publishing request's trace and linked to the stream's own | The event carries its trace context over Redis (`_traceContext`). An event a stream skips is marked `messaging.event.filtered`. |
| Mail | `render <template>` and `smtp send` (server address and port) in mailer-svc | Never the recipient or the template's data. |
| Search | In search-svc: one client span per OpenSearch request (`search blog-search`, `bulk blog-search-write`, `indices.create ...`; `db.system.name` `opensearch`), `index <type>` around each batch of changes it indexes (with the bulk request and the acknowledgment to the feed), and `prepare <index>` when it starts | Never the query's text or the documents. The reads of the change feeds, every second and mostly empty, are not traced. |

Every span carries the service's resource: `service.name`, `service.version`, `service.namespace` (`blog`), `service.instance.id`, `deployment.environment.name` (`APP_ENV`), the host, the process and the container, and in Kubernetes the pod, its UID, the node, the namespace and the deployment (`OTEL_RESOURCE_ATTRIBUTES`, from the downward API).

**Propagation.** W3C Trace Context and Baggage, over HTTP, gRPC and the live events. A request's trace context is continued only when it comes from a trusted proxy (`TRUST_PROXY`): from anyone else, the gateway starts a new trace and links it to the one the request claims, so clients cannot choose the trace ids or force sampling. The request id stays the handle a user quotes (`X-Request-Id`); search Jaeger by the `app.request.id` tag, or the logs by `requestId`, to find the trace.

**Sampling.** Head sampling in the services, by the standard `OTEL_TRACES_SAMPLER` and `OTEL_TRACES_SAMPLER_ARG`: `parentbased_traceidratio`, so a trace is kept or dropped as a whole, in every service. Docker Compose, dev and staging keep every trace; prod keeps 10% (`k8s/overlays/prod`). Log lines name the trace even when it was not sampled (`trace_flags` `00`), which still ties together the lines of one request across services.

**Configuration.** The standard OpenTelemetry variables:

| Variable | Meaning | Default |
| --- | --- | --- |
| `OTEL_EXPORTER_OTLP_ENDPOINT` (or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`) | Where spans go. Unset (and no `OTEL_TRACES_EXPORTER=otlp`, which exports to `localhost:4317`): none are recorded or exported, but trace context still flows from callers to the calls they make | unset |
| `OTEL_EXPORTER_OTLP_PROTOCOL` | `grpc` or `http/protobuf` (port 4318) | `grpc` |
| `OTEL_EXPORTER_OTLP_COMPRESSION`, `_HEADERS`, `_TIMEOUT`, `_INSECURE`, `_CERTIFICATE` | The exporter's connection | |
| `OTEL_TRACES_SAMPLER`, `OTEL_TRACES_SAMPLER_ARG` | Sampling | `parentbased_always_on` |
| `OTEL_BSP_*` | Batching in the services (queue size, batch size, delay) | SDK defaults |
| `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES` | Override or add resource attributes | |
| `OTEL_TRACES_EXPORTER=none` (or any list without `otlp`), `OTEL_SDK_DISABLED=true` | Turn export off | |

The services send their spans in batches, in the background: a slow or missing collector never slows or fails a request (export errors are logged at `warn`), and the spans still in memory are flushed on shutdown, for up to 5 seconds.

**The collector** ([k8s/base/otel-collector/config.yaml](k8s/base/otel-collector/config.yaml), which Docker Compose mounts too) stands between the services and the backend, so that changing backends, adding one, or changing what is kept is a change to its configuration, not to the services. It refuses data before it runs out of memory (`memory_limiter`; the services' exporters retry), deletes any credential header an instrumentation might capture, and batches, compresses and retries its exports to Jaeger.

**Jaeger** v2 receives OTLP from the collector. Docker Compose, dev and staging run it with in-memory storage ([k8s/components/jaeger](k8s/components/jaeger)); prod sends to a Jaeger with durable storage (see [k8s/README.md](k8s/README.md#tracing)).

## Health Checks

Every microservice implements the standard [gRPC health checking protocol](https://github.com/grpc/grpc/blob/master/doc/health-checking.md):

- The empty service name, or the service's own name (such as `blog.users.v1.UserService`), reports readiness: `SERVING` only when its database answers.
- The `liveness` service name reports that the process is up without touching the database.

The images have no shell: each binary has a `healthcheck` command, which Docker Compose uses. The Kubernetes manifests use native gRPC probes. The API gateway serves `GET /healthz` (liveness) and `GET /readyz`, which returns 200 only when every microservice reports `SERVING` and 503 with each service's status otherwise. search-svc is ready when OpenSearch answers, and the gateway's readiness leaves it out: while search is down, only `GET /search` fails.

## Testing

```bash
make test               # unit tests, with the race detector
make test-integration   # everything, against PostgreSQL, Redis and OpenSearch started in Docker by Testcontainers
```

- **Unit tests** cover the query translator (filters, sorting, cursors, SQL injection attempts), the entity cache (with miniredis), error mapping, logging and redaction, mail templates, and the gateway's filters, sessions and token rotation, rate limiter, password resets, CSRF, client addresses and error responses.
- **Integration tests** (`//go:build integration`) run each service over gRPC against a real PostgreSQL in a schema of its own, and the whole gateway end to end: the four services on in-memory gRPC connections, real databases, and every flow over HTTP: signup, login, sessions and refresh token reuse, profile, email and password changes, password resets from the mail sent, drafts, posts, comments, embedding, filters, pagination, live events, search, rate limits, CSRF and error responses. The search tests run search-svc against a real OpenSearch: relevance, typos, phrases, highlights, filters, paging, drafts, deletes, recovery from a deleted index, and the swap to a new index version. Set `TEST_DATABASE_URL`, `TEST_REDIS_ADDR` and `TEST_OPENSEARCH_URL` to use servers of your own instead of Docker.
- **Web app**: a Vitest suite that renders the whole app in jsdom, answering its API requests with fakes named by the operationIds of `api/openapi.json` (a request to a route the document does not have fails the test), with a 90% coverage gate.

[GitHub Actions](.github/workflows/ci.yml) runs golangci-lint, the unit and integration tests with the race detector, govulncheck, buf lint, format and breaking-change checks, checks that the generated code, the OpenAPI document and the web app's API types are current, tests and builds the web app, then builds the Docker Compose stack and waits for every health check to pass. [Another workflow](.github/workflows/k8s.yml) builds every Kustomize overlay and validates it with kubeconform.

## Deployment

Everything runs in containers. The root `Dockerfile` builds any of the Go services (`docker build --build-arg SERVICE=users-svc .`) into a static binary on a distroless image of about 12 MB, running as non-root; the web app has its own. The Docker Compose file runs the whole stack on any machine. For production, [k8s/](k8s/README.md) has Kustomize manifests with dev, staging and prod overlays, horizontal (CPU) and vertical (memory) autoscaling, and hardened pod settings.

### Continuous Delivery

The [Deploy workflow](.github/workflows/deploy.yml) starts when CI passes on `main` (or by hand from the Actions tab, for the tip of `main`):

1. It builds the seven images and pushes them to GitHub Container Registry as `ghcr.io/benjsicam/react-golang-rest-microservices/<service>`, tagged with the full commit SHA and `latest`, with signed build provenance (`gh attestation verify oci://<image>:<sha> -R benjsicam/react-golang-rest-microservices`).
2. It deploys to the `dev`, then `staging`, then `prod` [GitHub Environment](https://docs.github.com/actions/deployment/targeting-different-environments/using-environments-for-deployment): for each it [writes the secret files, pins every image to the commit and applies the Kustomize overlay](.github/workflows/deploy-environment.yml), then waits for every Deployment to roll out.

One-time setup in the repository's **Settings**:

- **Environments**: create `dev`, `staging` and `prod`. Limit their deployment branches to `main`, and add required reviewers to `staging` and `prod` so those rollouts wait for an approval.
- **Environment secrets**, in each of the three:

  | Secret | Contents |
  | --- | --- |
  | `KUBE_CONFIG` | A kubeconfig (plain YAML) for that cluster, ideally for a service account allowed to manage only that namespace |
  | `DATABASE_ENV` | The contents of `secrets/database.env` (see `k8s/overlays/<env>/secrets/database.env.example`) |
  | `CACHE_ENV` | The contents of `secrets/cache.env` |
  | `ENTITY_CACHE_ENV` | The contents of `secrets/entity-cache.env` (the read cache's own Redis) |
  | `JWT_ENV` | The contents of `secrets/jwt.env` |
  | `SMTP_ENV` | The contents of `secrets/smtp.env` |
  | `OPENSEARCH_ENV` | The contents of `secrets/opensearch.env` (the OpenSearch cluster search-svc indexes into) |

  An optional `APP_URL` environment variable is shown as the deployment's link.
- **Packages**: GitHub Container Registry packages start private. Either make the seven packages public, or give each namespace an image pull secret for `ghcr.io` and reference it from the service accounts.

## License

This project is licensed under the [MIT License](LICENSE).
