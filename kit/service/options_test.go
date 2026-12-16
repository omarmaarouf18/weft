package service

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/omarmaarouf18/weft/kit/auth"
	"github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/obs"
)

// TestPublicListenerWithInternalIdentity runs the real TLS listener of an
// internet-facing service that also serves the mesh: callers that dial the
// internal name get the mesh certificate and are identified by their own,
// everyone else gets the public certificate, and a client certificate that is
// presented must come from the internal CA.
func TestPublicListenerWithInternalIdentity(t *testing.T) {
	mesh, edge, foreign := newPKI(t), newPKI(t), newPKI(t)
	meshCert, meshKey := mesh.issue("api-gateway")
	edgeCert, edgeKey := edge.issue("edge.example")
	s, err := New("api-gateway", WithGetenv(envOf(map[string]string{
		"APP_ENV": "production", "PORT": "0", "ADMIN_PORT": "0", "GATEWAY_IDENTITY": "api-gateway",
		"TLS_CERT_PATH": meshCert, "TLS_KEY_PATH": meshKey, "TLS_CA_PATH": mesh.caPath,
		"PUBLIC_TLS_CERT_PATH": edgeCert, "PUBLIC_TLS_KEY_PATH": edgeKey,
	})), PublicListener(), WithInternalIdentity("api-gateway"), WithoutBus(), WithRegistry(obs.NewRegistry()))
	if err != nil {
		t.Fatal(err)
	}
	who := func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(auth.ServiceFrom(r.Context()))) }
	s.HandleFunc("GET /public", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("public")) })
	s.Handle("GET /internal/who", s.ServicesOnly("auth-service")(http.HandlerFunc(who)))
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	addr := local(s.Addr())

	pool := func(p *pki) *x509.CertPool {
		c := x509.NewCertPool()
		c.AddCert(p.ca)
		return c
	}
	get := func(serverName, path string, roots *x509.CertPool, client *pki, clientName string) (int, string, *tls.ConnectionState, error) {
		cfg := &tls.Config{ServerName: serverName, RootCAs: roots, MinVersion: tls.VersionTLS12}
		if client != nil {
			cert, key := client.issue(clientName)
			pair, err := tls.LoadX509KeyPair(cert, key)
			if err != nil {
				t.Fatal(err)
			}
			// Always send it, even when its issuer is not one the server lists.
			cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &pair, nil }
		}
		conn, err := tls.Dial("tcp", addr, cfg)
		if err != nil {
			return 0, "", nil, err
		}
		state := conn.ConnectionState()
		_ = conn.Close()
		tr := &http.Transport{TLSClientConfig: cfg, DialTLSContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return tls.Dial("tcp", addr, cfg)
		}}
		defer tr.CloseIdleConnections()
		resp, err := (&http.Client{Transport: tr}).Get("https://" + serverName + path)
		if err != nil {
			return 0, "", &state, err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), &state, nil
	}

	// The internal name is served the mesh certificate.
	if _, _, st, err := get("api-gateway", "/public", pool(mesh), nil, ""); err != nil || st.PeerCertificates[0].DNSNames[0] != "api-gateway" {
		t.Fatalf("internal name: %v %v", st, err)
	}
	// Any other name is served the public one, which the mesh CA did not sign.
	if code, body, st, err := get("edge.example", "/public", pool(edge), nil, ""); err != nil || code != 200 || body != "public" || st.PeerCertificates[0].DNSNames[0] != "edge.example" {
		t.Fatalf("public name: %d %q %v %v", code, body, st, err)
	}
	if _, _, _, err := get("edge.example", "/public", pool(mesh), nil, ""); err == nil {
		t.Error("the public certificate verified against the mesh CA")
	}
	// A client certificate is optional, and identifies the caller when given.
	if code, _, _, _ := get("edge.example", "/internal/who", pool(edge), nil, ""); code != http.StatusUnauthorized {
		t.Errorf("no certificate on a service route: %d, want 401", code)
	}
	if code, body, _, err := get("api-gateway", "/internal/who", pool(mesh), mesh, "auth-service"); err != nil || code != 200 || body != "auth-service" {
		t.Errorf("auth-service on the internal name: %d %q %v", code, body, err)
	}
	if code, body, _, err := get("edge.example", "/internal/who", pool(edge), mesh, "auth-service"); err != nil || code != 200 || body != "auth-service" {
		t.Errorf("auth-service on the public name: %d %q %v", code, body, err)
	}
	if code, _, _, _ := get("api-gateway", "/internal/who", pool(mesh), mesh, "user-service"); code != http.StatusForbidden {
		t.Errorf("another service: %d, want 403", code)
	}
	// A certificate from another CA is refused at the handshake.
	if _, _, _, err := get("api-gateway", "/public", pool(mesh), foreign, "auth-service"); err == nil {
		t.Error("a certificate from another CA was accepted")
	}
}

