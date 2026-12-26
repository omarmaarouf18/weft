package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/ports/saas-user/internal/config"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/models"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Issue #10: error text of the store and of the token check is logged, and
// the client gets a fixed message with a stable code.

func TestClientErrors_RoleMismatchHidesTheRoles(t *testing.T) {
	jwtInit("z8J/B2K7D3N5Q6S8V9X0A1C2E3F4G5H6J7K8M9N0P1Q2R3S4T5U6V7W8X9Y0Z1A2")
	u := legacyNew(nil, &config.Config{AppEnv: "test"}, nil)
	employee, err := testGenerateToken("emp-1", "employee", "owner-1", "emp@example.com")
	if err != nil {
		t.Fatal(err)
	}
	unknown, err := testGenerateToken("x-1", "auditor", "owner-1", "x@example.com")
	if err != nil {
		t.Fatal(err)
	}
	customer, err := testGenerateToken("usr-1", "user", "owner-1", "usr@example.com")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		call http.HandlerFunc
		req  *http.Request
	}{
		{"wallet", u.GetWallet, httptest.NewRequest(http.MethodGet, "/users/wallet?tenant_token="+employee, nil)},
		{"get job", u.GetJob, httptest.NewRequest(http.MethodGet, "/users/jobs?id=job-1&requester_id="+unknown, nil)},
		{"pickup", u.PickupJob, httptest.NewRequest(http.MethodPost, "/users/jobs/pickup",
			strings.NewReader(fmt.Sprintf(`{"job_id":"job-1","requester_token":%q}`, customer)))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			tc.call(rec, tc.req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("expected 401, got %d (%s)", rec.Code, rec.Body.String())
			}
			assertSanitized(t, rec.Body.String(), []string{"claim role", "allowed roles", "auditor", "employee"}, "role_mismatch")
		})
	}
}

func TestClientErrors_PayoutRefusalHidesTheAmounts(t *testing.T) {
	h, s, ctx := setupCODFeeHarness(t)
	if h == nil {
		return
	}
	const ownerID = "errleak-payout-owner"
	if err := s.Deposit(ctx, ownerID, 123); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	if err := s.UpsertSubscription(ctx, &models.Subscription{
		TenantID: ownerID, Tier: models.PlanPaid, ExpiresAt: time.Now().Add(24 * time.Hour),
	}); err != nil {
		t.Fatalf("subscription: %v", err)
	}
	ownerToken, err := testGenerateToken(ownerID, "owner", ownerID, "o@errleak.test")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/users/wallet/payout/request",
		strings.NewReader(`{"amount":456,"payout_method":"instapay"}`))
	req.Header.Set("Authorization", "Bearer "+ownerToken)
	rec := httptest.NewRecorder()
	h.RequestPayout(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d (%s)", rec.Code, rec.Body.String())
	}
	assertSanitized(t, rec.Body.String(), []string{"have", "need", "123.00", "456.00"}, "insufficient_balance")
}

// A payout whose wallet is missing is a server-side failure. It was answered
// as a 409 carrying the tenant id, because the store text says "not found".
func TestClientErrors_RejectPayoutWithoutWalletIsInternal(t *testing.T) {
	_, _, reviewerToken, authServer := setupAdminPayoutTestEnvironment(t)
	if authServer == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	uri := os.Getenv("TEST_MONGO_URI")
	if uri == "" {
		uri = "mongodb://localhost:27017"
	}
	dbName := fmt.Sprintf("test_errleak_payout_%d", time.Now().UnixNano())
	s, err := store.Open(ctx, uri, dbName)
	if err != nil {
		t.Skipf("MongoDB not available: %v", err)
	}
	t.Cleanup(func() {
		_ = s.DropDatabase(context.Background())
		_ = s.Close(context.Background())
	})
	const tenantID = "errleak-tenant"
	if err := s.Deposit(ctx, tenantID, 100); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	pr, err := s.CreatePayoutRequest(ctx, tenantID, models.CreatePayoutRequestInput{Amount: 50, PayoutMethod: "instapay"})
	if err != nil {
		t.Fatalf("payout: %v", err)
	}
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = client.Disconnect(context.Background()) }()
	res, err := client.Database(dbName).Collection("wallets").DeleteOne(ctx, bson.M{"tenant_id": tenantID})
	if err != nil || res.DeletedCount != 1 {
		t.Fatalf("delete wallet: %v (%+v)", err, res)
	}

	svc := legacyNew(s, &config.Config{AuthServiceURL: authServer.URL}, nil)
	reject := func(payoutID string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(models.AdminRejectPayoutRequest{PayoutID: payoutID, Reason: "bad account"})
		req := httptest.NewRequest(http.MethodPost, "/admin/payouts/reject", bytes.NewReader(body))
		setPeer(req)
		req.Header.Set("X-Reviewer-Token", reviewerToken)
		rec := httptest.NewRecorder()
		svc.AdminRejectPayoutRequest(rec, req)
		return rec
	}

	rec := reject(pr.ID)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d (%s)", rec.Code, rec.Body.String())
	}
	assertSanitized(t, rec.Body.String(), []string{tenantID, "wallet"}, "internal_error")

	rec = reject("no-such-payout")
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d (%s)", rec.Code, rec.Body.String())
	}
	assertSanitized(t, rec.Body.String(), []string{"no-such-payout"}, "conflict")
}

func TestClientErrors_CancellationHidesTheCause(t *testing.T) {
	cause := errors.New(`store: cancel job: job "job-1" is not in a cancellable state (currently completed)`)
	for _, tc := range []struct {
		status int
		code   string
	}{
		{http.StatusConflict, "conflict"},
		{http.StatusInternalServerError, "internal_error"},
	} {
		rec := httptest.NewRecorder()
		writeCancellationError(rec, httptest.NewRequest(http.MethodPost, "/users/jobs/cancel", nil),
			&cancelExecError{status: tc.status, body: map[string]string{"error": "job cannot be cancelled"}, cause: cause})
		if rec.Code != tc.status {
			t.Errorf("expected %d, got %d", tc.status, rec.Code)
		}
		assertSanitized(t, rec.Body.String(), []string{"store: ", "job-1", "currently"}, tc.code)
	}
}

// TestClientErrors_NoBodyCarriesErrorText scans every handler: no response
// body may be built out of err.Error(). The one exception is the schedule
// validator, whose messages are written for the client.
func TestClientErrors_NoBodyCarriesErrorText(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			var body ast.Expr
			switch x := n.(type) {
			case *ast.CallExpr:
				if fun, ok := x.Fun.(*ast.Ident); ok && fun.Name == "writeJSON" && len(x.Args) == 3 {
					body = x.Args[2]
				}
			case *ast.KeyValueExpr:
				if key, ok := x.Key.(*ast.Ident); ok && key.Name == "body" {
					body = x.Value
				}
			}
			if body != nil && containsErrorTextCall(body) && !hasErrorCode(body, "invalid_schedule") {
				t.Errorf("%s: a response body is built from err.Error(); use httpx.WriteSafeError", fset.Position(body.Pos()))
			}
			return true
		})
	}
}

// hasErrorCode reports whether the map literal has "error": "<code>".
func hasErrorCode(expr ast.Expr, code string) bool {
	lit, ok := expr.(*ast.CompositeLit)
	if !ok {
		return false
	}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, okKey := kv.Key.(*ast.BasicLit)
		value, okValue := kv.Value.(*ast.BasicLit)
		if okKey && okValue && key.Value == `"error"` && value.Value == fmt.Sprintf("%q", code) {
			return true
		}
	}
	return false
}
