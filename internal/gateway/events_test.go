package gateway

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/encoding/protojson"

	postsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/posts/v1"
)

func newTestEventBus(t *testing.T) *EventBus {
	t.Helper()

	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })

	return NewEventBus(client, "test:events:", slog.New(slog.DiscardHandler))
}

func endedSpan(t *testing.T, recorder *tracetest.SpanRecorder, name string) sdktrace.ReadOnlySpan {
	t.Helper()

	// The latest: the recorder keeps the spans of every test of the package
	ended := recorder.Ended()
	for _, span := range slices.Backward(ended) {
		if span.Name() == name {
			return span
		}
	}

	require.Failf(t, "no span", "no span named %s", name)

	return nil
}

func attributes(span sdktrace.ReadOnlySpan) map[string]any {
	attrs := map[string]any{}
	for _, attr := range span.Attributes() {
		attrs[string(attr.Key)] = attr.Value.AsInterface()
	}

	return attrs
}

func receive(t *testing.T, events <-chan Event) Event {
	t.Helper()

	select {
	case event := <-events:
		return event
	case <-time.After(5 * time.Second):
		require.FailNow(t, "no event")

		return Event{}
	}
}

// An event carries the trace of the request that published it to every stream that sends it: the stream's work for
// the event is a consumer span of that trace, linked to the stream's own.
func TestEventsCarryThePublishersTrace(t *testing.T) {
	recorder := recordSpans(t)
	bus := newTestEventBus(t)

	events, unsubscribe, err := bus.Subscribe(context.Background(), TopicPostAdded)
	require.NoError(t, err)

	defer unsubscribe()

	request, publishing := otel.Tracer("test").Start(context.Background(), "POST /posts")
	require.NoError(t, bus.Publish(request, TopicPostAdded, &postsv1.Post{Id: "p1", Title: "Hello"}))
	publishing.End()

	event := receive(t, events)

	// The record, as strict protobuf JSON reads it: the trace context only travels with the event
	var record postsv1.Post
	require.NoError(t, protojson.Unmarshal(event.Data, &record))
	assert.Equal(t, "p1", record.GetId())

	send := endedSpan(t, recorder, "send "+TopicPostAdded)
	assert.Equal(t, trace.SpanKindProducer, send.SpanKind())
	assert.Equal(t, publishing.SpanContext().SpanID(), send.Parent().SpanID())
	assert.Equal(t, map[string]any{"messaging.system.name": "redis", "messaging.destination.name": "test:events:post-added", "messaging.operation.type": "send"}, attributes(send))

	stream, streaming := otel.Tracer("test").Start(context.Background(), "GET /posts/events")
	defer streaming.End()

	var rendering trace.SpanContext

	streams := NewStreams(slog.New(slog.DiscardHandler))
	written := streams.send(stream, "test:events:post-added", TopicPostAdded, event, func(ctx context.Context, data []byte) (any, error) {
		rendering = trace.SpanContextFromContext(ctx)

		return map[string]string{"id": "p1"}, nil
	}, func(text string) bool {
		assert.Equal(t, "event: post-added\ndata: {\"id\":\"p1\"}\n\n", text)

		return true
	})
	assert.True(t, written)

	process := endedSpan(t, recorder, "process "+TopicPostAdded)
	assert.Equal(t, trace.SpanKindConsumer, process.SpanKind())
	assert.Equal(t, publishing.SpanContext().TraceID(), process.SpanContext().TraceID())
	assert.Equal(t, send.SpanContext().SpanID(), process.Parent().SpanID())
	assert.Equal(t, process.SpanContext().SpanID(), rendering.SpanID(), "render runs in the event's span")
	require.Len(t, process.Links(), 1)
	assert.Equal(t, streaming.SpanContext().SpanID(), process.Links()[0].SpanContext.SpanID())
}

// An event a stream skips, or fails to render, still has its span, marked so; the stream carries on.
func TestEventsSkippedOrNotRenderedAreMarked(t *testing.T) {
	recorder := recordSpans(t)
	streams := NewStreams(slog.New(slog.DiscardHandler))
	event := decodeEvent([]byte(`{"id":"c1"}`))
	write := func(string) bool { return false }

	assert.True(t, streams.send(context.Background(), "test:events:comment-added", TopicCommentAdded, event, func(context.Context, []byte) (any, error) { return nil, nil }, write))
	assert.Equal(t, true, attributes(endedSpan(t, recorder, "process "+TopicCommentAdded))["messaging.event.filtered"])

	assert.True(t, streams.send(context.Background(), "test:events:post-added", TopicPostAdded, event, func(context.Context, []byte) (any, error) { return nil, errors.New("not found") }, write))
	assert.Equal(t, codes.Error, endedSpan(t, recorder, "process "+TopicPostAdded).Status().Code)

	// A stream that cannot be written to ends
	assert.False(t, streams.send(context.Background(), "test:events:post-added", TopicPostAdded, event, func(context.Context, []byte) (any, error) { return 1, nil }, write))
}

func TestDecodeEvent(t *testing.T) {
	for name, payload := range map[string]string{
		"no trace context": `{"id":"p1"}`,
		"not an object":    `"p1"`,
		"a bad carrier":    `{"_traceContext":"not a carrier","id":"p1"}`,
	} {
		t.Run(name, func(t *testing.T) {
			event := decodeEvent([]byte(payload))

			assert.False(t, trace.SpanContextFromContext(event.Publisher).IsValid())
			assert.NotContains(t, string(event.Data), traceContextKey)
		})
	}
}
