package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	storage "github.com/omarmaarouf18/weft/ports/saas-auth/internal/docstorage"
)

func newBareAuthForSafeErrorTest(t *testing.T) *Auth {
	t.Helper()
	tempDir := t.TempDir()
	storeLoc, _ := storage.NewLocalStorage(tempDir, "/api/v1", testDocSecret, "", "test")
	return legacyNewAuth(t, nil, nil, storeLoc)
}

// A3: forced-failure cases must return the stable sanitized body — no
// JWT/DB/library internals may reach the client.
func TestSafeError_NoInternalsLeak_Auth(t *testing.T) {
	if testing.Short() {
		t.Skip("needs handler harness only")
	}
	a := newBareAuthForSafeErrorTest(t)

	internals := []string{
		"token has invalid", "invalid claims", "token is malformed",
		"invalid number of segments", "signature", "jwtutil: ",
		"unexpected end of JSON", "cannot unmarshal", "invalid character",
		"mongo", "Mongo", "BSON", "duplicate key", "connection refused",
		"store: ", "bcrypt",
	}

	t.Run("malformed JWT sanitized", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/auth/employees?owner_token=not-a-jwt", nil)
		rec := httptest.NewRecorder()
		a.GetEmployees(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401, got %d (%s)", rec.Code, rec.Body.String())
		}
		assertAuthSanitized(t, rec.Body.String(), internals, "unauthorized")
	})

	t.Run("malformed JSON sanitized", func(t *testing.T) {
		req := httptest.NewRequest("POST", "/auth/login", strings.NewReader("{bad json"))
		rec := httptest.NewRecorder()
		a.Login(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d (%s)", rec.Code, rec.Body.String())
		}
		assertAuthSanitized(t, rec.Body.String(), internals, "invalid_json")
	})
}

func assertAuthSanitized(t *testing.T, body string, internals []string, wantCode string) {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal([]byte(body), &decoded); err != nil {
		t.Fatalf("body not JSON: %s", body)
	}
	if decoded["code"] != wantCode {
		t.Errorf("expected code %q, got body %s", wantCode, body)
	}
	rid, ok := decoded["request_id"].(string)
	if !ok || len(rid) != 16 {
		t.Errorf("request_id missing/malformed in %s", body)
	}
	for _, leak := range internals {
		if strings.Contains(body, leak) {
			t.Errorf("internal detail %q leaked in body %s", leak, body)
		}
	}
}
