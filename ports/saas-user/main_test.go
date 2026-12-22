package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	weftmongo "github.com/omarmaarouf18/weft/drivers/mongo"
	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
	"github.com/omarmaarouf18/weft/kit/testutil"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/config"
	gomongo "go.mongodb.org/mongo-driver/v2/mongo"
)

// baseEnv is a complete, valid dev configuration.
func baseEnv(t *testing.T) map[string]string {
	t.Helper()
	sk, err := jwt.GenerateSigningKey("main-test")
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"APP_ENV":              "test",
		"JWT_PUBLIC_KEYS":      sk.Public().String(),
		"PHOTO_SIGNING_SECRET": "photo-signing-secret-for-tests-0123456789",
		"STORAGE_BASE_DIR":     t.TempDir(),
	}
}

func newService(t *testing.T, vars map[string]string) *service.Service {
	t.Helper()
	cfg := baseEnv(t)
	for k, v := range vars {
		if v == "-" {
			delete(cfg, k)
			continue
		}
		cfg[k] = v
	}
	s, err := service.New("user-service", service.WithGetenv(func(k string) string { return cfg[k] }),
		service.WithRegistry(obs.NewRegistry()), service.WithoutBus(),
		service.WithLargeBodies("/users/services/photo"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	return s
}

func testDB(t *testing.T) *gomongo.Database {
	t.Helper()
	uri := os.Getenv("TEST_MONGO_URI")
	if uri == "" {
		t.Skip("TEST_MONGO_URI unset: MongoDB is needed (CI runs this test)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, db, err := weftmongo.Connect(ctx, uri, testutil.ID("user_main"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = db.Drop(c)
		_ = client.Disconnect(c)
	})
	return db
}

// serve sends one request straight to the service's handler. peer, when not
// empty, is the verified certificate name of the caller.
func serve(s *service.Service, method, path, peer string, body io.Reader, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, body)
	for _, h := range hdr {
		k, v, _ := strings.Cut(h, ": ")
		r.Header.Set(k, v)
	}
	if peer != "" {
		r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{DNSNames: []string{peer}}}}}
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

func TestSetupRefusesUnsafeConfiguration(t *testing.T) {
	tests := []struct {
		name string
		vars map[string]string
		want string
	}{
		{"no photo signing secret", map[string]string{"PHOTO_SIGNING_SECRET": "-"}, "PHOTO_SIGNING_SECRET"},
		{"no token keys", map[string]string{"JWT_PUBLIC_KEYS": "-"}, "JWT_"},
		{"conflicting payment flags", map[string]string{"DIGITAL_PAYMENTS_ENABLED": "true", "ELECTRONIC_PAYMENTS_ENABLED": "false"}, "disagree"},
		{"bad deprecated payment flag", map[string]string{"ELECTRONIC_PAYMENTS_ENABLED": "maybe"}, "ELECTRONIC_PAYMENTS_ENABLED"},
		{"no database", nil, "MongoDB"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := service.New("user-service", service.WithGetenv(func(k string) string {
				cfg := baseEnv(t)
				for k2, v := range tt.vars {
					if v == "-" {
						delete(cfg, k2)
						continue
					}
					cfg[k2] = v
				}
				return cfg[k]
			}), service.WithRegistry(obs.NewRegistry()), service.WithoutBus())
			if err != nil {
				t.Fatalf("service.New: %v", err)
			}
			t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
			err = setup(s, nil)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("setup error = %v, want it to mention %q", err, tt.want)
			}
		})
	}
}

// TestCheckEnv: -check-env (service.New up to the first connection) refuses
// what setup refuses.
func TestCheckEnv(t *testing.T) {
	for _, tt := range []struct {
		name, unset string
		set         map[string]string
		want        string // "" accepts
	}{
		{name: "complete"},
		{name: "no photo signing secret", unset: "PHOTO_SIGNING_SECRET", want: "PHOTO_SIGNING_SECRET"},
		{name: "no token keys", unset: "JWT_PUBLIC_KEYS", want: "JWT_PUBLIC_KEYS"},
		{name: "conflicting payment flags", set: map[string]string{"DIGITAL_PAYMENTS_ENABLED": "true", "ELECTRONIC_PAYMENTS_ENABLED": "false"}, want: "disagree"},
		{name: "relative auth-service URL", set: map[string]string{"AUTH_SERVICE_URL": "auth:3002"}, want: "auth-service"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vars := baseEnv(t)
			for k, v := range tt.set {
				vars[k] = v
			}
			delete(vars, tt.unset)
			s, err := service.New("user-service", append(serviceOptions(),
				service.WithGetenv(func(k string) string { return vars[k] }), service.WithRegistry(obs.NewRegistry()))...)
			if err == nil {
				defer s.Shutdown(context.Background())
			}
			if (err == nil) != (tt.want == "") || err != nil && !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("New = %v, want an error naming %q", err, tt.want)
			}
		})
	}
}

