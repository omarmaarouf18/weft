package httpx

import (
	"context"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
)

// Middleware wraps an http.Handler.
type Middleware func(http.Handler) http.Handler

// Chain applies middleware so the first one listed is the outermost.
func Chain(h http.Handler, mws ...Middleware) http.Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		if mws[i] != nil {
			h = mws[i](h)
		}
	}
	return h
}

type ctxKey int

const requestIDKey ctxKey = iota

// HeaderRequestID is the header that carries the request id between services.
const HeaderRequestID = "X-Request-ID"

// RequestID makes sure every request has an id: an incoming X-Request-ID is
// kept when it is a short printable token (so a trace survives across
// services), otherwise a new one is generated. The id is echoed on the
// response and stored in the context.
func RequestID() Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := r.Header.Get(HeaderRequestID)
			if !validRequestID(id) {
				id = newRequestID()
			}
			w.Header().Set(HeaderRequestID, id)
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey, id)))
		})
	}
}

// WithRequestID stores id in ctx (for non-HTTP entry points such as gRPC and
// bus handlers).
func WithRequestID(ctx context.Context, id string) context.Context {
	if !validRequestID(id) {
		return ctx
	}
	return context.WithValue(ctx, requestIDKey, id)
}

// RequestIDFrom returns the request id stored by RequestID, or "".
func RequestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey).(string)
	return id
}

func validRequestID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c == '-' || c == '_' || c == '.' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
	}
	return true
}

// Recover turns a handler panic into a sanitized 500 and logs the stack.
// http.ErrAbortHandler is re-panicked, as net/http expects.
func Recover(logger *slog.Logger) Middleware {
	if logger == nil {
		logger = slog.Default()
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				rec := recover()
				if rec == nil {
					return
				}
				if rec == http.ErrAbortHandler {
					panic(rec)
				}
				logger.Error("handler panic",
					slog.String("request_id", RequestIDFrom(r.Context())),
					slog.String("method", r.Method),
					slog.String("path", sanitizeLogToken(r.URL.Path)),
					slog.Any("panic", rec),
					slog.String("stack", string(debug.Stack())),
				)
				WriteSafeError(w, r, http.StatusInternalServerError, ErrCodeInternal, "internal error", nil)
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// SecurityHeaders sets conservative response headers for JSON APIs.
func SecurityHeaders() Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("X-Frame-Options", "DENY")
			h.Set("Referrer-Policy", "no-referrer")
			h.Set("Cache-Control", "no-store")
			next.ServeHTTP(w, r)
		})
	}
}

// MaxBytesBy bounds request bodies with http.MaxBytesReader; limit decides the
// limit from the request path. A limit <= 0 falls back to 1 MiB. Use it when
// the rule is not a path prefix (see MaxBytes).
func MaxBytesBy(limit func(path string) int64) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := limit(r.URL.Path)
			if n <= 0 {
				n = 1 << 20
			}
			r.Body = http.MaxBytesReader(w, r.Body, n)
			next.ServeHTTP(w, r)
		})
	}
}

// MaxBytes bounds request bodies with http.MaxBytesReader. Requests whose
// path starts with one of the large-body prefixes get largeLimit instead
// (uploads, documents, attachments). Limits <= 0 fall back to 1 MiB and
// 10 MiB.
func MaxBytes(defaultLimit, largeLimit int64, largePrefixes ...string) Middleware {
	if defaultLimit <= 0 {
		defaultLimit = 1 << 20
	}
	if largeLimit <= 0 {
		largeLimit = 10 << 20
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			limit := defaultLimit
			for _, p := range largePrefixes {
				if p != "" && strings.HasPrefix(r.URL.Path, p) {
					limit = largeLimit
					break
				}
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
			next.ServeHTTP(w, r)
		})
	}
}
