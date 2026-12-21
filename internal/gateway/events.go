package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/logging"
)

var tracer = otel.Tracer("github.com/benjsicam/react-golang-rest-microservices/internal/gateway")

// traceContextKey is the member of an event's JSON object that carries the trace context of its publisher (W3C
// traceparent, tracestate and baggage), named as in the other implementations of the blog. Streams get the event
// without it.
const traceContextKey = "_traceContext"

// Event is a live event as this replica receives it: its record, as protobuf JSON, and the context of the trace that
// published it (one without a span when the event names none).
type Event struct {
	Data      []byte
	Publisher context.Context
}

// The topics of the live events.
const (
	TopicPostAdded    = "post-added"
	TopicCommentAdded = "comment-added"
)

const (
	// HeartbeatInterval is how often an open stream gets a comment, so that proxies do not close it for being idle.
	HeartbeatInterval = 25 * time.Second
	// RetryAfterDrop is how long a client waits before reconnecting a stream that dropped (the retry field).
	RetryAfterDrop = 3 * time.Second
	// subscriberBuffer is how many events a slow stream may fall behind before it misses some.
	subscriberBuffer = 64
)

// EventBus carries live events (a post or a comment added) to the streams of every gateway replica, over Redis
// pub/sub. A replica subscribes to a topic's channel while it has a stream open on it, once however many streams
// there are.
//
// Events carry the trace context of the request that published them, so that each event a stream sends is a span (a
// consumer span) of that request's trace: the trace shows which streams got the event, on which replica, and the
// calls they made for it.
type EventBus struct {
	redis  redis.UniversalClient
	prefix string
	logger *slog.Logger

	mu     sync.Mutex
	topics map[string]*topic
}

// topic is a channel this replica subscribes to, and the streams it delivers to.
type topic struct {
	pubsub      *redis.PubSub
	subscribers map[chan Event]struct{}
}

// NewEventBus is a bus whose channels are named prefix + topic.
func NewEventBus(client redis.UniversalClient, prefix string, logger *slog.Logger) *EventBus {
	return &EventBus{redis: client, prefix: prefix, logger: logger, topics: map[string]*topic{}}
}

// Publish sends a record to every subscriber of the topic, on every replica, as protobuf JSON, in a producer span.
func (b *EventBus) Publish(ctx context.Context, name string, record proto.Message) (err error) {
	ctx, span := tracer.Start(ctx, "send "+name, trace.WithSpanKind(trace.SpanKindProducer),
		trace.WithAttributes(messagingAttributes(b.prefix+name, semconv.MessagingOperationTypeSend)...))
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}

		span.End()
	}()

	data, err := protojson.Marshal(record)
	if err != nil {
		return err
	}

	data, err = withTraceContext(ctx, data)
	if err != nil {
		return err
	}

	return b.redis.Publish(ctx, b.prefix+name, data).Err()
}

func messagingAttributes(channel string, operation attribute.KeyValue) []attribute.KeyValue {
	return []attribute.KeyValue{semconv.MessagingSystemNameKey.String("redis"), semconv.MessagingDestinationName(channel), operation}
}

// withTraceContext is an event's JSON object with the trace context of ctx, when it has one.
func withTraceContext(ctx context.Context, data []byte) ([]byte, error) {
	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)

	if len(carrier) == 0 {
		return data, nil
	}

	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return nil, err
	}

	traceContext, err := json.Marshal(carrier)
	if err != nil {
		return nil, err
	}

	members[traceContextKey] = traceContext

	return json.Marshal(members)
}

// decodeEvent takes the trace context out of an event's JSON object. An event that names none, or that is not an
// object, is passed on as it is.
func decodeEvent(payload []byte) Event {
	event := Event{Data: payload, Publisher: context.Background()}

	var members map[string]json.RawMessage
	if err := json.Unmarshal(payload, &members); err != nil {
		return event
	}

	traceContext, ok := members[traceContextKey]
	if !ok {
		return event
	}

	delete(members, traceContextKey)

	data, err := json.Marshal(members)
	if err != nil {
		return event
	}

	event.Data = data

	var carrier propagation.MapCarrier
	if json.Unmarshal(traceContext, &carrier) == nil {
		event.Publisher = otel.GetTextMapPropagator().Extract(event.Publisher, carrier)
	}

	return event
}

// Subscribe delivers the events of a topic, from now on, until unsubscribe is called.
func (b *EventBus) Subscribe(ctx context.Context, name string) (<-chan Event, func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	t, ok := b.topics[name]
	if !ok {
		pubsub := b.redis.Subscribe(ctx, b.prefix+name)
		// Waits for the subscription, so that an event published once the stream is open is not missed
		if _, err := pubsub.Receive(ctx); err != nil {
			_ = pubsub.Close()

			return nil, nil, err
		}

		t = &topic{pubsub: pubsub, subscribers: map[chan Event]struct{}{}}
		b.topics[name] = t

		go b.deliver(t)
	}

	events := make(chan Event, subscriberBuffer)
	t.subscribers[events] = struct{}{}

	var once sync.Once

	unsubscribe := func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()

			delete(t.subscribers, events)

			if len(t.subscribers) == 0 && b.topics[name] == t {
				delete(b.topics, name)
				_ = t.pubsub.Close()
			}
		})
	}

	return events, unsubscribe, nil
}

