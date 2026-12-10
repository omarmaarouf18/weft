package service

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/bus"
	"github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/kv"
	"github.com/omarmaarouf18/weft/kit/obs"
)

// fakeDriver records its lifecycle and provides what it is told to.
type fakeDriver struct {
	name     string
	required bool
	caps     Capabilities
	openErr  error

	mu     sync.Mutex
	events *[]string
	url    string
}

func (d *fakeDriver) Name() string { return d.name }

func (d *fakeDriver) Configure(env *config.Env, cfg Config) {
	d.url = env.String("FAKE_"+strings.ToUpper(d.name)+"_URL", "")
	if d.required && !cfg.Dev && d.url == "" {
		env.Check(errors.New("config: FAKE_" + strings.ToUpper(d.name) + "_URL is required outside dev"))
	}
	d.log("configure " + d.name)
}

func (d *fakeDriver) Open(_ context.Context, s *Service) error {
	d.log("open " + d.name)
	if d.openErr != nil {
		return d.openErr
	}
	s.Health.Add(d.name, func(context.Context) error { return nil })
	s.OnShutdown(func(context.Context) error { d.log("close " + d.name); return nil })
	return s.Provide(d.name, d.caps)
}

func (d *fakeDriver) log(e string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	*d.events = append(*d.events, e)
}

func newWithDrivers(env map[string]string, drivers ...Driver) (*Service, error) {
	m := map[string]string{"APP_ENV": "test", "PORT": "0", "GRPC_PORT": "0"}
	for k, v := range env {
		m[k] = v
	}
	return New("orders", WithGetenv(envOf(m)), WithRegistry(obs.NewRegistry()), With(drivers...))
}

