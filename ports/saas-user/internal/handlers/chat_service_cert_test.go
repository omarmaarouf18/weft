package handlers

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/omarmaarouf18/weft/ports/saas-user/internal/models"
)

// peerTLS is the connection state of a caller whose client certificate the
// server verified, named by its first DNS SAN like infrastructure/certs.
func peerTLS(name string) *tls.ConnectionState {
	cert := &x509.Certificate{DNSNames: []string{name}}
	return &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}, VerifiedChains: [][]*x509.Certificate{{cert}}}
}

// CHAT-WEFT: the weft chat service reads GET /users/jobs/get?id= with its
// mTLS certificate and no X-Internal-Token. A verified chat-service
// certificate gets the internal view; any other caller without a token or a
// user JWT is refused before the job is read.
func TestGetJob_ChatServiceCertificateIsInternal(t *testing.T) {
	h, s, ctx := setupCODFeeHarness(t)
	if h == nil {
		return
	}
	job := &models.Job{ID: "job-chat-cert", OwnerID: "owner-chat-cert", UserID: "user-chat-cert", Status: models.JobStatusActive}
	if err := s.CreateJob(ctx, job); err != nil {
		t.Fatalf("create job: %v", err)
	}
	get := func(id string, state *tls.ConnectionState) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/users/jobs/get?id="+id, nil)
		req.TLS = state
		rec := httptest.NewRecorder()
		h.GetJob(rec, req)
		return rec
	}

	rec := get(job.ID, peerTLS("chat-service"))
	if rec.Code != http.StatusOK {
		t.Fatalf("chat-service certificate: %d %s", rec.Code, rec.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["owner_id"] != "owner-chat-cert" || got["user_id"] != "user-chat-cert" {
		t.Fatalf("internal view lacks the participants the chat access check reads: %v", got)
	}
	if rec := get("job-missing", peerTLS("chat-service")); rec.Code != http.StatusNotFound {
		t.Fatalf("chat-service certificate, missing job: %d, want 404", rec.Code)
	}

	unverified := peerTLS("chat-service")
	unverified.VerifiedChains = nil
	for name, state := range map[string]*tls.ConnectionState{
		"api-gateway certificate": peerTLS("api-gateway"),
		"unverified certificate":  unverified,
		"no TLS":                  nil,
	} {
		if rec := get(job.ID, state); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d, want 401", name, rec.Code)
		}
	}
}
