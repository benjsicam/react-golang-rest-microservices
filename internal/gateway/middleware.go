package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/cors"
	"go.opentelemetry.io/otel/trace"

	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/logging"
)

// CSRFHeader lets a request that changes data through CSRF prevention when its body is not JSON (it has none, such as
// a logout). Browsers only add a custom header to a cross-site request after a CORS preflight, which only allowed
// origins pass.
const CSRFHeader = "X-Csrf-Protection"

// BodyLimit is the largest request body the API accepts.
const BodyLimit = 1 << 20

// unloggedPaths are the probes, whose requests are not logged: they come every few seconds.
var unloggedPaths = []string{"/healthz", "/readyz"}

// exchange is the request being handled and its response, which handlers reach through the context (for cookies).
type exchange struct {
	writer   http.ResponseWriter
	request  *http.Request
	clientIP string
}

type exchangeKey struct{}

func exchangeOf(ctx context.Context) *exchange {
	if value, ok := ctx.Value(exchangeKey{}).(*exchange); ok {
		return value
	}

	return &exchange{writer: discardWriter{}, request: &http.Request{Header: http.Header{}}}
}

// discardWriter is the response of a context that has none (in tests of the handlers alone).
type discardWriter struct{}

func (discardWriter) Header() http.Header         { return http.Header{} }
func (discardWriter) Write(b []byte) (int, error) { return len(b), nil }
func (discardWriter) WriteHeader(int)             {}

// cookie is the value of a request cookie, or "".
func (e *exchange) cookie(name string) string {
	cookie, err := e.request.Cookie(name)
	if err != nil {
		return ""
	}

	return cookie.Value
}

// recorder records the status of a response, for the request log.
type recorder struct {
	http.ResponseWriter

	status int
}

func (r *recorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}

	r.ResponseWriter.WriteHeader(status)
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}

	return r.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the connection (to flush event streams).
func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// writeError answers an error outside of the API's operations.
func writeError(w http.ResponseWriter, r *http.Request, apiErr *Error) {
	if apiErr.StatusCode >= http.StatusInternalServerError {
		apiErr.RequestID = logging.RequestID(r.Context())
	}

	for name, values := range apiErr.headers {
		for _, value := range values {
			w.Header().Add(name, value)
		}
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(apiErr.StatusCode)
	_ = json.NewEncoder(w).Encode(apiErr)
}

// withRequest gives every request its id (the one a proxy in front of the gateway, or the client, sent in
// X-Request-Id if it is usable, or a new one), which its log lines, the calls it makes to the microservices and its
// response carry; recovers from panics; and logs the request once answered.
func withRequest(logger *slog.Logger, trust TrustProxy, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		requestID := logging.NewRequestID(r.Header.Get(logging.RequestIDKey))
		ctx := logging.WithRequestID(r.Context(), requestID)
		rec := &recorder{ResponseWriter: w}

		// Every response tells its request id, for a client to quote when it reports a problem
		w.Header().Set(logging.RequestIDKey, requestID)

		x := &exchange{writer: rec, clientIP: trust.ClientIP(r)}
		r = r.WithContext(context.WithValue(ctx, exchangeKey{}, x))
		x.request = r

		defer func() {
			if recovered := recover(); recovered != nil {
				if recovered == http.ErrAbortHandler { //nolint:errorlint,err113 // a sentinel panic value
					panic(recovered)
				}

				logger.ErrorContext(ctx, "Panic", slog.Any("panic", recovered), slog.String("stack", string(debug.Stack())))
				trace.SpanFromContext(ctx).RecordError(fmt.Errorf("panic: %v", recovered), trace.WithStackTrace(true))

				if rec.status == 0 {
					writeError(rec, r, apiError(CodeInternalServerError, MsgUnexpected))
				}
			}

			if slices.Contains(unloggedPaths, r.URL.Path) {
				return
			}

			status := rec.status
			if status == 0 {
				status = http.StatusOK
			}

			level := slog.LevelInfo

			switch {
			case status >= http.StatusInternalServerError:
				level = slog.LevelError
			case status >= http.StatusBadRequest:
				level = slog.LevelWarn
			}

			logger.Log(ctx, level, "Request completed",
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.Int("status", status),
				slog.Float64("responseTimeMs", float64(time.Since(start).Microseconds())/1000),
				slog.String("clientIp", x.clientIP),
			)
		}()

		next.ServeHTTP(rec, r)
	})
}

