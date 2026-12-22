package handlers

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/models"
)

// peerTLS is the connection state of a caller whose client certificate the
// server verified, named by its first DNS SAN like infrastructure/certs.
func peerTLS(name string) *tls.ConnectionState {
	cert := &x509.Certificate{DNSNames: []string{name}}
	return &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}, VerifiedChains: [][]*x509.Certificate{{cert}}}
}

// Services are identified by their verified mTLS certificate, never by a
// shared token. The chat service reads GET /auth/user with its internal view
// and calls GET /auth/reviewer/verify; the gateway's certificate does neither
// (it also carries every public request) but may use its own verify path; a
// service that is not named gets nothing.
func TestServiceCertificatesIdentifyInternalCallers(t *testing.T) {
	ev := newEnv(t, func(c *Config) {
		c.InternalCallers = []string{CallerChat, CallerNotification, CallerUser}
		c.ReviewerCallers = []string{CallerConsole}
	})
	a, mongoStore := ev.A, ev.Store
	ctx := context.Background()

	user := &models.User{
		ID: "user-chat-cert-1", Email: "chatcert@example.com", Username: "chatcert",
		Password: "Password123!", Role: models.RoleUser, IsActive: true, TenantID: "tenant-chat-cert",
		CreatedAt: time.Now().UTC(),
	}
	if err := mongoStore.CreateUser(ctx, user); err != nil {
		t.Fatalf("create user: %v", err)
	}
	const reviewerToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := mongoStore.AddReviewer(ctx, &models.Reviewer{ID: "rev-chat-cert", Name: "Chat Cert Reviewer", Token: reviewerToken}); err != nil {
		t.Fatalf("add reviewer: %v", err)
	}

	getUser := func(state *tls.ConnectionState) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/auth/user?id="+user.ID, nil)
		req.TLS = state
		rec := httptest.NewRecorder()
		a.GetUser(rec, req)
		return rec
	}
	for _, name := range []string{CallerChat, CallerNotification, CallerUser} {
		rec := getUser(peerTLS(name))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s certificate: GET /auth/user = %d %s", name, rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["tenant_id"] != "tenant-chat-cert" {
			t.Fatalf("%s certificate did not get the internal view: %v", name, body)
		}
	}
	unverified := peerTLS(CallerChat)
	unverified.VerifiedChains = nil
	for name, state := range map[string]*tls.ConnectionState{
		"api-gateway certificate":     peerTLS("api-gateway"),
		"console certificate":         peerTLS(CallerConsole),
		"unknown service certificate": peerTLS("stranger"),
		"unverified certificate":      unverified,
		"no TLS":                      nil,
	} {
		// Without the internal view, id is read as a user JWT and refused.
		if rec := getUser(state); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: GET /auth/user = %d, want 401", name, rec.Code)
		}
	}

	verify := func(h http.HandlerFunc, state *tls.ConnectionState) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/auth/reviewer/verify", nil)
		req.RemoteAddr = "172.20.0.9:50000"
		req.TLS = state
		req.Header.Set("X-Reviewer-Token", reviewerToken)
		rec := httptest.NewRecorder()
		h(rec, req)
		return rec
	}
	for _, name := range []string{CallerChat, CallerUser, CallerNotification, CallerConsole} {
		if rec := verify(a.VerifyReviewer, peerTLS(name)); rec.Code != http.StatusOK {
			t.Fatalf("%s certificate: GET /auth/reviewer/verify = %d %s", name, rec.Code, rec.Body.String())
		}
	}
	for name, state := range map[string]*tls.ConnectionState{
		"api-gateway": peerTLS("api-gateway"), "stranger": peerTLS("stranger"), "no TLS": nil,
	} {
		if rec := verify(a.VerifyReviewer, state); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: GET /auth/reviewer/verify = %d, want 401", name, rec.Code)
		}
	}

	// A gateway that still speaks the original protocol: its certificate and
	// the shared token together, and only while the token is configured.
	viaGateway := func(cert, token string) int {
		req := httptest.NewRequest(http.MethodGet, "/auth/reviewer/verify", nil)
		req.RemoteAddr = "172.20.0.9:50000"
		req.TLS = peerTLS(cert)
		req.Header.Set("X-Reviewer-Token", reviewerToken)
		req.Header.Set("X-Internal-Token", token)
		rec := httptest.NewRecorder()
		a.VerifyReviewer(rec, req)
		return rec.Code
	}
	if got := viaGateway("api-gateway", ""); got != http.StatusUnauthorized {
		t.Errorf("shim off, empty token: %d, want 401", got)
	}
	a.legacyToken = "legacy-internal-token"
	for _, c := range []struct {
		cert, token string
		want        int
	}{
		{"api-gateway", "legacy-internal-token", http.StatusOK},
		{"api-gateway", "wrong", http.StatusUnauthorized},
		{"api-gateway", "", http.StatusUnauthorized},
		{"stranger", "legacy-internal-token", http.StatusUnauthorized},
	} {
		if got := viaGateway(c.cert, c.token); got != c.want {
			t.Errorf("%s certificate, token %q: %d, want %d", c.cert, c.token, got, c.want)
		}
	}
	a.legacyToken = ""

	// The gateway's own verify path takes the gateway certificate and nobody else's.
	if rec := verify(a.VerifyReviewerFromGateway, peerTLS("api-gateway")); rec.Code != http.StatusOK {
		t.Fatalf("api-gateway certificate: GET /internal/reviewer/verify = %d %s", rec.Code, rec.Body.String())
	}
	for _, name := range []string{CallerChat, CallerConsole, "stranger"} {
		if rec := verify(a.VerifyReviewerFromGateway, peerTLS(name)); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s certificate: GET /internal/reviewer/verify = %d, want 401", name, rec.Code)
		}
	}

	// The reviewer endpoints beyond verify take the console only.
	for name, want := range map[string]bool{CallerChat: false, "api-gateway": false, CallerConsole: true} {
		req := httptest.NewRequest(http.MethodGet, "/auth/kyb-kye/pending", nil)
		req.RemoteAddr = "172.20.0.9:50001"
		req.TLS = peerTLS(name)
		req.Header.Set("X-Reviewer-Token", reviewerToken)
		if _, err := a.authenticateReviewer(req); (err == nil) != want {
			t.Errorf("%s certificate: authenticateReviewer error = %v, want success %v", name, err, want)
		}
	}
}
