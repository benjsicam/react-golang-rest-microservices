# Project-wide tasks for the Go services, the web app and the local stack.
# Run `make help` to list them.

SHELL := /bin/bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

# The steps of `start` must run in order, even under `make -j`.
.NOTPARALLEL:

# The tools, at the versions CI uses. `make tools` installs them into $(GOBIN) (or $(go env GOPATH)/bin).
BUF_VERSION            ?= v1.76.0
GOLANGCI_LINT_VERSION  ?= v2.16.0
PROTOC_GEN_GO_VERSION  ?= v1.36.12
PROTOC_GEN_GRPC_VERSION ?= v1.6.2
GOVULNCHECK_VERSION    ?= latest

GOBIN ?= $(shell go env GOPATH)/bin
export PATH := $(GOBIN):$(PATH)

SERVICES := api-gateway users-svc posts-svc comments-svc mailer-svc search-svc

.PHONY: help
help: ## List the available targets
	@grep -E '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}'

.PHONY: tools
tools: ## Install buf, the protoc plugins, golangci-lint and govulncheck
	go install github.com/bufbuild/buf/cmd/buf@$(BUF_VERSION)
	go install google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION)
	go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@$(PROTOC_GEN_GRPC_VERSION)
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)

.PHONY: proto
proto: ## Lint the .proto files and regenerate the Go code in gen/
	buf lint
	buf format --write
	buf generate

.PHONY: build
build: ## Build every service into bin/
	@for service in $(SERVICES); do \
		echo "==> $$service"; \
		CGO_ENABLED=0 go build -trimpath -o "bin/$$service" "./cmd/$$service"; \
	done

.PHONY: test
test: ## Run the unit tests, with the race detector and coverage
	go test -race -coverprofile=coverage.out ./...

.PHONY: test-integration
test-integration: ## Run every test, the integration ones included (PostgreSQL and Redis in Docker, via Testcontainers)
	go test -race -tags integration -coverprofile=coverage.out ./...

.PHONY: lint
lint: ## Lint the Go code, the .proto files and the web app
	golangci-lint run ./...
	buf lint
	cd web-app && npm run lint

.PHONY: fmt
fmt: ## Format the Go code and the .proto files
	golangci-lint fmt ./...
	buf format --write

.PHONY: vuln
vuln: ## Check the Go dependencies for known vulnerabilities
	govulncheck ./...

.PHONY: openapi
openapi: ## Write the gateway's OpenAPI document to api/openapi.json and regenerate the web app's API types
	go run ./cmd/api-gateway openapi > api/openapi.json
	cd web-app && npm run codegen

.PHONY: web-install
web-install: ## Install the web app's npm dependencies
	cd web-app && npm ci

.PHONY: web-dev
web-dev: ## Run the web app's dev server on http://localhost:5173, with /api forwarded to the gateway on :3000
	cd web-app && npm run dev

.PHONY: docker-build
docker-build: ## Build the Docker images
	docker compose build

.PHONY: docker-start
docker-start: ## Start all containers with Docker Compose (the web app on http://localhost:8080)
	docker compose up

.PHONY: docker-teardown
docker-teardown: ## Stop and remove the containers
	docker compose down

.PHONY: start
start: docker-build docker-start ## Build the images, then run everything in Docker

.PHONY: jwt-secret
jwt-secret: ## Print a random secret for the JWT_*_SECRET variables
	@openssl rand -base64 32