// securityHeaders sets the headers that harden browsers' handling of the responses (nosniff, frame denial, HSTS,
// ...). The content security policy applies in production only: Swagger UI, served outside production, needs inline
// scripts.
func securityHeaders(production bool, next http.Handler) http.Handler {
	headers := map[string]string{
		"Cross-Origin-Opener-Policy":        "same-origin",
		"Cross-Origin-Resource-Policy":      "same-origin",
		"Origin-Agent-Cluster":              "?1",
		"Referrer-Policy":                   "no-referrer",
		"Strict-Transport-Security":         "max-age=31536000; includeSubDomains",
		"X-Content-Type-Options":            "nosniff",
		"X-Dns-Prefetch-Control":            "off",
		"X-Download-Options":                "noopen",
		"X-Frame-Options":                   "SAMEORIGIN",
		"X-Permitted-Cross-Domain-Policies": "none",
		"X-Xss-Protection":                  "0",
	}

	if production {
		headers["Content-Security-Policy"] = "default-src 'self';base-uri 'self';font-src 'self' https: data:;" +
			"form-action 'self';frame-ancestors 'self';img-src 'self' data:;object-src 'none';script-src 'self';" +
			"script-src-attr 'none';style-src 'self' https: 'unsafe-inline';upgrade-insecure-requests"
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for name, value := range headers {
			w.Header().Set(name, value)
		}

		next.ServeHTTP(w, r)
	})
}

// ParseOrigins are the origins of CORS_ORIGINS: comma-separated, without trailing slashes.
func ParseOrigins(value string) []string {
	var origins []string

	for origin := range strings.SplitSeq(value, ",") {
		if origin = strings.TrimRight(strings.TrimSpace(origin), "/"); origin != "" {
			origins = append(origins, origin)
		}
	}

	return origins
}

// withCORS allows credentialed CORS for the allowed origins only. A request from any other origin gets no CORS
// headers, so that the browser refuses to share the response. With no origins, no CORS at all: rs/cors would read an
// empty list as every origin.
func withCORS(origins []string, next http.Handler) http.Handler {
	if len(origins) == 0 {
		return next
	}

	return cors.New(cors.Options{
		AllowedOrigins:   origins,
		AllowCredentials: true,
		AllowedMethods:   []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete},
		AllowedHeaders:   []string{"Content-Type", CSRFHeader, logging.RequestIDKey, "Last-Event-Id"},
		ExposedHeaders:   []string{logging.RequestIDKey, "Retry-After"},
		MaxAge:           600,
	}).Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Whether a response may be shared depends on the Origin header
		w.Header().Add("Vary", "Origin")
		next.ServeHTTP(w, r)
	}))
}

// PassesCSRFCheck is whether a request may go through CSRF prevention: it only reads, or it is JSON, which a page on
// another site can only send after a CORS preflight, or it carries the CSRF header, which needs one too. HTML forms
// send neither.
func PassesCSRFCheck(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}

	if _, ok := r.Header[CSRFHeader]; ok {
		return true
	}

	mediaType, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")

	return strings.EqualFold(strings.TrimSpace(mediaType), "application/json")
}

// withCSRF refuses, before the body is read, a request that changes data and is neither JSON nor carries the CSRF
// header.
func withCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !PassesCSRFCheck(r) {
			writeError(w, r, apiError(CodeForbidden, MsgCSRF))

			return
		}

		next.ServeHTTP(w, r)
	})
}

