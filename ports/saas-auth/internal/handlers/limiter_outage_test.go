package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/models"
)

// outageStore is a working limiter store until down is set; then every call
// for a key that contains match fails.
type outageStore struct {
	ratelimit.Store
	match string
	ops   string // operations that fail; "" for all
	down  atomic.Bool
}

func (s *outageStore) fails(op, key string) bool {
	return s.down.Load() && strings.Contains(key, s.match) && (s.ops == "" || s.ops == op)
}

func (s *outageStore) Allow(ctx context.Context, key string, p ratelimit.Policy) (ratelimit.Result, error) {
	if s.fails("allow", key) {
		return ratelimit.Result{}, errStore
	}
	return s.Store.Allow(ctx, key, p)
}

func (s *outageStore) Record(ctx context.Context, key string, p ratelimit.Policy) (ratelimit.Result, error) {
	if s.fails("record", key) {
		return ratelimit.Result{}, errStore
	}
	return s.Store.Record(ctx, key, p)
}

func (s *outageStore) Locked(ctx context.Context, key string) (time.Duration, error) {
	if s.fails("locked", key) {
		return 0, errStore
	}
	return s.Store.Locked(ctx, key)
}

// TestLimiterOutageAnswers503 breaks the limiter store under every endpoint
// that asks a limiter: each must deny with 503 and Retry-After, not with the
// 429 that tells the client it tried too often, and must not leak the cause.
func TestLimiterOutageAnswers503(t *testing.T) {
	limits := &outageStore{Store: ratelimit.NewMemoryStore(ratelimit.MemoryStoreOptions{})}
	ev := newEnv(t, func(c *Config) { c.Limits = limits })
	a, ctx := ev.A, context.Background()
	for _, u := range []*models.User{
		{ID: "cust-1", Email: "cust@example.com", Username: "cust", Role: models.RoleUser, TenantID: "t1", IsActive: true, CreatedAt: time.Now().UTC()},
		{ID: "owner-1", Email: "owner@example.com", Username: "owner", Role: models.RoleOwner, TenantID: "t2", IsActive: true, CreatedAt: time.Now().UTC()},
	} {
		if err := ev.Store.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	if err := ev.Store.AddReviewer(ctx, &models.Reviewer{ID: "rev-1", Name: "R", Token: "reviewer-token-for-the-outage-test"}); err != nil {
		t.Fatal(err)
	}
	cust, _ := testToken("cust-1", "user", "t1", "cust@example.com")
	owner, _ := testToken("owner-1", "owner", "t2", "owner@example.com")

	const (
		ip, email = "auth:ip:203.0.113.9", "auth:email:"
		otp       = `{"email":"cust@example.com","otp":"123456"}`
		mail      = `{"email":"cust@example.com"}`
	)
	reviewer := func(token string) http.Header { return http.Header{"X-Reviewer-Token": {token}} }
	bearer := func(token string) http.Header { return http.Header{"Authorization": {"Bearer " + token}} }
	good := reviewer("reviewer-token-for-the-outage-test")
	for _, tt := range []struct {
		name, match, ops string
		h                http.HandlerFunc
		method, body     string
		hdr              http.Header
	}{
		{"signup of an employee", ip, "", a.Signup, "POST", `{"email":"e@example.com","password":"Passw0rd!Passw0rd","username":"emp","role":"employee","owner_id":"owner-1"}`, nil},
		{"login by address", ip, "", a.Login, "POST", mail, nil},
		{"login by e-mail", email, "", a.Login, "POST", mail, nil},
		{"verify OTP by address", ip, "", a.VerifyOTP, "POST", otp, nil},
		{"verify OTP by e-mail", email, "", a.VerifyOTP, "POST", otp, nil},
		{"toggle employee by address", ip, "", a.ToggleEmployee, "POST", `{"employee_email":"e@example.com","owner_email":"owner@example.com","owner_password":"x"}`, nil},
		{"toggle employee by e-mail", email, "", a.ToggleEmployee, "POST", `{"employee_email":"e@example.com","owner_email":"owner@example.com","owner_password":"x"}`, nil},
		{"two-factor off by address", ip, "", a.UpdateProfile, "PATCH", `{"two_factor_enabled":false}`, bearer(cust)},
		{"two-factor off by e-mail", email, "", a.UpdateProfile, "PATCH", `{"two_factor_enabled":false}`, bearer(cust)},
		{"resend OTP by address", ip, "", a.ResendOTP, "POST", mail, nil},
		{"resend OTP by e-mail", email, "", a.ResendOTP, "POST", mail, nil},
		{"forgot password by address", ip, "", a.ForgotPassword, "POST", mail, nil},
		{"forgot password by e-mail", email, "", a.ForgotPassword, "POST", mail, nil},
		{"verify reset code by address", ip, "", a.VerifyResetCode, "POST", otp, nil},
		{"verify reset code by e-mail", email, "", a.VerifyResetCode, "POST", otp, nil},
		{"reset password by address", ip, "", a.ResetPassword, "POST", `{"email":"cust@example.com","new_password":"Passw0rd!Passw0rd"}`, nil},
		{"reset password by e-mail", email, "", a.ResetPassword, "POST", `{"email":"cust@example.com","new_password":"Passw0rd!Passw0rd"}`, nil},
		{"employees", "auth:employees", "", a.GetEmployees, "GET", "", bearer(owner)},
		{"email change by address", ip, "", a.RequestEmailChange, "POST", `{"new_email":"new@example.com"}`, bearer(cust)},
		{"email change by user", "auth:ip:cust-1", "", a.RequestEmailChange, "POST", `{"new_email":"new@example.com"}`, bearer(cust)},
		{"email change confirm by address", ip, "", a.ConfirmEmailChange, "POST", `{"otp":"123456"}`, bearer(cust)},
		{"email change confirm by user", "auth:ip:cust-1", "", a.ConfirmEmailChange, "POST", `{"otp":"123456"}`, bearer(cust)},
		{"reviewer, global ceiling", "auth:reviewer:global", "", a.VerifyReviewer, "GET", "", good},
		{"reviewer by address", "auth:reviewer:203.0.113.9", "", a.VerifyReviewer, "GET", "", good},
		{"reviewer by token", "auth:reviewer:tok_prefix", "", a.VerifyReviewer, "GET", "", good},
		{"reviewer without a token, recording", "auth:reviewer", "record", a.VerifyReviewer, "GET", "", nil},
		{"reviewer with a wrong token, recording", "auth:reviewer", "record", a.VerifyReviewer, "GET", "", reviewer("wrong")},
		{"admin audit", "auth:reviewer", "", a.AdminGetAuditLogs, "GET", "", good},
	} {
		t.Run(tt.name, func(t *testing.T) {
			limits.match, limits.ops = tt.match, tt.ops
			limits.down.Store(true)
			defer limits.down.Store(false)
			r := httptest.NewRequest(tt.method, "/", strings.NewReader(tt.body))
			r.RemoteAddr = "203.0.113.9:4444"
			setPeer(r, testPeer)
			for k, v := range tt.hdr {
				r.Header[k] = v
			}
			w := httptest.NewRecorder()
			tt.h(w, r)
			var body struct{ Error, Code string }
			_ = json.Unmarshal(w.Body.Bytes(), &body)
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "30" ||
				!strings.HasPrefix(body.Error, "rate limiter unavailable") || strings.Contains(w.Body.String(), errStore.Error()) {
				t.Fatalf("%d, Retry-After %q, %s; want 503 from the limiter", w.Code, w.Header().Get("Retry-After"), w.Body)
			}
		})
	}
}
