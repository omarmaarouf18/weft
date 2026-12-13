package service

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/obs"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/omarmaarouf18/weft/kit/grpcx"
)

// local turns a wildcard listen address into a loopback one.
func local(addr string) string {
	_, port, _ := net.SplitHostPort(addr)
	return "127.0.0.1:" + port
}

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func newTestService(t *testing.T, extra map[string]string) *Service {
	t.Helper()
	m := map[string]string{"APP_ENV": "test", "PORT": "0", "GRPC_PORT": "0"}
	for k, v := range extra {
		m[k] = v
	}
	s, err := New("orders", WithGetenv(envOf(m)), WithRegistry(obs.NewRegistry()))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func get(t *testing.T, url string, hdr ...string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

func TestServiceServesRoutesProbesAndMetrics(t *testing.T) {
	s := newTestService(t, nil)
	s.HandleFunc("GET /orders/{id}", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, 200, map[string]string{"id": r.PathValue("id"), "rid": httpx.RequestIDFrom(r.Context())})
	})
	s.HandleFunc("GET /boom", func(http.ResponseWriter, *http.Request) { panic("kaboom") })
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	base := "http://" + local(s.Addr())

	resp, body := get(t, base+"/orders/42", "X-Request-ID", "abc-123")
	if resp.StatusCode != 200 || !strings.Contains(body, `"id":"42"`) || !strings.Contains(body, `"rid":"abc-123"`) {
		t.Fatalf("route: %d %s", resp.StatusCode, body)
	}
	if resp.Header.Get("X-Request-ID") != "abc-123" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("headers: %v", resp.Header)
	}

	resp, body = get(t, base+"/boom")
	if resp.StatusCode != 500 || strings.Contains(body, "kaboom") {
		t.Fatalf("panic must become a sanitized 500: %d %s", resp.StatusCode, body)
	}

	if resp, _ = get(t, base+"/healthz"); resp.StatusCode != 200 {
		t.Fatalf("healthz %d", resp.StatusCode)
	}
	if resp, _ = get(t, base+"/readyz"); resp.StatusCode != 200 {
		t.Fatalf("readyz %d", resp.StatusCode)
	}
	_, body = get(t, base+"/metrics")
	if !strings.Contains(body, `http_requests_total{service="orders",route="GET /orders/{id}",method="GET",code="2xx"} 1`) {
		t.Fatalf("metrics missing route series:\n%s", body)
	}
	if !strings.Contains(body, `code="5xx"`) {
		t.Fatalf("metrics missing 5xx series:\n%s", body)
	}
}

func TestReadinessFailsWhileDraining(t *testing.T) {
	s := newTestService(t, nil)
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	base := "http://" + local(s.Addr())
	s.Health.Drain()
	resp, body := get(t, base+"/readyz")
	if resp.StatusCode != 503 || !strings.Contains(body, "draining") {
		t.Fatalf("readyz while draining: %d %s", resp.StatusCode, body)
	}
	_ = s.Shutdown(context.Background())
}

func TestBodyLimit(t *testing.T) {
	s := newTestService(t, nil)
	s.HandleFunc("POST /echo", func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(204)
	})
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	resp, err := http.Post("http://"+local(s.Addr())+"/echo", "text/plain", strings.NewReader(strings.Repeat("x", 2<<20)))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("2 MiB body: status %d, want 413", resp.StatusCode)
	}
}

func TestProductionRefusesUnsafeConfig(t *testing.T) {
	_, err := New("orders", WithGetenv(envOf(map[string]string{
		"APP_ENV": "production",
	})), WithRegistry(obs.NewRegistry()))
	if err == nil {
		t.Fatal("expected configuration errors")
	}
	msg := err.Error()
	for _, want := range []string{"mutual TLS"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error does not mention %s:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "short") {
		t.Error("error leaks the secret value")
	}
}

// TestRemovedAuthSettingsAreRefused: the settings of the legacy auth modes
// removed in v1 stop the service at start-up, in dev too, rather than being
// ignored; the error names each variable but never its value.
func TestRemovedAuthSettingsAreRefused(t *testing.T) {
	const fake = "0123456789abcdef0123456789abcdef"
	for _, name := range []string{"JWT_SECRET", "GATEWAY_SECRET", "INTERNAL_SERVICE_TOKEN"} {
		t.Run(name, func(t *testing.T) {
			_, err := New("orders", WithGetenv(envOf(map[string]string{"APP_ENV": "test", name: fake})), WithRegistry(obs.NewRegistry()))
			if err == nil || !strings.Contains(err.Error(), name+" was removed") {
				t.Fatalf("%s set: %v, want a start-up error naming it", name, err)
			}
			if strings.Contains(err.Error(), fake) {
				t.Fatal("the error leaks the value")
			}
		})
	}
	for alg, refused := range map[string]bool{"HS256": true, "hs256": true, "RS256": true, "EdDSA": false, "eddsa": false} {
		_, err := New("orders", WithGetenv(envOf(map[string]string{"APP_ENV": "test", "JWT_ALGORITHM": alg})), WithRegistry(obs.NewRegistry()))
		if got := err != nil && strings.Contains(err.Error(), "JWT_ALGORITHM was removed"); got != refused {
			t.Errorf("JWT_ALGORITHM=%s: refused=%v (%v), want %v", alg, got, err, refused)
		}
	}
	// A value read from NAME_FILE counts as set.
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte(fake), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New("orders", WithGetenv(envOf(map[string]string{"APP_ENV": "test", "JWT_SECRET_FILE": path})), WithRegistry(obs.NewRegistry())); err == nil || !strings.Contains(err.Error(), "JWT_SECRET was removed") {
		t.Fatalf("JWT_SECRET_FILE set: %v", err)
	}
}

