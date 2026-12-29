package otlp

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/omarmaarouf18/weft/kit/obs"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/embedded"
)

// installTracing plugs OpenTelemetry into the kit's tracing seam: W3C trace
// context and baggage propagation, a server span per HTTP request, client
// spans on obs.Transport, and trace context in bus message headers. The kit
// itself links none of this; only a service that uses this driver does.
func installTracing() {
	prop := propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{})
	otel.SetTextMapPropagator(prop)
	obs.UseTracing(obs.Tracing{
		Handler: func(next http.Handler, service string) http.Handler {
			return withoutQuery(otelhttp.NewHandler(restoreQuery(next), service,
				otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
					if r.Pattern != "" {
						return r.Pattern
					}
					return r.Method
				})))
		},
		Transport: func(base http.RoundTripper) http.RoundTripper { return tracedTransport(base) },
		Inject: func(ctx context.Context, h map[string]string) {
			otel.GetTextMapPropagator().Inject(ctx, propagation.MapCarrier(h))
		},
		Extract: func(ctx context.Context, h map[string]string) context.Context {
			return otel.GetTextMapPropagator().Extract(ctx, propagation.MapCarrier(h))
		},
	})
}

// A query string often holds a secret (a one-time token, a signed link, an
// email address), and spans leave the service for the tracing backend. The
// instrumentation records it as url.query and url.full, so it is only ever
// shown the URL without a query; the handler, or the base transport, gets the
// real one back from the request context.

type fullURLKey struct{}

// hideQuery returns a copy of r whose URL has no query, with the real URL in
// its context. It always stores the URL, also when there is no query: the
// context of an outgoing request usually descends from the incoming one, and
// must not bring that request's URL along.
func hideQuery(r *http.Request) *http.Request {
	r2 := r.WithContext(context.WithValue(r.Context(), fullURLKey{}, r.URL))
	if r.URL != nil {
		u := *r.URL
		u.RawQuery, u.ForceQuery = "", false
		u.Opaque, _, _ = strings.Cut(u.Opaque, "?") // sent as it is, query included
		r2.URL = &u
	}
	return r2
}

// fullURL is the URL hideQuery put away, or nil.
func fullURL(r *http.Request) *url.URL {
	u, _ := r.Context().Value(fullURLKey{}).(*url.URL)
	return u
}

func withoutQuery(traced http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r2 := hideQuery(r)
		// net/http removes the temporary files of the form it knows.
		defer func() {
			if r2.MultipartForm != nil {
				r.MultipartForm = r2.MultipartForm
			}
		}()
		traced.ServeHTTP(w, r2)
	})
}

func restoreQuery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u := fullURL(r); u != nil {
			// In place, not on a copy: the instrumentation reads r.Pattern,
			// which the mux sets on the request it is given, for the span name.
			r.URL = u
		}
		next.ServeHTTP(w, r)
	})
}

func tracedTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	traced := otelhttp.NewTransport(roundTripper(func(r *http.Request) (*http.Response, error) {
		if u := fullURL(r); u != nil {
			r = r.WithContext(r.Context()) // a RoundTripper must not change the request it gets
			r.URL = u
		}
		return base.RoundTrip(r)
	}), otelhttp.WithTracerProvider(globalProvider{}))
	return roundTripper(func(r *http.Request) (*http.Response, error) { return traced.RoundTrip(hideQuery(r)) })
}

// globalProvider makes the client spans with OpenTelemetry's current global
// provider. Without it otelhttp asks the span in the request's context, and in
// a bus handler that is the publisher's span, known only from the message
// headers: its provider records nothing, so the call would have no span.
type globalProvider struct{ embedded.TracerProvider }

func (globalProvider) Tracer(name string, opts ...trace.TracerOption) trace.Tracer {
	return globalTracer{name: name, opts: opts}
}

type globalTracer struct {
	embedded.Tracer
	name string
	opts []trace.TracerOption
}

func (t globalTracer) Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	return otel.GetTracerProvider().Tracer(t.name, t.opts...).Start(ctx, name, opts...)
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
