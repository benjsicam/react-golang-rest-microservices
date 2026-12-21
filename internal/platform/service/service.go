// Package service starts a microservice: its configuration, logger, tracing, database (with its migrations), entity
// cache and gRPC server, and stops them in order on SIGTERM.
package service

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"time"

	"github.com/caarlos0/env/v11"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"
	"google.golang.org/grpc"

	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/app"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/grpcserver"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/health"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/logging"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/postgres"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/telemetry"
)

// Version is the version of the build, set by the linker (-X).
var Version = "dev"

// Config is the configuration that every service reads.
type Config struct {
	Environment app.Environment `env:"APP_ENV" envDefault:"production"`
	LogLevel    string          `env:"LOG_LEVEL"`
	LogFormat   string          `env:"LOG_FORMAT"`
	GRPC        grpcserver.Config
}

// CacheConfig is the entity cache's Redis, and how long it keeps records.
type CacheConfig struct {
	Host     string `env:"REDIS_HOST" envDefault:"localhost"`
	Port     string `env:"REDIS_PORT" envDefault:"6379"`
	Password string `env:"REDIS_PASSWORD"`
	TTL      int    `env:"CACHE_TTL_SECONDS" envDefault:"300"`
}

// TTLDuration is how long a record stays cached.
func (c CacheConfig) TTLDuration() time.Duration { return time.Duration(c.TTL) * time.Second }

// Logger is the logger of a service with this configuration.
func (c Config) Logger(name string) *slog.Logger {
	return logging.New(logging.Config{Service: name, Level: c.LogLevel, Format: c.LogFormat, Development: c.Environment.IsDevelopment()}, os.Stdout)
}

// Load reads the environment into config, and exits with status 1 when it is invalid.
func Load[T any]() T {
	config, err := env.ParseAs[T]()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Invalid configuration:", err)
		os.Exit(1)
	}

	return config
}

// Database is what a database-backed service gets to register its gRPC service with.
type Database struct {
	Pool   *pgxpool.Pool
	Schema string
	Redis  *redis.Client
	Cache  CacheConfig
	Logger *slog.Logger
}

// DatabaseService describes a service that owns a database.
type DatabaseService struct {
	// Name is the service's name, in its logs, traces and cache keys (such as users-svc).
	Name string
	// Services are its gRPC services' full names, which the health service reports on.
	Services []string
	// Migrations are its goose migrations.
	Migrations fs.FS
	// Register adds its gRPC service to the server.
	Register func(server *grpc.Server, database Database)
}

// databaseConfig is the configuration of a database-backed service.
type databaseConfig struct {
	Config

	Database postgres.Config
	Cache    CacheConfig
}

// RunDatabaseService runs a database-backed service until SIGTERM.
func RunDatabaseService(description DatabaseService) {
	config := Load[databaseConfig]()
	logger := config.Logger(description.Name)

	app.Run(logger, func(ctx context.Context) error {
		shutdown, err := telemetry.Setup(ctx, telemetry.Options{
			Service: description.Name, Version: Version, Environment: string(config.Environment), Logger: logger,
		})
		if err != nil {
			return err
		}

		defer func() { _ = shutdown(context.WithoutCancel(ctx)) }()

		if config.Database.Migrate {
			if err := postgres.Migrate(ctx, config.Database.MigrationURL(), description.Migrations, logger); err != nil {
				return err
			}
		}

		pool, schema, err := postgres.Connect(ctx, config.Database.PooledURL())
		if err != nil {
			return err
		}

		defer pool.Close()

		client := redis.NewClient(&redis.Options{
			Addr:         config.Cache.Host + ":" + config.Cache.Port,
			Password:     config.Cache.Password,
			DialTimeout:  time.Second,
			ReadTimeout:  500 * time.Millisecond,
			WriteTimeout: 500 * time.Millisecond,
			MaxRetries:   -1,
			// CLIENT MAINT_NOTIFICATIONS is for Redis Enterprise and Redis Cloud: other servers reject it on every new
			// connection, which shows up as a failed span in each trace that opens one
			MaintNotificationsConfig: &maintnotifications.Config{Mode: maintnotifications.ModeDisabled},
		})

		defer func() { _ = client.Close() }()

		if err := telemetry.InstrumentRedis(client); err != nil {
			return err
		}

		database := Database{Pool: pool, Schema: schema, Redis: client, Cache: config.Cache, Logger: logger}

		server := grpcserver.New(grpcserver.Options{
			Logger:     logger,
			Health:     func(ctx context.Context) error { return postgres.Ping(ctx, pool) },
			Services:   description.Services,
			Reflection: !config.Environment.IsProduction(),
		}, func(server *grpc.Server) { description.Register(server, database) })

		return grpcserver.Serve(ctx, server, config.GRPC.Address(), logger)
	})
}

// Healthcheck is the `healthcheck` command of a service's binary, for Docker: it exits with status 0 when the
// service on GRPC_PORT reports SERVING. Images have no shell or other probe.
func Healthcheck() {
	config := Load[Config]()

	if err := probe(config.GRPC.Port); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func probe(port string) error {
	ctx, cancel := context.WithTimeout(context.Background(), health.CheckTimeout+time.Second)
	defer cancel()

	return health.Probe(ctx, "127.0.0.1:"+port, "")
}

// Main runs the service, or its healthcheck command when the binary is called with "healthcheck".
func Main(run func()) {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		Healthcheck()

		return
	}

	run()
}