func TestGRPCServerStartsWhenUsed(t *testing.T) {
	s := newTestService(t, map[string]string{})
	s.GRPC()
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	conn, err := grpcx.Dial(local(s.GRPCAddr()), grpcx.ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	res, err := grpc_health_v1.NewHealthClient(conn).Check(context.Background(), &grpc_health_v1.HealthCheckRequest{})
	if err != nil || res.Status != grpc_health_v1.HealthCheckResponse_SERVING {
		t.Fatalf("health: %v %v", res, err)
	}
}

func TestClientReadsTargetURLFromEnv(t *testing.T) {
	s := newTestService(t, map[string]string{"USER_SERVICE_URL": "http://users:8080"})
	if _, err := s.Client("user-service"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Client("billing"); err == nil || !strings.Contains(err.Error(), "BILLING_URL") {
		t.Fatalf("missing target error = %v", err)
	}
}

func TestBehindGateway(t *testing.T) {
	// Dev, no TLS: public direct calls are allowed in the dev-only test setup.
	s, err := New("orders", WithGetenv(envOf(map[string]string{
		"APP_ENV": "test", "PORT": "0",
	})), BehindGateway(), WithRegistry(obs.NewRegistry()))
	if err != nil {
		t.Fatal(err)
	}
	s.HandleFunc("GET /orders", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	s.HandleFunc("GET /internal/ping", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	base := "http://" + local(s.Addr())
	if r, _ := get(t, base+"/orders"); r.StatusCode != 200 {
		t.Fatalf("dev direct public call: %d", r.StatusCode)
	}
	if r, _ := get(t, base+"/internal/ping"); r.StatusCode != 200 {
		t.Fatalf("/internal/ is guarded by ServicesOnly, not by the gateway check: %d", r.StatusCode)
	}
	if r, _ := get(t, base+"/healthz"); r.StatusCode != 200 {
		t.Fatalf("probes stay reachable: %d", r.StatusCode)
	}
}

func TestPublicListenerKeepsMetricsInternal(t *testing.T) {
	s, err := New("gateway", WithGetenv(envOf(map[string]string{"APP_ENV": "test", "PORT": "0", "ADMIN_PORT": "0"})), PublicListener(), WithRegistry(obs.NewRegistry()))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	pub, admin := "http://"+local(s.Addr()), "http://"+local(s.AdminAddr())
	for _, p := range []string{"/metrics", "/readyz"} {
		if r, _ := get(t, pub+p); r.StatusCode == 200 {
			t.Fatalf("public %s must not be served", p)
		}
		if r, _ := get(t, admin+p); r.StatusCode != 200 {
			t.Fatalf("admin %s: %d", p, r.StatusCode)
		}
	}
	if r, _ := get(t, pub+"/healthz"); r.StatusCode != 200 {
		t.Fatal("public liveness probe")
	}
}

func TestSlowHeadersAreCut(t *testing.T) {
	s := newTestService(t, nil)
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	conn, err := net.Dial("tcp", local(s.Addr()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte("GET /healthz HTTP/1.1\r\nHost: x\r\n"))
	_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
	buf := make([]byte, 64)
	start := time.Now()
	_, err = conn.Read(buf)
	if err == nil && time.Since(start) > 7*time.Second {
		t.Fatal("server kept a half-sent request open")
	}
	if time.Since(start) > 7*time.Second {
		t.Fatal("ReadHeaderTimeout did not close the connection")
	}
}

func TestProbeRejectsBadPort(t *testing.T) {
	t.Setenv("PORT", "8080/../../evil")
	if probe(false) != 1 {
		t.Fatal("a non-numeric PORT must fail the health check")
	}
}

// serverPort starts srv and returns its port.
func serverPort(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	t.Cleanup(srv.Close)
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func healthz() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
}

// A gateway behind a TLS terminator serves plain HTTP on its public port while
// TLS_* files (outbound mTLS) are set: the probe must stay on plain HTTP.
func TestProbePlainPublicListenerWithOutboundTLSFiles(t *testing.T) {
	t.Setenv("PORT", serverPort(t, httptest.NewServer(healthz())))
	t.Setenv("TLS_CERT_PATH", "/nonexistent/cert.pem")
	t.Setenv("TLS_KEY_PATH", "/nonexistent/key.pem")
	t.Setenv("TLS_CA_PATH", "/nonexistent/ca.pem")
	t.Setenv("PUBLIC_TLS_CERT_PATH", "")
	if probe(true) != 0 {
		t.Fatal("a plain public listener must be probed over plain HTTP")
	}
}

// A public listener with PUBLIC_TLS_CERT_PATH set is probed over TLS.
func TestProbeTLSPublicListener(t *testing.T) {
	t.Setenv("PORT", serverPort(t, httptest.NewTLSServer(healthz())))
	t.Setenv("PUBLIC_TLS_CERT_PATH", "/nonexistent/public.pem")
	if probe(true) != 0 {
		t.Fatal("a TLS public listener must be probed over HTTPS")
	}
}

// A non-public service with server-only TLS files is still probed over TLS.
func TestProbeServerOnlyTLSService(t *testing.T) {
	t.Setenv("PORT", serverPort(t, httptest.NewTLSServer(healthz())))
	t.Setenv("TLS_CERT_PATH", "/nonexistent/cert.pem")
	t.Setenv("TLS_KEY_PATH", "/nonexistent/key.pem")
	t.Setenv("TLS_CA_PATH", "")
	t.Setenv("PUBLIC_TLS_CERT_PATH", "")
	if probe(false) != 0 {
		t.Fatal("a TLS service must be probed over HTTPS")
	}
}