func TestDriversConfigureThenOpenThenCloseInReverse(t *testing.T) {
	var events []string
	memBus := bus.NewMemory()
	a := &fakeDriver{name: "a", events: &events, caps: Capabilities{Bus: memBus}}
	b := &fakeDriver{name: "b", events: &events, caps: Capabilities{KV: kv.NewMemory(kv.MemoryOptions{})}}
	s, err := newWithDrivers(nil, a, b)
	if err != nil {
		t.Fatal(err)
	}
	if bus.Unwrap(s.Bus) != memBus || s.KV == nil || s.ProvidedBy("bus") != "a" || s.ProvidedBy("kv") != "b" {
		t.Fatalf("capabilities not installed: bus %T by %q, kv %T by %q", s.Bus, s.ProvidedBy("bus"), s.KV, s.ProvidedBy("kv"))
	}
	if s.PubSub == nil || s.Limits == nil || s.ProvidedBy("pubsub") != "" {
		t.Fatal("in dev, capabilities nobody provided get in-process stand-ins")
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	resp, body := get(t, "http://"+local(s.Addr())+"/readyz")
	var rd struct{ Checks map[string]string }
	_ = json.Unmarshal([]byte(body), &rd)
	if resp.StatusCode != 200 || rd.Checks["a"] != "ok" || rd.Checks["b"] != "ok" {
		t.Fatalf("readyz: %d %s", resp.StatusCode, body)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := "configure a,configure b,open a,open b,close b,close a"
	if got := strings.Join(events, ","); got != want {
		t.Fatalf("lifecycle = %s\nwant      %s", got, want)
	}
}

func TestDriverConfigErrorsAreReportedTogether(t *testing.T) {
	var events []string
	_, err := New("orders", WithGetenv(envOf(map[string]string{"APP_ENV": "production"})),
		WithRegistry(obs.NewRegistry()),
		With(&fakeDriver{name: "db", required: true, events: &events}, &fakeDriver{name: "cache", required: true, events: &events}))
	if err == nil {
		t.Fatal("expected configuration errors")
	}
	for _, want := range []string{"FAKE_DB_URL", "FAKE_CACHE_URL"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %s:\n%v", want, err)
		}
	}
	for _, e := range events {
		if strings.HasPrefix(e, "open") {
			t.Fatalf("a driver was opened despite configuration errors: %v", events)
		}
	}
}

func TestTwoDriversCannotProvideTheSameCapability(t *testing.T) {
	var events []string
	_, err := newWithDrivers(nil,
		&fakeDriver{name: "a", events: &events, caps: Capabilities{Bus: bus.NewMemory()}},
		&fakeDriver{name: "b", events: &events, caps: Capabilities{Bus: bus.NewMemory()}})
	if err == nil || !strings.Contains(err.Error(), "bus (already from a)") {
		t.Fatalf("err = %v, want a bus clash", err)
	}
	// b connected before its Provide failed, so it is closed as well.
	if strings.Join(events, ",") != "configure a,configure b,open a,open b,close b,close a" {
		t.Fatalf("a failed start must close what was opened: %v", events)
	}
}

func TestDuplicateDriverNameIsAConfigError(t *testing.T) {
	var events []string
	_, err := newWithDrivers(nil, &fakeDriver{name: "a", events: &events}, &fakeDriver{name: "a", events: &events})
	if err == nil || !strings.Contains(err.Error(), "driver a given twice") {
		t.Fatalf("err = %v", err)
	}
}

func TestDriverOpenErrorStopsStartup(t *testing.T) {
	var events []string
	_, err := newWithDrivers(nil, &fakeDriver{name: "a", events: &events}, &fakeDriver{name: "b", events: &events, openErr: errors.New("refused")})
	if err == nil || !strings.Contains(err.Error(), "driver b: refused") {
		t.Fatalf("err = %v", err)
	}
	if strings.Join(events, ",") != "configure a,configure b,open a,open b,close a" {
		t.Fatalf("lifecycle = %v", events)
	}
}

func TestNoBusDriverFallsBackToMemory(t *testing.T) {
	var events []string
	s, err := newWithDrivers(nil, &fakeDriver{name: "a", events: &events})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := bus.Unwrap(s.Bus).(*bus.Memory); !ok || s.ProvidedBy("bus") != "" {
		t.Fatalf("bus = %T by %q, want the in-memory fallback", s.Bus, s.ProvidedBy("bus"))
	}
}

// writeMTLSFiles creates a throwaway CA and a server/client certificate for
// 127.0.0.1 in dir, so a service can start in production mode.
func writeMTLSFiles(t *testing.T, dir string) (cert, key, ca string) {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafTmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "orders"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caTmpl, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, _ := x509.MarshalECPrivateKey(leafKey)
	write := func(name, typ string, der []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	return write("svc.crt", "CERTIFICATE", leafDER), write("svc.key", "EC PRIVATE KEY", keyDER), write("ca.crt", "CERTIFICATE", caDER)
}

func TestOutsideDevMissingCapabilitiesStayNil(t *testing.T) {
	cert, key, ca := writeMTLSFiles(t, t.TempDir())
	var events []string
	s, err := New("orders", WithGetenv(envOf(map[string]string{
		"APP_ENV": "production", "PORT": "0", "GRPC_PORT": "0",
		"TLS_CERT_PATH": cert, "TLS_KEY_PATH": key, "TLS_CA_PATH": ca,
	})), WithRegistry(obs.NewRegistry()), With(&fakeDriver{name: "a", events: &events}))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())
	if s.KV != nil || s.PubSub != nil || s.Limits != nil {
		t.Fatalf("outside dev, missing capabilities must stay nil: kv %T pubsub %T limits %T", s.KV, s.PubSub, s.Limits)
	}
	if _, ok := bus.Unwrap(s.Bus).(*bus.Memory); !ok {
		t.Fatalf("bus = %T, want the in-process fallback", bus.Unwrap(s.Bus))
	}
}

func TestTokenVerifierFromEnv(t *testing.T) {
	k, _ := jwt.GenerateSigningKey("k1")
	issuerKeys, _ := jwt.NewSigningKeys(k)
	issuer, _ := jwt.New(jwt.Options{Keys: issuerKeys, Dev: true})
	tok, _ := issuer.Issue(jwt.Subject{UserID: "u1"})

	s := newTestService(t, map[string]string{"JWT_PUBLIC_KEYS": k.Public().String()})
	v, err := s.TokenVerifier()
	if err != nil {
		t.Fatal(err)
	}
	if c, err := v.Verify(context.Background(), tok); err != nil || c.UserID != "u1" {
		t.Fatalf("Verify = %v, %v", c, err)
	}
	// Revocation goes through the service's kv store (the dev stand-in here).
	if err := issuer.RevokeAllUserTokens(context.Background(), "u1"); err == nil {
		t.Fatal("an issuer without a store must refuse to revoke")
	}

	s2 := newTestService(t, nil)
	if _, err := s2.TokenVerifier(); err == nil || !strings.Contains(err.Error(), "JWT_PUBLIC_KEYS or JWT_JWKS_URL") {
		t.Fatalf("missing keys: %v", err)
	}
}
