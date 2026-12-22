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
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
	"github.com/omarmaarouf18/weft/kit/testutil"
	gomongo "go.mongodb.org/mongo-driver/v2/mongo"
)

// baseEnv is a complete, valid dev configuration.
func baseEnv() map[string]string {
	return map[string]string{
		"APP_ENV":                 "test",
		"DOCUMENT_SIGNING_SECRET": "document-signing-secret-for-tests-0123456789",
		"RESEND_API_KEY":          "re_test_key",
		"RESEND_FROM_EMAIL":       "Auth <auth@example.com>",
		"STORAGE_BASE_DIR":        "", // replaced per test
	}
}

func newService(t *testing.T, vars map[string]string) *service.Service {
	t.Helper()
	cfg := baseEnv()
	cfg["STORAGE_BASE_DIR"] = t.TempDir()
	for k, v := range vars {
		if v == "-" {
			delete(cfg, k)
			continue
		}
		cfg[k] = v
	}
	s, err := service.New("auth-service", service.WithGetenv(func(k string) string { return cfg[k] }),
		service.WithRegistry(obs.NewRegistry()), service.WithoutBus(),
		service.WithLargeBodies("/auth/kyb/upload", "/auth/kye/upload"))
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
	client, db, err := weftmongo.Connect(ctx, uri, testutil.ID("auth_main"))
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
func serve(s *service.Service, method, path, peer string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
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
		{"no resend key", map[string]string{"RESEND_API_KEY": "-"}, "RESEND_API_KEY"},
		{"no sender", map[string]string{"RESEND_FROM_EMAIL": "-"}, "RESEND_FROM_EMAIL"},
		{"no document signing secret", map[string]string{"DOCUMENT_SIGNING_SECRET": "-"}, "DOCUMENT_SIGNING_SECRET"},
		{"local with a cloudwatch group", map[string]string{"APP_ENV": "local", "CLOUDWATCH_LOG_GROUP": "/prod/auth"}, "CLOUDWATCH_LOG_GROUP"},
		{"no database", nil, "MongoDB"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := setup(newService(t, tt.vars), nil)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("setup error = %v, want it to mention %q", err, tt.want)
			}
		})
	}
}

func TestSetupDocumentKeyRules(t *testing.T) {
	// Outside dev the kit wants certificates and real stores before setup
	// runs, so the production rules are checked on the config the service
	// builds: the dev key is the only one setup accepts in dev.
	s := newService(t, map[string]string{"DOCUMENT_ENCRYPTION_KEY": devDocumentEncryptionKey})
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
		w := serve(s, "GET", "/health", "")
		if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"status":"ok"}` {
			t.Fatalf("/health = %d %q", w.Code, w.Body.String())
		}
		w = serve(s, "GET", "/", "")
		var body map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body["service"] != "auth-service" || len(body) != 3 {
			t.Fatalf("/ = %d %q", w.Code, w.Body.String())
		}
		if w := serve(s, "GET", "/nope", ""); w.Code != 404 {
			t.Fatalf("unknown path = %d, want 404", w.Code)
		}
	})

	t.Run("jwks is for services only", func(t *testing.T) {
		// Without a certificate the route answers only in dev (the kit's
		// ServicesOnly); outside dev it is 401.
		w := serve(s, "GET", "/internal/jwks", "chat-service")
		if w.Code != 200 {
			t.Fatalf("service certificate: %d %s", w.Code, w.Body.String())
		}
		var set struct{ Keys []map[string]any }
		if err := json.Unmarshal(w.Body.Bytes(), &set); err != nil || len(set.Keys) == 0 {
			t.Fatalf("jwks body %q: %v", w.Body.String(), err)
		}
		if _, private := set.Keys[0]["d"]; private {
			t.Fatal("the JWKS carries a private key")
		}
	})

	t.Run("who may call what", func(t *testing.T) {
		// path, peer, whether the call must be refused as unauthorized
		matrix := []struct {
			path, peer string
			refused    bool
		}{
			{"/auth/internal/overview-stats", "", true},
			{"/auth/internal/overview-stats", "stranger", true},
			{"/auth/internal/overview-stats", "api-gateway", true}, // public traffic carries this certificate
			{"/auth/internal/overview-stats", "user-service", false},
			{"/auth/internal/overview-stats", "reviewer-console", false},
			{"/internal/reviewer/verify", "chat-service", true},
			{"/internal/reviewer/verify", "stranger", true},
			{"/auth/reviewer/verify", "api-gateway", true},
			{"/auth/reviewer/verify", "stranger", true},
		}
		for _, m := range matrix {
			w := serve(s, "GET", m.path, m.peer)
			got := w.Code == http.StatusUnauthorized
			if got != m.refused {
				t.Errorf("GET %s as %q: %d %s (refused=%v, want %v)", m.path, m.peer, w.Code, strings.TrimSpace(w.Body.String()), got, m.refused)
			}
		}
	})

	t.Run("a spoofed gateway header is not an identity", func(t *testing.T) {
		for _, h := range []string{"X-Internal-Token: anything", "X-Gateway-Secret: anything", "X-Gateway-Identity: api-gateway"} {
			if w := serve(s, "GET", "/auth/internal/overview-stats", "", h); w.Code != http.StatusUnauthorized {
				t.Errorf("%s: %d, want 401", h, w.Code)
			}
		}
	})

	t.Run("the body limit follows the upload paths", func(t *testing.T) {
		small := httptest.NewRequest("POST", "/auth/login", io.NopCloser(strings.NewReader(`{"email":"`+strings.Repeat("a", 2<<20)+`"}`)))
		small.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, small)
		if w.Code != http.StatusRequestEntityTooLarge && w.Code != http.StatusBadRequest {
			t.Fatalf("2 MiB login body: %d, want it refused", w.Code)
		}
	})
}
