// The REST gateway: the API of the web app, in front of the microservices.
//
// Commands:
//
//	api-gateway              serves the API on HTTP_PORT
//	api-gateway openapi      prints the OpenAPI document (JSON), without any configuration or backend
//	api-gateway healthcheck  exits with status 0 when the gateway on HTTP_PORT is live (for Docker)
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"
	"google.golang.org/grpc"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	commentsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/comments/v1"
	mailerv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/mailer/v1"
	postsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/posts/v1"
	searchv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/search/v1"
	usersv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/users/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/gateway"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/app"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/grpcclient"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/logging"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/service"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/telemetry"
)

const name = "api-gateway"

// shutdownTimeout is how long requests in flight may take to finish after SIGTERM.
const shutdownTimeout = 20 * time.Second

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "openapi":
			printOpenAPI()

			return
		case "healthcheck":
			healthcheck()

			return
		}
	}

	config := service.Load[gateway.Config]()
	logger := logging.New(logging.Config{
		Service: name, Level: config.LogLevel, Format: config.LogFormat, Development: config.Environment.IsDevelopment(),
	}, os.Stdout)

	app.Run(logger, func(ctx context.Context) error { return run(ctx, config, logger) })
}

func run(ctx context.Context, config gateway.Config, logger *slog.Logger) error {
	shutdownTelemetry, err := telemetry.Setup(ctx, telemetry.Options{
		Service: name, Version: service.Version, Environment: string(config.Environment), Logger: logger,
	})
	if err != nil {
		return err
	}

	defer func() { _ = shutdownTelemetry(context.WithoutCancel(ctx)) }()

	client := redis.NewClient(&redis.Options{
		Addr:     net.JoinHostPort(config.RedisHost, config.RedisPort),
		Password: config.RedisPassword,
		// Fail a request quickly, rather than holding it, while Redis is unreachable
		DialTimeout:  2 * time.Second,
		ReadTimeout:  2 * time.Second,
		WriteTimeout: 2 * time.Second,
		MaxRetries:   1,
		// CLIENT MAINT_NOTIFICATIONS is for Redis Enterprise and Redis Cloud: other servers reject it on every new
		// connection, which shows up as a failed span in each trace that opens one
		MaintNotificationsConfig: &maintnotifications.Config{Mode: maintnotifications.ModeDisabled},
	})

	defer func() { _ = client.Close() }()

	if err := telemetry.InstrumentRedis(client); err != nil {
		return err
	}

	clients, closeClients, err := dial(config)
	if err != nil {
		return err
	}

	defer closeClients()

	api, err := gateway.New(config, logger, client, clients)
	if err != nil {
		return err
	}

	// Comments from before they carried their post's visibility, brought in line in the background. It ends before the
	// clients it calls are closed (the deferred calls run last first)
	backfillCtx, stopBackfill := context.WithCancel(ctx)
	backfilled := make(chan struct{})

	go func() {
		defer close(backfilled)

		api.RunCommentVisibilityBackfill(backfillCtx)
	}()

	defer func() {
		stopBackfill()
		<-backfilled
	}()

	server := &http.Server{
		Addr:              ":" + config.HTTPPort,
		Handler:           api,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
		BaseContext:       func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}

	served := make(chan error, 1)

	go func() {
		logger.Info("Gateway listening", slog.String("address", server.Addr), slog.String("version", service.Version))
		served <- server.ListenAndServe()
	}()

	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}

	logger.Info("Shutting down")

	// The event streams end first: the server's shutdown waits for every response
	api.Shutdown()

	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		return err
	}

	api.Wait()

	if err := <-served; !errors.Is(err, http.ErrServerClosed) {
		return err
	}

	return nil
}

// dial connects to the microservices.
func dial(config gateway.Config) (gateway.Clients, func(), error) {
	targets := map[string]string{
		"users":    config.UsersServiceURL,
		"posts":    config.PostsServiceURL,
		"comments": config.CommentsServiceURL,
		"mailer":   config.MailerServiceURL,
		"search":   config.SearchServiceURL,
	}

	conns := map[string]*grpc.ClientConn{}
	closeAll := func() {
		for _, conn := range conns {
			_ = conn.Close()
		}
	}

	for backend, target := range targets {
		conn, err := grpcclient.Dial(target, config.GRPCTimeout())
		if err != nil {
			closeAll()

			return gateway.Clients{}, nil, fmt.Errorf("%s: %w", backend, err)
		}

		conns[backend] = conn
	}

	clients := gateway.Clients{
		Users:    usersv1.NewUserServiceClient(conns["users"]),
		Posts:    postsv1.NewPostServiceClient(conns["posts"]),
		Comments: commentsv1.NewCommentServiceClient(conns["comments"]),
		Mailer:   mailerv1.NewMailerServiceClient(conns["mailer"]),
		Search:   searchv1.NewSearchServiceClient(conns["search"]),
		Health:   map[string]healthpb.HealthClient{},
	}

	for backend, conn := range conns {
		// The gateway is ready without search: only searches fail while it is down
		if backend != "search" {
			clients.Health[backend] = healthpb.NewHealthClient(conn)
		}
	}

	return clients, closeAll, nil
}

// printOpenAPI prints the API's OpenAPI document, which the web app's types are generated from.
func printOpenAPI() {
	document, err := gateway.OpenAPIDocument()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	fmt.Println(string(document))
}

// healthcheck exits with status 0 when the gateway on HTTP_PORT answers its liveness probe. Images have no shell or
// curl to probe it with.
func healthcheck() {
	port := os.Getenv("HTTP_PORT")
	if port == "" {
		port = "3000"
	}

	client := &http.Client{Timeout: 3 * time.Second}

	response, err := client.Get("http://127.0.0.1:" + port + "/healthz") //nolint:noctx,gosec // a one-off probe of a fixed local address
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	_ = response.Body.Close()

	if response.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "unhealthy:", response.Status)
		os.Exit(1)
	}
}
