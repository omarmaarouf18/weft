package obs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNoTracingByDefault(t *testing.T) {
	UseTracing(Tracing{})
	if got := Transport(http.DefaultTransport); got != http.DefaultTransport {
		t.Fatalf("Transport wrapped the base without a tracing driver: %T", got)
	}
	if h := InjectTrace(context.Background(), nil); h != nil {
		t.Fatalf("InjectTrace allocated headers without a tracing driver: %v", h)
	}
	ctx := context.Background()
	if ExtractTrace(ctx, map[string]string{"traceparent": "x"}) != ctx {
		t.Fatal("ExtractTrace changed ctx without a tracing driver")
	}
}

func TestTracingHooks(t *testing.T) {
	t.Cleanup(func() { UseTracing(Tracing{}) })
	var wrapped, injected bool
	UseTracing(Tracing{
		Handler: func(next http.Handler, service string) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { wrapped = service == "svc"; next.ServeHTTP(w, r) })
		},
		Inject: func(_ context.Context, h map[string]string) { injected = true; h["traceparent"] = "tp" },
	})
	m := NewHTTPMetrics(NewRegistry())
	m.Middleware("svc")(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	if !wrapped {
		t.Fatal("tracing Handler hook was not used")
	}
	if h := InjectTrace(context.Background(), nil); !injected || h["traceparent"] != "tp" {
		t.Fatalf("Inject hook not used: %v", h)
	}
}