// withListParams accepts comma-separated values (expand=author,post, type=post,user) for the list parameters, as well
// as repeated ones (expand=author&expand=post).
func withListParams(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()

		for _, name := range []string{"expand", "type"} {
			if values, ok := query[name]; ok && slices.ContainsFunc(values, func(v string) bool { return strings.Contains(v, ",") }) {
				var split []string
				for _, value := range values {
					for item := range strings.SplitSeq(value, ",") {
						if item != "" {
							split = append(split, item)
						}
					}
				}

				query[name] = split
				r.URL.RawQuery = query.Encode()
			}
		}

		next.ServeHTTP(w, r)
	})
}

// TrustProxy says which proxies to believe about the client's address (X-Forwarded-For), from TRUST_PROXY: empty or
// "false", none (the client is the peer); "true", all of them (the client is the first address); a number, that many
// hops (1: the address the nearest proxy appended); otherwise a comma-separated list of proxy addresses or CIDRs.
// Rate limits are per client address, so behind a load balancer this must be set, or every client shares the
// proxy's limits; and only to proxies that set the header, or clients can pick their own address.
type TrustProxy struct {
	all      bool
	hops     int
	prefixes []netip.Prefix
}

// ParseTrustProxy reads TRUST_PROXY.
func ParseTrustProxy(value string) (TrustProxy, error) {
	value = strings.TrimSpace(value)

	switch value {
	case "", "false":
		return TrustProxy{}, nil
	case "true":
		return TrustProxy{all: true}, nil
	}

	if hops, err := strconv.Atoi(value); err == nil && hops >= 0 {
		return TrustProxy{hops: hops}, nil
	}

	var trust TrustProxy

	for item := range strings.SplitSeq(value, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}

		prefix, err := netip.ParsePrefix(item)
		if err != nil {
			addr, addrErr := netip.ParseAddr(item)
			if addrErr != nil {
				return TrustProxy{}, fmt.Errorf("TRUST_PROXY: %q is not an address or CIDR", item)
			}

			prefix = netip.PrefixFrom(addr.Unmap(), addr.Unmap().BitLen())
		}

		// Client addresses are unmapped before they are matched, so an IPv4-mapped prefix (::ffff:10.0.0.0/104) is too
		if prefix.Addr().Is4In6() && prefix.Bits() >= 96 {
			prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
		}

		trust.prefixes = append(trust.prefixes, prefix.Masked())
	}

	return trust, nil
}

func (t TrustProxy) trusts(address string, hop int) bool {
	switch {
	case t.all:
		return true
	case t.hops > 0:
		return hop < t.hops
	}

	addr, err := netip.ParseAddr(address)
	if err != nil {
		return false
	}

	addr = addr.Unmap()

	return slices.ContainsFunc(t.prefixes, func(prefix netip.Prefix) bool { return prefix.Contains(addr) })
}

// TrustsPeer is whether the peer that sent the request (the nearest hop) is a trusted proxy.
func (t TrustProxy) TrustsPeer(r *http.Request) bool {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peer = r.RemoteAddr
	}

	return t.trusts(peer, 0)
}

// ClientIP is the client's address: walking from the peer back through X-Forwarded-For, the first address that is
// not a trusted proxy, or the farthest one.
func (t TrustProxy) ClientIP(r *http.Request) string {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peer = r.RemoteAddr
	}

	addresses := []string{peer}

	if t.all || t.hops > 0 || len(t.prefixes) > 0 {
		forwarded := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
		for i := len(forwarded) - 1; i >= 0; i-- {
			address := strings.TrimSpace(forwarded[i])
			if address == "" {
				continue
			}

			// What is not an address is not to be believed, nor anything further down the chain it came with: the
			// client is then the hop that sent it
			if _, err := netip.ParseAddr(address); err != nil {
				break
			}

			addresses = append(addresses, address)
		}
	}

	for hop, address := range addresses {
		if !t.trusts(address, hop) {
			return address
		}
	}

	return addresses[len(addresses)-1]
}
