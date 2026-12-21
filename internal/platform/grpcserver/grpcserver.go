// Package grpcserver serves a service's gRPC API: with the id of each request in its context and logs, one log line
// per call, panics recovered, errors turned into statuses (see rpcerr), OpenTelemetry tracing (a span per call, in
// the caller's trace, with the request id and the causes of server errors), the health service, and server reflection
// outside production.
package grpcserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"runtime/debug"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc/filters"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"

	searchv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/search/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/health"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/logging"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/rpcerr"
)

// Config is where the server listens, from GRPC_HOST and GRPC_PORT.
type Config struct {
	Host string `env:"GRPC_HOST" envDefault:"0.0.0.0"`
	Port string `env:"GRPC_PORT" envDefault:"50051"`
}

// Address is the host and port to listen on.
func (c Config) Address() string { return net.JoinHostPort(c.Host, c.Port) }

// ShutdownTimeout is how long calls in flight get to finish once the service is asked to stop.
const ShutdownTimeout = 20 * time.Second

// Options are the parts of a server.
type Options struct {
	Logger *slog.Logger
	// Health is the readiness check of the health service.
	Health health.Checker
	// Services are the names of the gRPC services the server serves, which the health service reports on.
	Services []string
	// Reflection is whether the server describes its API (for grpcurl and the like): outside production.
	Reflection bool
}

// New is a gRPC server with the services' interceptors and the health service. register adds the service's own.
func New(options Options, register func(*grpc.Server)) *grpc.Server {
	server := grpc.NewServer(
		// A span per call, joined to the caller's trace (W3C Trace Context in the metadata), but for the background
		// calls (see Traced).
		grpc.StatsHandler(otelgrpc.NewServerHandler(otelgrpc.WithFilter(Traced))),
		grpc.ChainUnaryInterceptor(unaryInterceptor(options.Logger)),
		grpc.ChainStreamInterceptor(streamInterceptor(options.Logger)),
		// Clients reconnect every few minutes, so that the replicas an autoscaler adds get a share of the calls of
		// clients that were already connected (a Kubernetes Service balances connections, not calls)
		grpc.KeepaliveParams(keepalive.ServerParameters{MaxConnectionAge: 5 * time.Minute, MaxConnectionAgeGrace: 30 * time.Second}),
	)

	healthpb.RegisterHealthServer(server, health.NewServer(options.Health, options.Services...))
	register(server)

	if options.Reflection {
		reflection.Register(server)
	}

	return server
}

// Serve serves on the address until ctx ends, then stops gracefully: calls in flight get ShutdownTimeout to finish.
func Serve(ctx context.Context, server *grpc.Server, address string, logger *slog.Logger) error {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address)
	if err != nil {
		return err
	}

	errs := make(chan error, 1)

	go func() { errs <- server.Serve(listener) }()

	logger.InfoContext(ctx, "gRPC server listening", slog.String("address", listener.Addr().String()))

	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}

	stopped := make(chan struct{})

	go func() {
		server.GracefulStop()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(ShutdownTimeout):
		server.Stop()
	}

	if err := <-errs; err != nil && !errors.Is(err, grpc.ErrServerStopped) {
		return err
	}

	return nil
}

// withRequestID is the context of a call, with the request id that came in its metadata (or a new one).
func withRequestID(ctx context.Context) context.Context {
	var id string

	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if values := md.Get(logging.RequestIDKey); len(values) > 0 {
			id = values[0]
		}
	}

	return logging.WithRequestID(ctx, logging.NewRequestID(id))
}

// recovered turns a panic into an INTERNAL error, logged with its stack.
func recovered(ctx context.Context, logger *slog.Logger, method string, err *error) {
	if value := recover(); value != nil {
		logger.ErrorContext(ctx, "Call panicked", slog.String("method", method), slog.Any("panic", value), slog.String("stack", string(debug.Stack())))
		// The span gets the panic itself: finish only sees the INTERNAL status that replaces it
		trace.SpanFromContext(ctx).RecordError(fmt.Errorf("panic: %v", value), trace.WithStackTrace(true))
		*err = status.Error(codes.Internal, rpcerr.MsgInternal)
	}
}

// Traced is whether a call gets a span: not the calls that come every few seconds whatever users do, health checks
// (the kubelet's, the gateway's readiness probe) and search-svc reading the search feed, which would drown the traces
// that matter. search-svc traces the feed's changes it indexes itself.
var Traced = filters.Not(filters.Any(filters.HealthCheck(), filters.FullMethodName(searchv1.SearchFeedService_ListSearchChanges_FullMethodName)))

// isBackground is whether a method is one of those that Traced leaves out.
func isBackground(method string) bool {
	return strings.HasPrefix(method, "/grpc.health.v1.") || method == searchv1.SearchFeedService_ListSearchChanges_FullMethodName
}

// finish turns err into a status, and logs the call: at "debug" for health checks and search feed reads, "warn" for the caller's mistakes
// and "error", with the original error, for anything else, which the call's span records too (the status the caller
// gets hides it). Requests and responses are never logged: they hold personal data.
func finish(ctx context.Context, logger *slog.Logger, method string, start time.Time, err error) error {
	s := rpcerr.FromError(err)
	code := s.Code()

	attrs := []slog.Attr{
		slog.String("method", method),
		slog.String("code", code.String()),
		slog.Float64("durationMs", float64(time.Since(start).Microseconds())/1000),
	}

	level := slog.LevelInfo

	switch {
	case code == codes.OK && isBackground(method):
		level = slog.LevelDebug
	case code == codes.OK:
	case rpcerr.IsClientError(code):
		level = slog.LevelWarn
	default:
		level = slog.LevelError
		attrs = append(attrs, logging.Err(err))

		trace.SpanFromContext(ctx).RecordError(err)
	}

	logger.LogAttrs(ctx, level, "gRPC call", attrs...)

	return s.Err()
}

func unaryInterceptor(logger *slog.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, request any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (response any, err error) {
		ctx = withRequestID(ctx)
		start := time.Now()

		defer func() { err = finish(ctx, logger, info.FullMethod, start, err) }()
		defer recovered(ctx, logger, info.FullMethod, &err)

		return handler(ctx, request)
	}
}

type serverStream struct {
	grpc.ServerStream

	ctx context.Context
}

func (s *serverStream) Context() context.Context { return s.ctx }

func streamInterceptor(logger *slog.Logger) grpc.StreamServerInterceptor {
	return func(service any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
		ctx := withRequestID(stream.Context())
		start := time.Now()

		defer func() { err = finish(ctx, logger, info.FullMethod, start, err) }()
		defer recovered(ctx, logger, info.FullMethod, &err)

		return handler(service, &serverStream{ServerStream: stream, ctx: ctx})
	}
}
