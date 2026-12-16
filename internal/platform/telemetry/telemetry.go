// Package telemetry sets up the OpenTelemetry tracing of a service: the W3C Trace Context and Baggage propagators,
// the service's resource (who emits the spans), and a tracer provider that batches spans to an OTLP endpoint, such as
// an OpenTelemetry Collector or Jaeger.
//
// It follows the standard OTEL_* environment variables, so nothing is configured twice:
//
//   - OTEL_EXPORTER_OTLP_ENDPOINT (or OTEL_EXPORTER_OTLP_TRACES_ENDPOINT) turns export on, and so does
//     OTEL_TRACES_EXPORTER=otlp, to the exporter's default endpoint (localhost:4317, or :4318 over HTTP). Without
//     either (or with an OTEL_TRACES_EXPORTER list without otlp, such as none, or OTEL_SDK_DISABLED=true) spans are not recorded, but the trace
//     context of incoming requests still flows to the calls they make.
//   - OTEL_EXPORTER_OTLP_PROTOCOL (or OTEL_EXPORTER_OTLP_TRACES_PROTOCOL) is grpc (the default here) or http/protobuf.
//   - OTEL_EXPORTER_OTLP_COMPRESSION, _HEADERS, _TIMEOUT, _INSECURE, _CERTIFICATE: read by the exporters.
//   - OTEL_TRACES_SAMPLER and OTEL_TRACES_SAMPLER_ARG choose the sampler (parentbased_always_on by default;
//     parentbased_traceidratio with a ratio in production), and OTEL_BSP_* tune the batching.
//   - OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES override or add to the resource (in Kubernetes: the pod, node and
//     namespace, from the downward API).
package telemetry

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/extra/redisotel/v9"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/logging"
)

// Namespace is the service.namespace of every service of the blog, which groups them in a tracing backend.
const Namespace = "blog"

// ShutdownTimeout is how long the spans still in memory get to reach the backend when the service stops.
const ShutdownTimeout = 5 * time.Second

// Options describe the service that emits the spans.
type Options struct {
	// Service is the service's name (service.name), such as users-svc.
	Service string
	// Version is the build's version (service.version).
	Version string
	// Environment is where it runs (deployment.environment.name): APP_ENV.
	Environment string
	// Logger receives the errors of the SDK, such as an unreachable collector.
	Logger *slog.Logger
}

// Protocols of OTEL_EXPORTER_OTLP_PROTOCOL.
const (
	ProtocolGRPC = "grpc"
	ProtocolHTTP = "http/protobuf"
)

// Enabled is whether the environment asks for spans to be exported.
func Enabled() bool {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("OTEL_SDK_DISABLED")), "true") {
		return false
	}

	// A comma-separated list (otlp,console). Only otlp is supported here: a list without it (none, console) turns
	// export off, whatever the endpoint
	if value := strings.TrimSpace(os.Getenv("OTEL_TRACES_EXPORTER")); value != "" {
		exporters := strings.Split(strings.ToLower(value), ",")
		for i := range exporters {
			exporters[i] = strings.TrimSpace(exporters[i])
		}

		return slices.Contains(exporters, "otlp")
	}

	return os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" || os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != ""
}

// Protocol is the OTLP protocol the environment asks for: grpc unless it says http/protobuf.
func Protocol() (string, error) {
	protocol := os.Getenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL")
	if protocol == "" {
		protocol = os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL")
	}

	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "", ProtocolGRPC:
		return ProtocolGRPC, nil
	case ProtocolHTTP:
		return ProtocolHTTP, nil
	default:
		return "", fmt.Errorf("OTEL_EXPORTER_OTLP_PROTOCOL: %q is not supported (use grpc or http/protobuf)", protocol)
	}
}

