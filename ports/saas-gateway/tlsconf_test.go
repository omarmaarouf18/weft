package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
)

type authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newAuthority(t *testing.T, name string) *authority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return &authority{cert, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// issue returns a certificate for name (its only DNS SAN) in PEM, usable as a
// server and as a client.
func (a *authority) issue(t *testing.T, name string) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:   time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, a.cert, &key.PublicKey, a.key)
	if err != nil {
		t.Fatal(err)
	}
	kd, _ := x509.MarshalECPrivateKey(key)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd})
}

func writeFile(t *testing.T, dir, name string, b []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func (a *authority) clientCert(t *testing.T, name string) tls.Certificate {
	c, k := a.issue(t, name)
	pair, err := tls.X509KeyPair(c, k)
	if err != nil {
		t.Fatal(err)
	}
	return pair
}

// TestListenerServesTwoIdentities starts the gateway's real TLS listener:
// callers that dial api-gateway get the internal certificate and are
// identified by their own, everyone else gets the external one, and a
// presented client certificate must come from the internal CA.
func TestListenerServesTwoIdentities(t *testing.T) {
	internalCA, externalCA, foreignCA := newAuthority(t, "internal-ca"), newAuthority(t, "edge-ca"), newAuthority(t, "foreign-ca")
	dir := t.TempDir()
	inCert, inKey := internalCA.issue(t, "api-gateway")
	exCert, exKey := externalCA.issue(t, "edge.example")
	vars := map[string]string{
		"APP_ENV": "test", "ADMIN_API_TOKEN": adminTok, "GATEWAY_IDENTITY": "api-gateway",
		"TLS_CERT_PATH": writeFile(t, dir, "in.crt", inCert), "TLS_KEY_PATH": writeFile(t, dir, "in.key", inKey),
		"TLS_CA_PATH":          writeFile(t, dir, "ca.crt", internalCA.pem),
		"PUBLIC_TLS_CERT_PATH": writeFile(t, dir, "ex.crt", exCert), "PUBLIC_TLS_KEY_PATH": writeFile(t, dir, "ex.key", exKey),
	}
	s, err := service.New("api-gateway", service.WithGetenv(func(k string) string { return vars[k] }), service.WithRegistry(obs.NewRegistry()),
		service.PublicListener(), service.WithoutBus(), service.WithLargeBodies("/"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	if err := setup(s, nil); err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", s.ServerTLS)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: s.Handler()}
	go srv.Serve(ln)
	t.Cleanup(func() { _ = srv.Close() })

	get := func(path, serverName string, roots *x509.CertPool, client ...tls.Certificate) (int, *tls.ConnectionState, error) {
		cfg := &tls.Config{ServerName: serverName, RootCAs: roots}
		if len(client) > 0 {
			// Always send it, even when its issuer is not one the server lists
			// (Go would otherwise leave it out and the handshake would succeed
			// without a certificate).
			cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &client[0], nil }
		}
		tr := &http.Transport{TLSClientConfig: cfg}
		defer tr.CloseIdleConnections()
		conn, err := tls.Dial("tcp", ln.Addr().String(), tr.TLSClientConfig)
		if err != nil {
			return 0, nil, err
		}
		state := conn.ConnectionState()
		_ = conn.Close()
		tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return tls.Dial("tcp", ln.Addr().String(), tr.TLSClientConfig)
		}
		resp, err := (&http.Client{Transport: tr}).Get("https://" + serverName + path)
		if err != nil {
			return 0, &state, err
		}
		defer resp.Body.Close()
		return resp.StatusCode, &state, nil
	}
	internalRoots, externalRoots := x509.NewCertPool(), x509.NewCertPool()
	internalRoots.AppendCertsFromPEM(internalCA.pem)
	externalRoots.AppendCertsFromPEM(externalCA.pem)

	// Dialling api-gateway: the internal certificate.
	_, st, err := get("/health", "api-gateway", internalRoots)
	if err != nil || st.PeerCertificates[0].DNSNames[0] != "api-gateway" {
		t.Fatalf("api-gateway SNI: %v %v", st, err)
	}
	// Any other name: the external one, which the internal CA did not sign.
	_, st, err = get("/health", "edge.example", externalRoots)
	if err != nil || st.PeerCertificates[0].DNSNames[0] != "edge.example" {
		t.Fatalf("external SNI: %v %v", st, err)
	}
	if _, _, err = get("/health", "edge.example", internalRoots); err == nil {
		t.Error("the external certificate verified against the internal CA")
	}
	// No client certificate is fine (the edge proxy and browsers have none).
	if code, _, err := get("/health", "edge.example", externalRoots); err != nil || code != 200 {
		t.Errorf("no client certificate: %d %v", code, err)
	}
	// Callers are identified by their verified certificate.
	for caller, want := range map[string]int{"auth-service": 200, "reviewer-console": 403, "api-gateway": 403} {
		code, _, err := get("/admin/internal/audit", "api-gateway", internalRoots, internalCA.clientCert(t, caller))
		if err != nil || code != want {
			t.Errorf("/admin/internal/audit as %s: %d %v, want %d", caller, code, err, want)
		}
	}
	// Also over the external name: the certificate is optional there, not ignored.
	if code, _, err := get("/admin/internal/audit", "edge.example", externalRoots, internalCA.clientCert(t, "auth-service")); err != nil || code != 200 {
		t.Errorf("auth-service certificate on the external name: %d %v", code, err)
	}
	// A certificate that does not chain to the internal CA is refused at the handshake.
	if _, _, err := get("/health", "api-gateway", internalRoots, foreignCA.clientCert(t, "auth-service")); err == nil {
		t.Error("a certificate from another CA was accepted")
	}
}

func TestListenerNeedsTLSOutsideDev(t *testing.T) {
	// Outside dev the kit requires mTLS files before setup is reached, so this
	// pins the gateway's own rule on the public certificate.
	s, err := service.New("api-gateway", service.WithGetenv(func(k string) string {
		return map[string]string{"APP_ENV": "test", "ADMIN_API_TOKEN": adminTok}[k]
	}), service.WithRegistry(obs.NewRegistry()), service.PublicListener(), service.WithoutBus())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	if err := listenerTLS(s); err != nil {
		t.Errorf("dev without certificates: %v", err)
	}
	s.Config.Dev = false
	if err := listenerTLS(s); err == nil {
		t.Error("outside dev a plain listener was accepted")
	}
}
