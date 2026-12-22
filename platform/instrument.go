package platform

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

type requestIDKey struct{}

// RequestIDFrom is the request id of the request being served (empty outside one).
func RequestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// WithRequestID puts a request id into a context (for work started outside a request, or tests).
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

// ValidRequestID: 1 to 128 of letters, digits and . _ - : (what the gateway accepts and forwards).
func ValidRequestID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, c := range id {
		letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		digit := c >= '0' && c <= '9'
		if !letter && !digit && !strings.ContainsRune("._-:", c) {
			return false
		}
	}
	return true
}

// Log is slog with the request id of ctx, when there is one.
func Log(ctx context.Context) *slog.Logger {
	if id := RequestIDFrom(ctx); id != "" {
		return slog.Default().With("request_id", id)
	}
	return slog.Default()
}

// statusWriter records what was answered.
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

// Flush keeps streaming answers streaming.
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the real writer.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// quiet paths: probes and scrapes are not access-logged
func quiet(path string) bool {
	return path == "/healthz" || path == "/readyz" || path == "/metrics"
}

// loggable is a request's path as the log may have it. A playback link carries its own access (/stream/{token}/...):
// who reads the log could play the title until the link runs out, so the token is left out.
func loggable(path string) string {
	const links = "/stream/"
	i := strings.Index(path, links)
	if i < 0 {
		return path
	}
	rest := path[i+len(links):]
	if j := strings.IndexByte(rest, '/'); j >= 0 {
		return path[:i] + links + "***" + rest[j:]
	}
	return path[:i] + links + "***"
}

// Instrument wraps a service's handler (Serve does it):
//   - X-Request-Id: the gateway's, when valid, else a new one; on the request (handlers and RequestIDFrom see it) and
//     on the answer. InternalHTTPClient sends it on to the services this one calls;
//   - an access log line per request (method, path, status, bytes, milliseconds, request id); ACCESS_LOG=false turns
//     it off, and /healthz, /readyz and /metrics are never logged;
//   - GET /metrics: requests and their durations, in the Prometheus text format (see Metrics);
//   - GET /readyz answers 503 while the process drains (Draining), whatever the service's own answer would be.
func Instrument(service string, next http.Handler) http.Handler {
	logAccess := Getenv("ACCESS_LOG", "true") != "false"
	m := metricsFor(service)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" && r.Method == http.MethodGet {
			m.write(w)
			return
		}
		id := r.Header.Get(HeaderRequestID)
		if !ValidRequestID(id) {
			id = uuid.NewString()
			r.Header.Set(HeaderRequestID, id)
		}
		w.Header().Set(HeaderRequestID, id)
		r = r.WithContext(WithRequestID(r.Context(), id))
		if r.URL.Path == "/readyz" && Draining() {
			WriteJSON(w, http.StatusServiceUnavailable, Status{Status: "draining", Service: service})
			return
		}
		sw := &statusWriter{ResponseWriter: w}
		start := time.Now()
		m.inFlight.Add(1)
		defer func() {
			m.inFlight.Add(-1)
			status := sw.status
			if status == 0 {
				status = http.StatusOK
			}
			took := time.Since(start)
			if !quiet(r.URL.Path) {
				m.observe(r.Method, status, took)
				if logAccess {
					slog.Info("request", "method", r.Method, "path", loggable(r.URL.Path), "status", status, "bytes", sw.bytes,
						"ms", took.Milliseconds(), "request_id", id)
				}
			}
		}()
		next.ServeHTTP(sw, r)
	})
}