// Setup installs the global propagator and tracer provider of a service, and returns the function that flushes the
// spans still in memory and stops the provider at shutdown.
func Setup(ctx context.Context, options Options) (func(context.Context) error, error) {
	// Always on: a service that records nothing still passes its callers' trace context on to the calls it makes
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))

	if !Enabled() {
		return func(context.Context) error { return nil }, nil
	}

	logger := options.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	// Export failures (the collector is down, a queue is full) are logged, never returned: tracing must not fail requests
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		logger.Warn("OpenTelemetry error", logging.Err(err))
	}))

	res, err := Resource(ctx, options)
	if err != nil {
		return nil, err
	}

	exporter, err := newExporter(ctx)
	if err != nil {
		return nil, err
	}

	// No sampler here: the SDK takes it from OTEL_TRACES_SAMPLER, and a sampler in code would override that
	provider := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exporter), sdktrace.WithResource(res))
	otel.SetTracerProvider(provider)

	protocol, _ := Protocol()
	logger.Info("Tracing enabled", slog.String("protocol", protocol), slog.String("sampler", samplerName()))

	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, ShutdownTimeout)
		defer cancel()

		return provider.Shutdown(ctx)
	}, nil
}

// Resource describes the service on every span it emits. OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES come last, so
// they override what the service says about itself.
func Resource(ctx context.Context, options Options) (*resource.Resource, error) {
	attrs := []attribute.KeyValue{
		semconv.ServiceName(options.Service),
		semconv.ServiceVersion(options.Version),
		semconv.ServiceNamespace(Namespace),
		// One per process, as the semantic conventions recommend: replicas of a service tell apart in the backend
		semconv.ServiceInstanceID(uuid.NewString()),
	}

	if options.Environment != "" {
		attrs = append(attrs, semconv.DeploymentEnvironmentNameKey.String(options.Environment))
	}

	res, err := resource.New(ctx,
		resource.WithSchemaURL(semconv.SchemaURL),
		resource.WithAttributes(attrs...),
		resource.WithTelemetrySDK(),
		resource.WithHost(),
		resource.WithOSType(),
		resource.WithProcessPID(),
		resource.WithProcessExecutableName(),
		resource.WithProcessRuntimeName(),
		resource.WithProcessRuntimeVersion(),
		resource.WithContainerID(),
		resource.WithFromEnv(),
	)
	// A detector that finds nothing (no container id outside a container) is not a failure
	if err != nil && !errors.Is(err, resource.ErrPartialResource) && !errors.Is(err, resource.ErrSchemaURLConflict) {
		return nil, err
	}

	return res, nil
}

func newExporter(ctx context.Context) (sdktrace.SpanExporter, error) {
	protocol, err := Protocol()
	if err != nil {
		return nil, err
	}

	// Both exporters read the endpoint, headers, compression, timeout and TLS settings from OTEL_EXPORTER_OTLP_*
	if protocol == ProtocolHTTP {
		return otlptracehttp.New(ctx)
	}

	return otlptracegrpc.New(ctx)
}

// samplerName is the sampler the SDK takes from the environment, for the startup log.
func samplerName() string {
	name := os.Getenv("OTEL_TRACES_SAMPLER")
	if name == "" {
		return "parentbased_always_on"
	}

	// Only the ratio samplers take an argument
	if arg := os.Getenv("OTEL_TRACES_SAMPLER_ARG"); arg != "" && strings.HasSuffix(name, "traceidratio") {
		return name + ":" + arg
	}

	return name
}

// InstrumentRedis traces the commands of a Redis client, as spans of the trace of the request that sends them. Only
// the commands' names are recorded, never their arguments: the keys and values hold refresh sessions, password reset
// tokens and cached records with personal data.
func InstrumentRedis(client redis.UniversalClient) error {
	return redisotel.InstrumentTracing(client,
		redisotel.WithDBStatement(false),
		redisotel.WithCallerEnabled(false),
		// Connections are dialed by the pool, outside any request
		redisotel.WithDialFilter(true),
	)
}

// Untraced is a context whose spans are not sampled, under the parent-based samplers (the default): for the work that
// runs every second or so whatever users do, such as reading the search feed, whose spans would drown the traces that
// matter. Its parent is a span context that no span recorded, with ids of its own so that it is valid.
func Untraced(ctx context.Context) context.Context {
	var (
		traceID trace.TraceID
		spanID  trace.SpanID
	)

	_, _ = rand.Read(traceID[:])
	_, _ = rand.Read(spanID[:])

	return trace.ContextWithSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceID, SpanID: spanID}))
}
