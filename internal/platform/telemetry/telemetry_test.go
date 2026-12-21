package telemetry_test

import (
	"context"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/telemetry"
)

// clearEnv unsets the variables the package reads, for the test.
func clearEnv(t *testing.T) {
	t.Helper()

	for _, name := range []string{
		"OTEL_SDK_DISABLED", "OTEL_TRACES_EXPORTER", "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
		"OTEL_EXPORTER_OTLP_PROTOCOL", "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "OTEL_SERVICE_NAME", "OTEL_RESOURCE_ATTRIBUTES",
	} {
		t.Setenv(name, "")
	}
}

func TestEnabled(t *testing.T) {
	for name, tc := range map[string]struct {
		env  map[string]string
		want bool
	}{
		"nothing set":         {env: map[string]string{}, want: false},
		"endpoint":            {env: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://collector:4317"}, want: true},
		"traces endpoint":     {env: map[string]string{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "http://collector:4318/v1/traces"}, want: true},
		"exporter otlp":       {env: map[string]string{"OTEL_TRACES_EXPORTER": "otlp"}, want: true},
		"exporter console":    {env: map[string]string{"OTEL_TRACES_EXPORTER": "console", "OTEL_EXPORTER_OTLP_ENDPOINT": "http://collector:4317"}, want: false},
		"exporter list":       {env: map[string]string{"OTEL_TRACES_EXPORTER": "console, OTLP"}, want: true},
		"exporter none":       {env: map[string]string{"OTEL_TRACES_EXPORTER": "none", "OTEL_EXPORTER_OTLP_ENDPOINT": "http://collector:4317"}, want: false},
		"sdk disabled":        {env: map[string]string{"OTEL_SDK_DISABLED": "TRUE", "OTEL_EXPORTER_OTLP_ENDPOINT": "http://collector:4317"}, want: false},
		"sdk enabled (false)": {env: map[string]string{"OTEL_SDK_DISABLED": "false", "OTEL_EXPORTER_OTLP_ENDPOINT": "http://collector:4317"}, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			clearEnv(t)

			for key, value := range tc.env {
				t.Setenv(key, value)
			}

			assert.Equal(t, tc.want, telemetry.Enabled())
		})
	}
}

func TestProtocol(t *testing.T) {
	clearEnv(t)

	protocol, err := telemetry.Protocol()
	require.NoError(t, err)
	assert.Equal(t, telemetry.ProtocolGRPC, protocol)

	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
	protocol, err = telemetry.Protocol()
	require.NoError(t, err)
	assert.Equal(t, telemetry.ProtocolHTTP, protocol)

	// The traces-specific variable wins
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "grpc")
	protocol, err = telemetry.Protocol()
	require.NoError(t, err)
	assert.Equal(t, telemetry.ProtocolGRPC, protocol)

	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "http/json")
	_, err = telemetry.Protocol()
	require.Error(t, err)
}

func TestResource(t *testing.T) {
	clearEnv(t)
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "k8s.pod.name=users-svc-abc,k8s.namespace.name=prod")

	res, err := telemetry.Resource(context.Background(), telemetry.Options{Service: "users-svc", Version: "1.2.3", Environment: "production"})
	require.NoError(t, err)

	attrs := map[string]string{}
	for _, kv := range res.Attributes() {
		attrs[string(kv.Key)] = kv.Value.String()
	}

	assert.Equal(t, "users-svc", attrs["service.name"])
	assert.Equal(t, "1.2.3", attrs["service.version"])
	assert.Equal(t, telemetry.Namespace, attrs["service.namespace"])
	assert.Equal(t, "production", attrs["deployment.environment.name"])
	assert.NotEmpty(t, attrs["service.instance.id"])
	assert.NotEmpty(t, attrs["host.name"])
	assert.Equal(t, "users-svc-abc", attrs["k8s.pod.name"])
	assert.Equal(t, "prod", attrs["k8s.namespace.name"])

	// OTEL_SERVICE_NAME overrides the service's own name
	t.Setenv("OTEL_SERVICE_NAME", "users")
	res, err = telemetry.Resource(context.Background(), telemetry.Options{Service: "users-svc"})
	require.NoError(t, err)

	for _, kv := range res.Attributes() {
		if kv.Key == "service.name" {
			assert.Equal(t, "users", kv.Value.AsString())
		}
	}
}

func TestSetupWithoutEndpointOnlyPropagates(t *testing.T) {
	clearEnv(t)

	shutdown, err := telemetry.Setup(context.Background(), telemetry.Options{Service: "users-svc"})
	require.NoError(t, err)
	require.NoError(t, shutdown(context.Background()))

	assert.ElementsMatch(t, []string{"traceparent", "tracestate", "baggage"}, otel.GetTextMapPropagator().Fields())
}

func TestSetupExports(t *testing.T) {
	clearEnv(t)
	// Nothing listens there: the exporter connects lazily, and the shutdown gives up after its timeout
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")

	shutdown, err := telemetry.Setup(context.Background(), telemetry.Options{Service: "users-svc", Version: "test"})
	require.NoError(t, err)

	_, span := otel.Tracer("test").Start(context.Background(), "span")
	assert.True(t, span.SpanContext().IsValid())
	assert.True(t, span.IsRecording())
	span.End()

	_ = shutdown(context.Background())

	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "nope")
	_, err = telemetry.Setup(context.Background(), telemetry.Options{Service: "users-svc"})
	require.Error(t, err)
}

// Redis commands are spans of the request's trace, by name only, without the code that sent them; dialing, which the
// pool does outside any request, has no span of its own.
func TestInstrumentRedis(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, telemetry.InstrumentRedis(client))

	ctx, request := otel.Tracer("test").Start(context.Background(), "request")
	require.NoError(t, client.Set(ctx, "refresh:session", "secret-token", 0).Err())
	request.End()

	names := []string{}

	for _, span := range recorder.Ended() {
		names = append(names, span.Name())

		for _, attr := range span.Attributes() {
			assert.NotContains(t, attr.Value.String(), "secret-token", "attribute %s", attr.Key)
			assert.False(t, strings.HasPrefix(string(attr.Key), "code."), "attribute %s", attr.Key)
		}
	}

	assert.Contains(t, names, "set")
	assert.NotContains(t, names, "redis.dial")
}
