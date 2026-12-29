// Package tracing_test sends the traces of a service that uses HTTP, gRPC and
// the bus to a real OpenTelemetry collector and reads them back from the file
// it writes. scripts/otlp-test.sh (`make otlp-test`) starts the collector.
package tracing_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/drivers/grpc"
	"github.com/omarmaarouf18/weft/drivers/grpc/grpcx"
	"github.com/omarmaarouf18/weft/drivers/otlp"
	"github.com/omarmaarouf18/weft/kit/bus"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
	"github.com/omarmaarouf18/weft/kit/svcclient"
	"google.golang.org/grpc/health/grpc_health_v1"
)

// The kinds of a span in OTLP.
const (
	kindServer = 2
	kindClient = 3
)

type span struct {
	TraceID      string `json:"traceId"`
	SpanID       string `json:"spanId"`
	ParentSpanID string `json:"parentSpanId"`
	Name         string `json:"name"`
	Kind         int    `json:"kind"`
}

// TestSpansReachARealCollector: one request that calls gRPC and publishes an
// event, whose handler makes an HTTP call, arrives as one linked trace.
func TestSpansReachARealCollector(t *testing.T) {
	endpoint, file := os.Getenv("TEST_OTLP_ENDPOINT"), os.Getenv("TEST_OTLP_FILE")
	if endpoint == "" || file == "" {
		t.Skip("set TEST_OTLP_ENDPOINT and TEST_OTLP_FILE, or run make otlp-test")
	}
	name := fmt.Sprintf("orders-%d", time.Now().UnixNano()) // tells this run's spans apart
	env := map[string]string{
		"APP_ENV": "test", "PORT": "0", "GRPC_PORT": "0", "DRAIN_DELAY": "0s",
		"OTEL_EXPORTER_OTLP_ENDPOINT": endpoint,
	}
	g := grpc.New()
	s, err := service.New(name, service.WithGetenv(func(k string) string { return env[k] }),
		service.WithRegistry(obs.NewRegistry()), service.With(g, otlp.New(otlp.Required())))
	if err != nil {
		t.Fatal(err)
	}
	stopped := false
	defer func() {
		if !stopped {
			_ = s.Shutdown(context.Background())
		}
	}()

	g.Server() // serves the health service
	var stock *svcclient.Client
	var health grpc_health_v1.HealthClient
	s.HandleFunc("POST /orders", func(w http.ResponseWriter, r *http.Request) {
		if _, err := health.Check(r.Context(), &grpc_health_v1.HealthCheckRequest{}); err != nil {
			t.Errorf("grpc: %v", err)
		}
		if _, err := s.Publish(r.Context(), "orders.created", map[string]string{"id": "1"}); err != nil {
			t.Errorf("publish: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
	})
	s.HandleFunc("GET /stock/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	handled := make(chan error, 1)
	if err := s.Subscribe("orders.created", func(ctx context.Context, _ bus.Message) error {
		handled <- stock.Get(ctx, "/stock/1", nil)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	base := "http://" + local(s.Addr())
	env["STOCK_URL"] = base
	if stock, err = s.Client("stock"); err != nil {
		t.Fatal(err)
	}
	conn, err := grpcx.Dial(local(g.Addr()), grpcx.ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	health = grpc_health_v1.NewHealthClient(conn)

	if err := post(base + "/orders"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-handled:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the event was not handled")
	}
	stopped = true
	if err := s.Shutdown(context.Background()); err != nil { // sends what is queued
		t.Fatal(err)
	}

	const want = 5
	var spans []span
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if spans = received(t, file, name); len(spans) >= want || time.Now().After(deadline) {
			break
		}
	}
	find := func(what string, kind int, spanName string, parent span) span {
		t.Helper()
		for _, sp := range spans {
			if sp.Kind == kind && strings.HasPrefix(sp.Name, spanName) && sp.ParentSpanID == parent.SpanID &&
				(parent.TraceID == "" || sp.TraceID == parent.TraceID) {
				return sp
			}
		}
		t.Fatalf("no span for %s (kind %d, name %q, parent %q) in the collector's output: %+v", what, kind, spanName, parent.SpanID, spans)
		return span{}
	}
	request := find("the HTTP request", kindServer, "POST /orders", span{})
	rpc := find("the gRPC call", kindClient, "grpc.health.v1.Health/Check", request)
	find("the gRPC server", kindServer, "grpc.health.v1.Health/Check", rpc)
	// The call is made by the bus handler: its parent is the request only
	// because the event carried the trace context.
	out := find("the HTTP call of the bus handler", kindClient, "GET", request)
	find("the HTTP server behind it", kindServer, "GET /stock/{id}", out)
}

// post is made by a client without tracing, so the request starts the trace.
func post(url string) error {
	resp, err := http.Post(url, "application/json", nil) // #nosec G107 -- the test's own service
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

func local(addr string) string {
	if rest, ok := strings.CutPrefix(addr, "[::]:"); ok {
		return "127.0.0.1:" + rest
	}
	return addr
}

// received returns the spans of service in the collector's file: one JSON
// export request per line. The last line may still be being written.
func received(t *testing.T, file, service string) []span {
	t.Helper()
	b, err := os.ReadFile(file) // #nosec G304 G703 -- the path scripts/otlp-test.sh passes
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []span
	for sc := bufio.NewReader(bytes.NewReader(b)); ; {
		line, err := sc.ReadBytes('\n')
		if err != nil {
			return out
		}
		var req struct {
			ResourceSpans []struct {
				Resource struct {
					Attributes []struct {
						Key   string
						Value struct{ StringValue string }
					}
				}
				ScopeSpans []struct{ Spans []span }
			}
		}
		if err := json.Unmarshal(line, &req); err != nil {
			t.Fatalf("the collector wrote a line that is not JSON: %v", err)
		}
		for _, rs := range req.ResourceSpans {
			for _, a := range rs.Resource.Attributes {
				if a.Key != "service.name" || a.Value.StringValue != service {
					continue
				}
				for _, ss := range rs.ScopeSpans {
					out = append(out, ss.Spans...)
				}
			}
		}
	}
}
