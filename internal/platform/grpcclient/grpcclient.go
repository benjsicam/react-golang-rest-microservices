// Package grpcclient connects the gateway to the microservices: every call carries the id of the request being
// handled and the trace context, and has a deadline.
package grpcclient

import (
	"context"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/grpcserver"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/logging"
)

// DefaultTimeout is how long a call may take, unless GRPC_TIMEOUT_MS says otherwise.
const DefaultTimeout = 10 * time.Second

// serviceConfig balances calls over every address a target resolves to (a headless Kubernetes Service gives one per
// pod), and retries a call that a pod refused before it started.
const serviceConfig = `{
  "loadBalancingConfig": [{"round_robin": {}}],
  "methodConfig": [{
    "name": [{}],
    "retryPolicy": {"maxAttempts": 3, "initialBackoff": "0.1s", "maxBackoff": "1s", "backoffMultiplier": 2, "retryableStatusCodes": ["UNAVAILABLE"]}
  }]
}`

// Dial connects to a microservice at target (such as users-svc:50051), lazily: a service that is down fails the
// calls, not the gateway's start.
func Dial(target string, timeout time.Duration, options ...grpc.DialOption) (*grpc.ClientConn, error) {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	defaults := []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		// A span per call, whose trace context goes with it in the metadata, but for the background calls: readiness
		// checks and search feed reads (see grpcserver.Traced)
		grpc.WithStatsHandler(otelgrpc.NewClientHandler(otelgrpc.WithFilter(grpcserver.Traced))),
		grpc.WithDefaultServiceConfig(serviceConfig),
		grpc.WithChainUnaryInterceptor(RequestIDInterceptor, DeadlineInterceptor(timeout)),
		grpc.WithChainStreamInterceptor(streamRequestIDInterceptor),
	}

	return grpc.NewClient("dns:///"+target, append(defaults, options...)...)
}

// outgoing is the context of a call, carrying the request id in its metadata.
func outgoing(ctx context.Context) context.Context {
	if id := logging.RequestID(ctx); id != "" {
		return metadata.AppendToOutgoingContext(ctx, logging.RequestIDKey, id)
	}

	return ctx
}

// RequestIDInterceptor sends the id of the request being handled with each call, so that the microservice logs it too.
func RequestIDInterceptor(ctx context.Context, method string, request, reply any, conn *grpc.ClientConn, invoker grpc.UnaryInvoker, options ...grpc.CallOption) error {
	return invoker(outgoing(ctx), method, request, reply, conn, options...)
}

func streamRequestIDInterceptor(ctx context.Context, desc *grpc.StreamDesc, conn *grpc.ClientConn, method string, streamer grpc.Streamer, options ...grpc.CallOption) (grpc.ClientStream, error) {
	return streamer(outgoing(ctx), desc, conn, method, options...)
}

// DeadlineInterceptor gives each call a deadline, unless it has one, so that a microservice that hangs fails the
// request with DEADLINE_EXCEEDED instead of keeping it open.
func DeadlineInterceptor(timeout time.Duration) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, request, reply any, conn *grpc.ClientConn, invoker grpc.UnaryInvoker, options ...grpc.CallOption) error {
		if _, ok := ctx.Deadline(); !ok {
			var cancel context.CancelFunc

			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}

		return invoker(ctx, method, request, reply, conn, options...)
	}
}
