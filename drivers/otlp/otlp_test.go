package otlp_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	weftotlp "github.com/omarmaarouf18/weft/drivers/otlp"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// collector records OTLP/JSON requests.
type collector struct {
	mu     sync.Mutex
	bodies []map[string]any
	header http.Header
	srv    *httptest.Server
}

func newCollector(t *testing.T) *collector {
	c := &collector{}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/traces" || r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			http.Error(w, "not json", http.StatusBadRequest)
			return
		}
		c.mu.Lock()
		c.bodies = append(c.bodies, m)
		c.header = r.Header.Clone()
		c.mu.Unlock()
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func TestExporterEncodesOTLPJSON(t *testing.T) {
	c := newCollector(t)
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(weftotlp.NewExporter(c.srv.URL+"/v1/traces", map[string]string{"x-api-key": "k"}, http.DefaultClient)))
	tr := tp.Tracer("weft/test", trace.WithInstrumentationVersion("1.0"))
	ctx, parent := tr.Start(context.Background(), "parent", trace.WithSpanKind(trace.SpanKindServer))
	_, child := tr.Start(ctx, "child", trace.WithSpanKind(trace.SpanKindClient))
	child.SetAttributes(attribute.String("http.method", "GET"), attribute.Int64("http.status", 500), attribute.Bool("retry", true), attribute.StringSlice("tags", []string{"a", "b"}))
	child.AddEvent("retrying", trace.WithAttributes(attribute.Int("attempt", 2)))
	child.SetStatus(codes.Error, "backend down")
	child.End()
	parent.End()
	_ = tp.Shutdown(context.Background())

	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.bodies) != 2 || c.header.Get("X-Api-Key") != "k" {
		t.Fatalf("got %d exports, header %v", len(c.bodies), c.header)
	}
	raw, _ := json.Marshal(c.bodies[0])
	s := string(raw)
	for _, want := range []string{
		`"name":"child"`, `"kind":3`, `"name":"weft/test"`, `"version":"1.0"`,
		`"key":"http.status","value":{"intValue":"500"}`, `"key":"retry","value":{"boolValue":true}`,
		`"arrayValue":{"values":[{"stringValue":"a"},{"stringValue":"b"}]}`,
		`"name":"retrying"`, `"status":{"code":2,"message":"backend down"}`, `"parentSpanId":"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("export lacks %s\n%s", want, s)
		}
	}
	span := c.bodies[0]["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"].([]any)[0].(map[string]any)
	if len(span["traceId"].(string)) != 32 || len(span["spanId"].(string)) != 16 {
		t.Fatalf("ids must be hex: %v %v", span["traceId"], span["spanId"])
	}
}

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestDriverExportsTheServiceSpans(t *testing.T) {
	c := newCollector(t)
	d := weftotlp.New(weftotlp.Required())
	s, err := service.New("orders", service.WithGetenv(envOf(map[string]string{
		"APP_ENV": "test", "PORT": "0", "GRPC_PORT": "0", "OTEL_EXPORTER_OTLP_ENDPOINT": c.srv.URL + "/",
	})), service.WithRegistry(obs.NewRegistry()), service.With(d))
	if err != nil {
		t.Fatal(err)
	}
	_, span := otel.Tracer("app").Start(context.Background(), "work")
	span.End()
	if err := s.Shutdown(context.Background()); err != nil { // flushes the batcher
		t.Fatal(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	raw, _ := json.Marshal(c.bodies)
	if !strings.Contains(string(raw), `"name":"work"`) || !strings.Contains(string(raw), `"stringValue":"orders"`) {
		t.Fatalf("collector got %s", raw)
	}
}

func TestDriverConfiguration(t *testing.T) {
	cases := map[string]struct {
		env  map[string]string
		want string
	}{
		"required outside dev":   {map[string]string{"APP_ENV": "production"}, "OTEL_EXPORTER_OTLP_ENDPOINT"},
		"plain http outside dev": {map[string]string{"APP_ENV": "production", "OTEL_EXPORTER_OTLP_ENDPOINT": "http://collector:4318"}, "must be https"},
		"bad ratio":              {map[string]string{"APP_ENV": "test", "OTEL_EXPORTER_OTLP_ENDPOINT": "http://c:4318", "OTEL_TRACES_SAMPLER_ARG": "2"}, "between 0 and 1"},
		"bad headers":            {map[string]string{"APP_ENV": "test", "OTEL_EXPORTER_OTLP_ENDPOINT": "http://c:4318", "OTEL_EXPORTER_OTLP_HEADERS": "secretvalue"}, "key=value"},
	}
	for name, c := range cases {
		_, err := service.New("orders", service.WithGetenv(envOf(c.env)), service.WithRegistry(obs.NewRegistry()), service.With(weftotlp.New(weftotlp.Required())))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
		if err != nil && strings.Contains(err.Error(), "secretvalue") {
			t.Errorf("%s: error leaks a header value", name)
		}
	}
}

func TestNewInstallsTracingHooks(t *testing.T) {
	weftotlp.New()
	tp := sdktrace.NewTracerProvider()
	defer tp.Shutdown(context.Background())
	ctx, span := tp.Tracer("t").Start(context.Background(), "op")
	defer span.End()
	h := obs.InjectTrace(ctx, nil)
	if h["traceparent"] == "" {
		t.Fatalf("no traceparent injected after otlp.New: %v", h)
	}
	if _, ok := obs.Transport(http.DefaultTransport).(*http.Transport); ok {
		t.Fatal("obs.Transport is not wrapped after otlp.New")
	}
}

// Query strings carry one-time tokens, signed links and personal data: none
// of it may reach the tracing backend, and the handler and the server called
// must still get the real URL.
func TestSpansNeverCarryTheQuery(t *testing.T) {
	weftotlp.New()
	rec := tracetest.NewSpanRecorder()
	old := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	defer otel.SetTracerProvider(old)

	var upstream []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { upstream = append(upstream, r.RequestURI) }))
	defer up.Close()
	client := &http.Client{Transport: obs.Transport(nil)}
	var seen string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /verify/{id}", func(w http.ResponseWriter, r *http.Request) {
		seen = r.URL.String() + " " + r.URL.Query().Get("ticket")
		if err := r.ParseMultipartForm(1); err != nil {
			t.Error(err)
		}
		for _, path := range []string{"/signed?ticket=s3cret-out", "/plain"} { // the second must not inherit any other URL
			req, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, up.URL+path, nil)
			res, err := client.Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			res.Body.Close()
			if got := res.Request.URL.String(); got != up.URL+path {
				t.Errorf("response's request URL = %s", got)
			}
		}
	})
	h := obs.NewHTTPMetrics(obs.NewRegistry()).Middleware("orders")(mux)
	body := "--b\r\nContent-Disposition: form-data; name=\"f\"; filename=\"f\"\r\n\r\ndata\r\n--b--\r\n"
	r := httptest.NewRequest(http.MethodPost, "/verify/7?ticket=s3cret-in", strings.NewReader(body))
	r.Header.Set("Content-Type", "multipart/form-data; boundary=b")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	if w.Code != http.StatusOK || seen != "/verify/7?ticket=s3cret-in s3cret-in" {
		t.Fatalf("code %d, handler saw %q", w.Code, seen)
	}
	if r.MultipartForm == nil || r.URL.RawQuery != "ticket=s3cret-in" {
		t.Errorf("net/http's request changed: form %v, url %v", r.MultipartForm, r.URL)
	}
	if len(upstream) != 2 || upstream[0] != "/signed?ticket=s3cret-out" || upstream[1] != "/plain" {
		t.Errorf("upstream got %q", upstream)
	}
	spans := rec.Ended()
	if len(spans) != 3 {
		t.Fatalf("%d spans, want 3", len(spans))
	}
	var names []string
	for _, sp := range spans {
		names = append(names, sp.Name())
		for _, a := range sp.Attributes() {
			if strings.Contains(a.Value.Emit(), "s3cret") || strings.Contains(a.Value.Emit(), "ticket") || a.Key == "url.query" {
				t.Errorf("span %s records %s=%s", sp.Name(), a.Key, a.Value.Emit())
			}
		}
	}
	if names[2] != "POST /verify/{id}" {
		t.Errorf("span names %q, want the route pattern last", names)
	}
}

// TestCallFromABusHandlerHasASpan: the context of a bus handler holds only the
// publisher's span context, read from the message headers. A call made there
// must still get a client span, as a child of the publisher's span.
func TestCallFromABusHandlerHasASpan(t *testing.T) {
	weftotlp.New()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer srv.Close()

	ctx, publisher := otel.Tracer("app").Start(context.Background(), "publish")
	headers := obs.InjectTrace(ctx, nil)
	publisher.End()
	handlerCtx := obs.ExtractTrace(context.Background(), headers)

	req, err := http.NewRequestWithContext(handlerCtx, http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: obs.Transport(nil)}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	for _, sp := range rec.Ended() {
		if sp.SpanKind() == trace.SpanKindClient {
			if sp.Parent().SpanID() != publisher.SpanContext().SpanID() || sp.SpanContext().TraceID() != publisher.SpanContext().TraceID() {
				t.Fatalf("the client span is not a child of the publisher's span: %v", sp.Parent())
			}
			return
		}
	}
	t.Fatalf("no client span among %d spans", len(rec.Ended()))
}
