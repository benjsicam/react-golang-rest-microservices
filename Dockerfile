# syntax=docker/dockerfile:1

# One image per service, all from this file: docker build --build-arg SERVICE=users-svc .
# SERVICE is one of api-gateway, users-svc, posts-svc, comments-svc, mailer-svc or search-svc.

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build

ARG SERVICE
ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH

WORKDIR /src

COPY go.mod go.sum ./

RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY gen ./gen
COPY internal ./internal
COPY cmd ./cmd

# A static binary: the runtime image has no libc, shell or package manager
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    test -n "${SERVICE}" && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
      -ldflags="-s -w -X github.com/benjsicam/react-golang-rest-microservices/internal/platform/service.Version=${VERSION}" \
      -o /out/service ./cmd/${SERVICE}

FROM gcr.io/distroless/static-debian13:nonroot

COPY --from=build /out/service /service

USER nonroot:nonroot

ENTRYPOINT ["/service"]
