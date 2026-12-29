package service

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth"
	"github.com/omarmaarouf18/weft/kit/obs"
)

// pki is a throwaway internal CA issuing service certificates.
type pki struct {
	t      *testing.T
	dir    string
	ca     *x509.Certificate
	caKey  *ecdsa.PrivateKey
	caPath string
	serial int64
}

func newPKI(t *testing.T) *pki {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "internal-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(der)
	p := &pki{t: t, dir: t.TempDir(), ca: ca, caKey: key, serial: 1}
	p.caPath = p.write("ca.crt", "CERTIFICATE", der)
	return p
}

func (p *pki) write(name, typ string, der []byte) string {
	path := filepath.Join(p.dir, name)
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600); err != nil {
		p.t.Fatal(err)
	}
	return path
}

// issue returns cert and key files for service name (DNS SAN name, plus
// 127.0.0.1 so tests can dial it).
func (p *pki) issue(name string) (certPath, keyPath string) {
	p.serial++
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(p.serial), Subject: pkix.Name{CommonName: name},
		DNSNames: []string{name}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.ca, &key.PublicKey, p.caKey)
	if err != nil {
		p.t.Fatal(err)
	}
	kd, _ := x509.MarshalECPrivateKey(key)
	return p.write(name+".crt", "CERTIFICATE", der), p.write(name+".key", "EC PRIVATE KEY", kd)
}

// client is an mTLS client presenting name's certificate.
func (p *pki) client(name string) *http.Client {
	certPath, keyPath := p.issue(name)
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		p.t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(p.ca)
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		Certificates: []tls.Certificate{pair}, RootCAs: roots, MinVersion: tls.VersionTLS12,
	}}}
}

// Production, real mutual TLS: callers are told apart by their certificates
// with no shared secret configured anywhere.
func TestServiceIdentityFromCertificates(t *testing.T) {
	p := newPKI(t)
	cert, key := p.issue("orders")
	s, err := New("orders", WithGetenv(envOf(map[string]string{
		"APP_ENV": "production", "PORT": "0", "GRPC_PORT": "0",
		"TLS_CERT_PATH": cert, "TLS_KEY_PATH": key, "TLS_CA_PATH": p.caPath,
	})), BehindGateway(), WithoutBus(), WithRegistry(obs.NewRegistry()))
	if err != nil {
		t.Fatal(err)
	}
	ok := func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(auth.ServiceFrom(r.Context()))) }
	s.HandleFunc("GET /orders", ok)
	s.Handle("GET /internal/any", s.ServicesOnly()(http.HandlerFunc(ok)))
	s.Handle("GET /internal/billing-only", s.ServicesOnly("billing")(http.HandlerFunc(ok)))
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	base := "https://" + local(s.Addr())

	gateway, billing, users := p.client("gateway"), p.client("billing"), p.client("users")
	cases := []struct {
		who    string
		c      *http.Client
		path   string
		status int
		body   string
	}{
		{"gateway", gateway, "/orders", 200, ""},
		{"billing", billing, "/orders", 401, ""}, // public routes only through the gateway
		{"billing", billing, "/internal/any", 200, "billing"},
		{"users", users, "/internal/any", 200, "users"},
		{"gateway", gateway, "/internal/any", 403, ""}, // never through the gateway
		{"billing", billing, "/internal/billing-only", 200, "billing"},
		{"users", users, "/internal/billing-only", 403, ""},
	}
	for _, c := range cases {
		resp, err := c.c.Get(base + c.path)
		if err != nil {
			t.Fatalf("%s %s: %v", c.who, c.path, err)
		}
		b := make([]byte, 64)
		n, _ := resp.Body.Read(b)
		resp.Body.Close()
		if resp.StatusCode != c.status || (c.body != "" && string(b[:n]) != c.body) {
			t.Errorf("%s %s = %d %q, want %d %q", c.who, c.path, resp.StatusCode, b[:n], c.status, c.body)
		}
	}

	// A certificate from another CA never gets past the handshake.
	if _, err := newPKI(t).client("gateway").Get(base + "/orders"); err == nil {
		t.Fatal("a certificate from a foreign CA was accepted")
	}
}

