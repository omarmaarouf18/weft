package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	weftmongo "github.com/omarmaarouf18/weft/drivers/mongo"
	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/config"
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

// TestCheckEnv: -check-env (service.New up to the first connection) refuses
// what setup refuses.
func TestCheckEnv(t *testing.T) {
	for _, tt := range []struct {
		name, unset string
		set         map[string]string
		want        string // "" accepts
	}{
		{name: "complete"},
		{name: "no resend key", unset: "RESEND_API_KEY", want: "RESEND_API_KEY"},
		{name: "no sender", unset: "RESEND_FROM_EMAIL", want: "RESEND_FROM_EMAIL"},
		{name: "no document signing secret", unset: "DOCUMENT_SIGNING_SECRET", want: "DOCUMENT_SIGNING_SECRET"},
		{name: "bad signing keys", set: map[string]string{"JWT_SIGNING_KEYS": "nope"}, want: "JWT_SIGNING_KEYS"},
		{name: "bad access ttl", set: map[string]string{"ACCESS_TTL": "soon"}, want: "ACCESS_TTL"},
		{name: "relative user-service URL", set: map[string]string{"USER_SERVICE_URL": "users:3003"}, want: "user-service"},
		{name: "local with a cloudwatch group", set: map[string]string{"APP_ENV": "local", "CLOUDWATCH_LOG_GROUP": "/prod/auth"}, want: "CLOUDWATCH_LOG_GROUP"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vars := baseEnv()
			for k, v := range tt.set {
				vars[k] = v
			}
			delete(vars, tt.unset)
			s, err := service.New("auth-service", append(serviceOptions(),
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

// TestProductionKeyRules: what loadSettings refuses outside dev about the two
// encryption keys. The keys never reach the error.
func TestProductionKeyRules(t *testing.T) {
	good := strings.Repeat("0123456789abcdef", 4)
	signing, err := jwt.GenerateSigningKey("main-test")
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ name, doc, otp, want string }{
		{"both set", good, good, ""},
		{"no document key", "", good, "DOCUMENT_ENCRYPTION_KEY"},
		{"published document key", devDocumentEncryptionKey, good, "DOCUMENT_ENCRYPTION_KEY"},
		{"document key not hex", strings.Repeat("z", 64), good, "DOCUMENT_ENCRYPTION_KEY"},
		{"no otp key", good, "", "OTP_AES_KEY"},
		{"otp key not hex", good, strings.Repeat("z", 64), "OTP_AES_KEY"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vars := baseEnv()
			vars["APP_ENV"], vars["RESEND_API_KEY"] = "production", "re_0123456789abcdef0123456789abcdef"
			vars["JWT_SIGNING_KEYS"] = signing.String()
			vars["DOCUMENT_ENCRYPTION_KEY"], vars["OTP_AES_KEY"] = tt.doc, tt.otp
			env := config.New(func(k string) string { return vars[k] })
			loadSettings(env, service.Config{AppEnv: "production"}, slog.New(slog.DiscardHandler))
			err := env.Err()
			if (err == nil) != (tt.want == "") || err != nil && !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("loadSettings = %v, want an error naming %q", err, tt.want)
			}
			if err != nil && (tt.doc != "" && strings.Contains(err.Error(), tt.doc) || tt.otp != "" && strings.Contains(err.Error(), tt.otp)) {
				t.Fatal("the error prints a key")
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

func TestRestoreKeySettings(t *testing.T) {
	const origin = "android:apk-key-hash:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	for name, tc := range map[string]struct {
		rpID    string
		origins []string
		ok      bool
	}{
		"off":              {"", nil, true},
		"one app":          {"app.example", []string{origin}, true},
		"no origins":       {"app.example", nil, false},
		"no domain":        {"", []string{origin}, false},
		"malformed origin": {"app.example", []string{"AA:BB:CC"}, false},
		"a URL":            {"https://app.example", []string{origin}, false},
	} {
		v, err := restoreKeySettings(tc.rpID, tc.origins)
		if (err == nil) != tc.ok || (err != nil && !strings.Contains(err.Error(), "RESTORE_KEY_")) {
			t.Errorf("%s: %+v, %v", name, v, err)
		}
		if tc.ok && (v.RPID != tc.rpID || len(v.Origins) != len(tc.origins)) {
			t.Errorf("%s: %+v", name, v)
		}
	}
}