// TestInternalIdentityNeedsThePublicCertificateOutsideDev: the edge proxy
// calls over https, so a listener without its certificate is a start-up error.
func TestInternalIdentityNeedsThePublicCertificateOutsideDev(t *testing.T) {
	mesh := newPKI(t)
	cert, key := mesh.issue("api-gateway")
	vars := map[string]string{
		"APP_ENV": "production", "PORT": "0",
		"TLS_CERT_PATH": cert, "TLS_KEY_PATH": key, "TLS_CA_PATH": mesh.caPath,
	}
	_, err := New("api-gateway", WithGetenv(envOf(vars)), PublicListener(), WithInternalIdentity("api-gateway"), WithoutBus(), WithRegistry(obs.NewRegistry()))
	if err == nil || !strings.Contains(err.Error(), "PUBLIC_TLS_CERT_PATH") {
		t.Fatalf("err = %v, want it to ask for PUBLIC_TLS_CERT_PATH", err)
	}
	// In dev the same service starts with the one certificate it has.
	s, err := New("api-gateway", WithGetenv(envOf(map[string]string{"APP_ENV": "test"})), PublicListener(), WithInternalIdentity("api-gateway"), WithoutBus(), WithRegistry(obs.NewRegistry()))
	if err != nil {
		t.Fatalf("dev: %v", err)
	}
	_ = s.Shutdown(context.Background())
}

// TestWithConfigCheckIsRunByNewAndCheckEnv: the service's own variables are
// validated before anything connects, so -check-env sees them.
func TestWithConfigCheckIsRunByNewAndCheckEnv(t *testing.T) {
	check := func(env *config.Env, cfg Config) {
		if env.String("ORDERS_TOKEN", "") == "" && !cfg.Dev {
			env.Check(errors.New("config: ORDERS_TOKEN is required"))
		}
	}
	prod := prodEnv(t)
	o := newOptions([]Option{WithGetenv(envOf(prod)), WithoutBus(), WithConfigCheck(check)})
	if _, _, _, _, err := prepare("orders", o); err == nil || !strings.Contains(err.Error(), "ORDERS_TOKEN") {
		t.Fatalf("prepare (what -check-env runs) = %v, want the service's own problem", err)
	}
	if _, err := New("orders", WithGetenv(envOf(prod)), WithoutBus(), WithRegistry(obs.NewRegistry()), WithConfigCheck(check)); err == nil {
		t.Fatal("New must refuse it too")
	}
	prod["ORDERS_TOKEN"] = "x"
	s, err := New("orders", WithGetenv(envOf(prod)), WithoutBus(), WithRegistry(obs.NewRegistry()), WithConfigCheck(check))
	if err != nil {
		t.Fatalf("valid: %v", err)
	}
	_ = s.Shutdown(context.Background())
}

func TestWithBodyLimitDecidesByPath(t *testing.T) {
	limit := func(path string) int64 {
		if strings.Contains(path, "/upload") {
			return 4 << 20
		}
		return 0 // the default, 1 MiB
	}
	s, err := New("orders", WithGetenv(envOf(map[string]string{"APP_ENV": "test"})), WithoutBus(), WithRegistry(obs.NewRegistry()), WithBodyLimit(limit))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	s.HandleFunc("POST /{path...}", func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			http.Error(w, "too large", http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	post := func(path string, n int) int {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest("POST", path, strings.NewReader(strings.Repeat("a", n))))
		return w.Code
	}
	for path, want := range map[string]map[int]int{
		"/orders":           {512 << 10: 204, 2 << 20: 413},
		"/a/b/upload/photo": {2 << 20: 204, 5 << 20: 413},
	} {
		for n, code := range want {
			if got := post(path, n); got != code {
				t.Errorf("POST %s with %d bytes: %d, want %d", path, n, got, code)
			}
		}
	}
}
