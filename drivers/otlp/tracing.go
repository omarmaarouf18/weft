package otlp

import (
	"context"
	"net/http"

	"github.com/omarmaarouf18/weft/kit/obs"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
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
			return otelhttp.NewHandler(next, service,
				otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
					if r.Pattern != "" {
						return r.Pattern
					}
					return r.Method
				}))
		},
		Transport: func(base http.RoundTripper) http.RoundTripper { return otelhttp.NewTransport(base) },
		Inject: func(ctx context.Context, h map[string]string) {
			otel.GetTextMapPropagator().Inject(ctx, propagation.MapCarrier(h))
		},
		Extract: func(ctx context.Context, h map[string]string) context.Context {
			return otel.GetTextMapPropagator().Extract(ctx, propagation.MapCarrier(h))
		},
	})
}