// deliver passes a topic's messages on to its subscribers, until its subscription closes.
func (b *EventBus) deliver(t *topic) {
	for message := range t.pubsub.Channel() {
		event := decodeEvent([]byte(message.Payload))

		b.mu.Lock()

		for subscriber := range t.subscribers {
			select {
			case subscriber <- event:
			default:
				b.logger.Warn("Event dropped for a slow stream", slog.String("channel", message.Channel))
			}
		}

		b.mu.Unlock()
	}
}

// Streams are the Server-Sent Events streams open on this replica, which end when the gateway shuts down.
type Streams struct {
	mu     sync.Mutex
	closed bool
	done   chan struct{}
	logger *slog.Logger
}

// NewStreams is the streams of a gateway.
func NewStreams(logger *slog.Logger) *Streams {
	return &Streams{done: make(chan struct{}), logger: logger}
}

// Close ends every stream, before the HTTP server shuts down (which waits for every response to end).
func (s *Streams) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.closed {
		s.closed = true
		close(s.done)
	}
}

// formatEvent is one event in the text/event-stream format. JSON has no line breaks, so the data takes one line.
func formatEvent(name string, data []byte) string {
	return fmt.Sprintf("event: %s\ndata: %s\n\n", name, data)
}

// Stream answers a request with a stream of events, which browsers read with EventSource, until the client goes away
// or the gateway shuts down. Each event that the bus delivers is turned into the data of a stream event by render,
// which returns nil to skip it; an event it fails on is logged and skipped.
func (s *Streams) Stream(ctx context.Context, bus *EventBus, name string, render func(context.Context, []byte) (any, error)) (*huma.StreamResponse, error) {
	events, unsubscribe, err := bus.Subscribe(ctx, name)
	if err != nil {
		return nil, err
	}

	return &huma.StreamResponse{Body: func(hctx huma.Context) {
		defer unsubscribe()

		hctx.SetHeader("Content-Type", "text/event-stream; charset=utf-8")
		hctx.SetHeader("Cache-Control", "no-cache, no-transform")
		hctx.SetHeader("Connection", "keep-alive")
		// nginx must pass events on at once, not buffer them
		hctx.SetHeader("X-Accel-Buffering", "no")
		hctx.SetStatus(http.StatusOK)

		writer := hctx.BodyWriter()

		responseWriter, ok := writer.(http.ResponseWriter)
		if !ok {
			return
		}

		controller := http.NewResponseController(responseWriter)
		// A stream outlives the server's write timeout
		_ = controller.SetWriteDeadline(time.Time{})

		write := func(text string) bool {
			if _, err := writer.Write([]byte(text)); err != nil {
				return false
			}

			return controller.Flush() == nil
		}

		if !write(fmt.Sprintf("retry: %d\n\n", RetryAfterDrop.Milliseconds())) {
			return
		}

		heartbeat := time.NewTicker(HeartbeatInterval)
		defer heartbeat.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-s.done:
				return
			case <-heartbeat.C:
				if !write(": ping\n\n") {
					return
				}
			case event := <-events:
				if !s.send(ctx, bus.prefix+name, name, event, render, write) {
					return
				}
			}
		}
	}}, nil
}

// send renders an event and writes it to the stream, in a consumer span of the publisher's trace (or of none, when
// the event names no trace) that links to the stream's own trace. The calls render makes, to expand the record, are
// in that span. An event that render skips is marked messaging.event.filtered. send returns false once the stream
// cannot be written to.
func (s *Streams) send(ctx context.Context, channel, name string, event Event, render func(context.Context, []byte) (any, error), write func(string) bool) bool {
	options := []trace.SpanStartOption{
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(messagingAttributes(channel, semconv.MessagingOperationTypeProcess)...),
	}

	if stream := trace.SpanContextFromContext(ctx); stream.IsValid() {
		options = append(options, trace.WithLinks(trace.Link{SpanContext: stream}))
	}

	_, span := tracer.Start(event.Publisher, "process "+name, options...)
	defer span.End()

	// The stream's request id and logger, with the event's span
	ctx = trace.ContextWithSpan(ctx, span)

	data, err := render(ctx, event.Data)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "event not rendered")
		s.logger.WarnContext(ctx, "Event not sent", logging.Err(err))

		return true
	}

	if data == nil {
		span.SetAttributes(attribute.Bool("messaging.event.filtered", true))

		return true
	}

	encoded, err := json.Marshal(data)

	return err == nil && write(formatEvent(name, encoded))
}
