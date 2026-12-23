package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/config"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/geo"
)

// outageLimits is a limiter store whose Allow fails for keys that contain
// match and works for the others.
type outageLimits struct {
	ratelimit.Store
	match string
}

var errLimiterStore = errors.New("dial tcp 10.0.0.7:6379: connection refused")

func (s *outageLimits) Allow(ctx context.Context, key string, p ratelimit.Policy) (ratelimit.Result, error) {
	if strings.Contains(key, s.match) {
		return ratelimit.Result{}, errLimiterStore
	}
	return s.Store.Allow(ctx, key, p)
}

// TestLimiterOutageAnswers503 breaks the limiter store under every endpoint
// that asks a limiter: each must deny with 503 and Retry-After, not with the
// 429 that tells the client it sent too much, and must not leak the cause.
func TestLimiterOutageAnswers503(t *testing.T) {
	limits := &outageLimits{Store: ratelimit.NewMemoryStore(ratelimit.MemoryStoreOptions{})}
	u := legacyNew(nil, &config.Config{AppEnv: "test", AllowTestPaymentBypass: true, GoogleMapsServerKey: "k"}, &fakeRedis{KV: newFaultKV(nil), Limits: &flushLimits{Store: limits}})
	defer u.Close()
	u.SetGeoClient(geo.NewClient(geo.Config{APIKey: "k"}))

	owner, _ := testGenerateToken("owner-1", "owner", "owner-1", "o@example.com")
	cust, _ := testGenerateToken("cust-1", "user", "cust-1", "c@example.com")
	for _, tt := range []struct {
		match, method, body, token string
		h                          http.HandlerFunc
	}{
		{"user:track:", "POST", `{}`, "", u.TrackJob},
		{"user:complete_job:", "POST", `{"job_id":"j"}`, owner, u.CompleteJob},
		{"user:owner_jobs:", "GET", "", owner, u.GetOwnerJobs},
		{"user:customer_jobs:", "GET", "", cust, u.GetCustomerJobs},
		{"user:available_employees:", "GET", "", "", u.GetAvailableEmployees},
		{"user:cancel_job:", "POST", `{}`, "", u.CancelJob},
		{"user:request_cancellation:", "POST", `{}`, "", u.RequestCancellation},
		{"user:respond_cancellation:", "POST", `{}`, "", u.RespondCancellation},
		{"user:propose_price:", "POST", `{}`, "", u.ProposePrice},
		{"user:respond_price:", "POST", `{}`, "", u.RespondPrice},
		{"user:rate_job:", "POST", `{}`, "", u.RateJob},
		{"user:ratings:", "GET", "", "", u.GetRatings},
		{"user:deposit:203", "POST", `{}`, "", u.WalletDeposit},
		{"user:deposit:tenant:", "POST", `{"tenant_id":"` + owner + `","amount":5}`, "", u.WalletDeposit},
		{"user:ledger_ip:", "GET", "", "", u.GetLedger},
		{"user:ledger:", "GET", "", owner, u.GetLedger},
		{"user:payout:", "POST", `{"amount":5}`, owner, u.RequestPayout},
		{"user:payout:", "GET", "", owner, u.GetPayoutRequests},
		{"user:subscription:", "POST", `{"tenant_id":"` + owner + `","requester_id":"` + owner + `","tier":"pro"}`, "", u.Subscription},
		{"user:reconciliation:", "GET", "", owner, u.GetReconciliationQueue},
		{"user:reconciliation_resolve:", "POST", `{"job_id":"j","decision":"refund_to_customer"}`, owner, u.ResolveReconciliation},
		{"user:quote", "POST", `{}`, cust, u.QuoteJob},
		{"user:geo_autocomplete:", "GET", "", cust, u.GeoAutocomplete},
		{"user:geo_place:", "GET", "", cust, u.GeoPlace},
		{"user:geo_reverse:", "GET", "", cust, u.GeoReverse},
	} {
		t.Run(tt.method+" "+tt.match, func(t *testing.T) {
			limits.match = tt.match
			r := httptest.NewRequest(tt.method, "/", strings.NewReader(tt.body))
			r.RemoteAddr = "203.0.113.9:4444"
			if tt.token != "" {
				r.Header.Set("Authorization", "Bearer "+tt.token)
			}
			w := httptest.NewRecorder()
			tt.h(w, r)
			var body struct{ Error, Code string }
			_ = json.Unmarshal(w.Body.Bytes(), &body)
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "30" ||
				!strings.HasPrefix(body.Error, "rate limiter unavailable") || strings.Contains(w.Body.String(), "10.0.0.7") {
				t.Fatalf("%d, Retry-After %q, %s; want 503 from the limiter", w.Code, w.Header().Get("Retry-After"), w.Body)
			}
		})
	}
}