func TestSetupDocumentKeyRules(t *testing.T) {
	// Outside dev the kit wants certificates and real stores before setup
	// runs, so the production rules are checked on the validator setup uses.
	if err := config.ValidateDocumentEncryptionKey(config.DevDocumentEncryptionKey); err != nil {
		t.Fatalf("the published key is a valid key (only refused outside dev): %v", err)
	}
	if err := config.ValidateDocumentEncryptionKey("too-short"); err == nil {
		t.Fatal("a short key must be refused")
	}
	s := newService(t, map[string]string{"DOCUMENT_ENCRYPTION_KEY": config.DevDocumentEncryptionKey})
	if !s.Config.Dev {
		t.Fatal("APP_ENV=test must be dev")
	}
	if err := setup(s, testDB(t)); err != nil {
		t.Fatalf("the published key must stay usable in dev: %v", err)
	}
}

func TestRoutes(t *testing.T) {
	s := newService(t, nil)
	if err := setup(s, testDB(t)); err != nil {
		t.Fatalf("setup: %v", err)
	}

	t.Run("health and root say nothing about the environment", func(t *testing.T) {
		w := serve(s, "GET", "/health", "", nil)
		if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"status":"ok","storage":"mongodb"}` {
			t.Fatalf("/health = %d %q", w.Code, w.Body.String())
		}
		w = serve(s, "GET", "/", "", nil)
		var body map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body["service"] != "user-service" || len(body) != 3 {
			t.Fatalf("/ = %d %q", w.Code, w.Body.String())
		}
		if w := serve(s, "GET", "/nope", "", nil); w.Code != 404 {
			t.Fatalf("unknown path = %d, want 404", w.Code)
		}
	})

	t.Run("who may call the internal job view", func(t *testing.T) {
		// path, peer, whether the call must be refused as unauthorized
		matrix := []struct {
			peer    string
			refused bool
		}{
			{"", true},
			{"stranger", true},
			{"api-gateway", true}, // public traffic carries this certificate
			{"chat-service", false},
			{"auth-service", false},
			{"notification-service", false},
			{"reviewer-console", false},
		}
		for _, m := range matrix {
			w := serve(s, "GET", "/users/jobs/get?id=missing", m.peer, nil)
			got := w.Code == http.StatusUnauthorized
			if got != m.refused {
				t.Errorf("as %q: %d %s (refused=%v, want %v)", m.peer, w.Code, strings.TrimSpace(w.Body.String()), got, m.refused)
			}
		}
	})

	t.Run("a spoofed shared-secret header is not an identity", func(t *testing.T) {
		for _, h := range []string{"X-Internal-Token: anything", "X-Gateway-Secret: anything", "X-Gateway-Identity: api-gateway", "X-Service-Name: chat-service"} {
			if w := serve(s, "GET", "/users/jobs/get?id=missing", "", nil, h); w.Code != http.StatusUnauthorized {
				t.Errorf("%s: %d, want 401", h, w.Code)
			}
		}
	})

	t.Run("a reviewer token is only believed from a reviewer relay", func(t *testing.T) {
		// Neither call reaches auth-service: the relay is refused first.
		for _, peer := range []string{"", "stranger", "api-gateway", "chat-service"} {
			w := serve(s, "GET", "/users/admin/jobs", peer, nil, "X-Reviewer-Token: anything")
			if w.Code != http.StatusUnauthorized {
				t.Errorf("as %q: %d %s, want 401", peer, w.Code, strings.TrimSpace(w.Body.String()))
			}
		}
	})

	t.Run("the body limit follows the photo upload path", func(t *testing.T) {
		big := `{"job_id":"` + strings.Repeat("a", 2<<20) + `"}`
		w := serve(s, "POST", "/users/jobs/track", "", strings.NewReader(big), "Content-Type: application/json")
		if w.Code != http.StatusRequestEntityTooLarge && w.Code != http.StatusBadRequest {
			t.Fatalf("2 MiB booking body: %d, want it refused", w.Code)
		}
	})
}

func TestPaymentBypassIsRefusedOutsideDev(t *testing.T) {
	if err := checkBypass(true, false); err == nil || !strings.Contains(err.Error(), "ALLOW_TEST_PAYMENT_BYPASS") {
		t.Fatalf("bypass outside dev: %v, want a refusal", err)
	}
	for _, c := range [][2]bool{{true, true}, {false, true}, {false, false}} {
		if err := checkBypass(c[0], c[1]); err != nil {
			t.Errorf("checkBypass(%v, %v) = %v, want nil", c[0], c[1], err)
		}
	}
}