// Forgetting ServicesOnly on an /internal/ route must not open it to the
// internet on a public listener.
func TestInternalRouteNeedsACertificateOnAPublicListener(t *testing.T) {
	p := newPKI(t)
	cert, key := p.issue("gateway")
	env := map[string]string{"APP_ENV": "production", "PORT": "0", "ADMIN_PORT": "0", "DRAIN_DELAY": "0s",
		"TLS_CERT_PATH": cert, "TLS_KEY_PATH": key, "TLS_CA_PATH": p.caPath}
	s, err := New("edge", WithGetenv(func(k string) string { return env[k] }), WithRegistry(obs.NewRegistry()), PublicListener(), WithoutBus())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }
	s.HandleFunc("GET /internal/stats", ok)
	s.Handle("/internal/reset", http.HandlerFunc(ok))
	s.HandleFunc("GET /orders", ok)
	for path, want := range map[string]int{"/internal/stats": 401, "/internal/reset": 401, "/orders": 204} {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != want {
			t.Errorf("GET %s without a certificate = %d, want %d", path, w.Code, want)
		}
	}
	peer := httptest.NewRequest("GET", "/internal/stats", nil)
	peer.TLS = p.peer("billing")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, peer)
	if w.Code != 204 {
		t.Errorf("a service with a certificate = %d, want 204", w.Code)
	}
}

// peer is the connection state of a caller that presented name's certificate.
func (p *pki) peer(name string) *tls.ConnectionState {
	certPath, keyPath := p.issue(name)
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		p.t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		p.t.Fatal(err)
	}
	return &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf, p.ca}}}
}

// A renewed certificate and CA reach a running service's listener and its
// outbound client (Service.HTTPClient) without a restart. The rules of the
// reload are tested in kit/tlsx; this checks that the service uses it.
func TestCertificatesReloadWithoutRestart(t *testing.T) {
	t.Parallel()
	start := func(p *pki, name string) (*Service, string) {
		cert, key := p.issue(name)
		s, err := New(name, WithGetenv(envOf(map[string]string{
			"APP_ENV": "production", "PORT": "0", "GRPC_PORT": "0", "DRAIN_DELAY": "0s",
			"TLS_CERT_PATH": cert, "TLS_KEY_PATH": key, "TLS_CA_PATH": p.caPath,
		})), WithoutBus(), WithRegistry(obs.NewRegistry()))
		if err != nil {
			t.Fatal(err)
		}
		s.Handle("GET /internal/who", s.ServicesOnly()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(auth.ServiceFrom(r.Context())))
		})))
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
		return s, "https://" + local(s.Addr()) + "/internal/who"
	}
	p := newPKI(t)
	_, url := start(p, "billing")
	orders, _ := start(p, "orders")
	client := orders.HTTPClient()
	// call returns the CA that issued the server's certificate.
	call := func() (*x509.Certificate, error) {
		client.CloseIdleConnections()
		resp, err := client.Get(url)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if string(b) != "orders" {
			t.Fatalf("billing saw the caller as %q", b)
		}
		chain := resp.TLS.VerifiedChains[0]
		return chain[len(chain)-1], nil
	}
	if ca, err := call(); err != nil || !ca.Equal(p.ca) {
		t.Fatalf("before the change: %v", err)
	}

	// A new CA with the same file names: everything changes at once.
	next := newPKI(t)
	next.dir = p.dir
	next.write("ca.crt", "CERTIFICATE", next.ca.Raw)
	next.issue("billing")
	next.issue("orders")
	deadline := time.Now().Add(30 * time.Second) // files are looked at every few seconds
	for {
		ca, err := call()
		if err == nil && ca.Equal(next.ca) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the new certificates are not in use: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
