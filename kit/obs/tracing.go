package obs

import (
	"context"
	"net/http"
	"sync/atomic"
)

// Tracing is the seam a tracing driver fills. The kit itself depends on no
// tracing library: a service that does not link a tracing driver (such as
// drivers/otlp) pays nothing for it, neither in binary size nor per request.
// Every field is optional; a nil field means "do nothing" for that hook.
type Tracing struct {
	// Handler wraps the HTTP handler of a service to start a server span
	// per request and continue the caller's trace.
	Handler func(next http.Handler, service string) http.Handler
	// Transport wraps an outbound RoundTripper to start client spans and
	// inject the trace context.
	Transport func(base http.RoundTripper) http.RoundTripper
	// Inject writes the trace context of ctx into message headers.
	Inject func(ctx context.Context, headers map[string]string)
	// Extract returns ctx carrying the trace context found in headers.
	Extract func(ctx context.Context, headers map[string]string) context.Context
}

var tracing atomic.Pointer[Tracing]

// UseTracing installs t for the whole process. A tracing driver calls it
// from its constructor, before service.Main builds handlers and clients;
// handlers and transports built earlier keep what they had. A zero Tracing
// removes tracing.
func UseTracing(t Tracing) { tracing.Store(&t) }

func currentTracing() Tracing {
	if t := tracing.Load(); t != nil {
		return *t
	}
	return Tracing{}
}

// InjectTrace writes the trace context of ctx into headers (allocated when
// nil and a tracing driver is installed). Without a driver it returns
// headers unchanged.
func InjectTrace(ctx context.Context, headers map[string]string) map[string]string {
	t := currentTracing()
	if t.Inject == nil {
		return headers
	}
	if headers == nil {
		headers = map[string]string{}
	}
	t.Inject(ctx, headers)
	return headers
}

// ExtractTrace returns ctx carrying the trace context found in headers, or
// ctx unchanged without a tracing driver.
func ExtractTrace(ctx context.Context, headers map[string]string) context.Context {
	t := currentTracing()
	if t.Extract == nil || len(headers) == 0 {
		return ctx
	}
	return t.Extract(ctx, headers)
}

// Setup does nothing. It used to install OpenTelemetry's W3C propagators;
// tracing is now opt-in and drivers/otlp installs them (otlp.New).
//
// Deprecated: remove the call; add drivers/otlp to trace.
func Setup() {}
