package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/ports/saas-user/internal/config"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/models"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/store"
)

// Cross-tenant financial disclosure: escrow-lock failures previously echoed
// the raw store error ("insufficient withdrawable balance: have %.2f, need
// %.2f") to the CLIENT via a "warning" field, exposing the tenant owner's
// exact wallet balance to customers/employees of unrelated tenants.

func TestTrackJob_EscrowFailureWarningDoesNotLeakOwnerBalance(t *testing.T) {
	u, s, _, cleanup := idemRaceSetup(t)
	defer cleanup()

	ctx := context.Background()
	ownerID := "leak-owner" // deliberately funded with ZERO balance
	svcID := "leak-svc"
	mustCreateService(t, s, ctx, &models.Service{ID: svcID, TenantID: ownerID, TenantBasePrice: 40.0, TenantPricePerKM: 1.0, Latitude: 30.0, Longitude: 30.0})
	if err := s.UpsertSubscription(ctx, &models.Subscription{
		TenantID:  ownerID,
		Tier:      models.PlanPaid,
		ExpiresAt: time.Now().Add(24 * time.Hour),
	}); err != nil {
		t.Fatalf("seed UpsertSubscription: %v", err)
	}

	tokenOwner, _ := testGenerateToken(ownerID, "owner", ownerID, "leak-owner@example.com")
	tokenUser, _ := testGenerateToken("leak-cust", "user", ownerID, "leak-cust@example.com")

	body, _ := json.Marshal(map[string]any{
		"owner_id":       tokenOwner,
		"service_id":     svcID,
		"user_id":        tokenUser,
		"payment_method": "wallet",
		"location":       models.Location{Latitude: 30.05, Longitude: 30.05},
		"destination":    models.Location{Latitude: 30.10, Longitude: 30.10},
	})
	req := httptest.NewRequest("POST", "/users/jobs/track", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	u.TrackJob(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 with escrow-lock-failure warning, got %d. Body: %s", rec.Code, rec.Body.String())
	}
	for _, secret := range []string{"withdrawable balance", "insufficient withdrawable"} {
		if bytes.Contains(rec.Body.Bytes(), []byte(secret)) {
			t.Errorf("response leaks owner balance detail %q in body: %s", secret, rec.Body.String())
		}
	}
}

func TestRespondPrice_EscrowFailureWarningDoesNotLeakOwnerBalance(t *testing.T) {
	os.Setenv("JWT_SECRET", "z8J/B2K7D3N5Q6S8V9X0A1C2E3F4G5H6J7K8M9N0P1Q2R3S4T5U6V7W8X9Y0Z1A2")
	// NewMongoDB gets the short connect budget; seed writes and the rest of
	// the test use ctx, which does not inherit what setup used up (TST-02).
	connectCtx, connectCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer connectCancel()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	mongoURI := os.Getenv("TEST_MONGO_URI")
	if mongoURI == "" {
		mongoURI = "mongodb://root:devpassword123@localhost:27017/saas_platform?authSource=admin"
	}
	s, err := store.Open(connectCtx, mongoURI,
		fmt.Sprintf("saas_platform_test_%d", time.Now().UnixNano()))
	if err != nil {
		t.Skipf("Skipping: MongoDB not available (%v)", err)
		return
	}
	defer func() {
		_ = s.DropDatabase(context.Background())
		s.Close(context.Background())
	}()

	ownerID := "leak-owner-2" // zero balance
	empID := "leak-emp"
	custID := "leak-cust-2"
	svcID := "leak-svc-2"

	mockAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		id := r.URL.Query().Get("id")
		role := "user"
		switch id {
		case ownerID:
			role = "owner"
		case empID:
			role = "employee"
		}
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]any{
			"id": id, "role": role, "kyc_status": "approved", "is_active": true, "tenant_id": ownerID,
		})
	}))
	defer mockAuth.Close()

	mr := newFakeRedis()
	rdb := mr
	defer rdb.Close()

	cfg := &config.Config{
		AuthServiceURL:         mockAuth.URL,
		AppEnv:                 "test",
		AllowTestPaymentBypass: true,
	}
	u := legacyNew(s, cfg, rdb)

	mustCreateService(t, s, ctx, &models.Service{ID: svcID, Category: "transport", TenantID: ownerID,
		TenantBasePrice: 50.0, TenantPricePerKM: 1.0, Latitude: 30.0, Longitude: 30.0})
	// ADR-0024: TrackJob rejects closed tenants, so the fixture tenant needs
	// an open subscription for the booking below to reach the escrow path.
	if err := s.UpsertSubscription(ctx, &models.Subscription{
		TenantID:  ownerID,
		Tier:      models.PlanPaid,
		ExpiresAt: time.Now().Add(24 * time.Hour),
	}); err != nil {
		t.Fatalf("seed UpsertSubscription: %v", err)
	}

	tokenEmp, _ := testGenerateToken(empID, "employee", ownerID, "leak-emp@example.com")
	tokenCust, _ := testGenerateToken(custID, "user", ownerID, "leak-cust2@example.com")
	if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID:   ownerID,
		EmployeeID: empID,
		Latitude:   30.0,
		Longitude:  30.0,
		UpdatedAt:  time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed UpsertEmployeeLocation: %v", err)
	}

	// Customer books transport job WITH pre-assigned employee -> awaiting_price_response.
	bookBody, _ := json.Marshal(map[string]any{
		"service_id":     svcID,
		"user_id":        tokenCust,
		"employee_id":    tokenEmp,
		"payment_method": "wallet",
		"location":       models.Location{Latitude: 30.01, Longitude: 30.01},
		"destination":    models.Location{Latitude: 30.10, Longitude: 30.10},
	})
	reqBook := httptest.NewRequest("POST", "/users/jobs/track", bytes.NewReader(bookBody))
	recBook := httptest.NewRecorder()
	u.TrackJob(recBook, reqBook)
	if recBook.Code != http.StatusCreated {
		t.Fatalf("booking failed: %d %s", recBook.Code, recBook.Body.String())
	}
	var booked map[string]any
	_ = json.Unmarshal(recBook.Body.Bytes(), &booked)
	jobObj, _ := booked["job"].(map[string]any)
	jobID, _ := jobObj["id"].(string)

	// Employee proposes a counter price.
	propBody, _ := json.Marshal(map[string]any{"job_id": jobID, "proposed_price": 45.0, "requester_token": tokenEmp})
	reqProp := httptest.NewRequest("POST", "/users/jobs/propose-price", bytes.NewReader(propBody))
	recProp := httptest.NewRecorder()
	u.ProposePrice(recProp, reqProp)
	if recProp.Code != http.StatusOK && recProp.Code != http.StatusCreated {
		t.Fatalf("propose failed: %d %s", recProp.Code, recProp.Body.String())
	}

	// Customer accepts; escrow lock must fail (owner has zero balance).
	accBody, _ := json.Marshal(map[string]any{"job_id": jobID, "decision": "accept", "requester_token": tokenCust})
	reqAcc := httptest.NewRequest("POST", "/users/jobs/respond-price", bytes.NewReader(accBody))
	recAcc := httptest.NewRecorder()
	u.RespondPrice(recAcc, reqAcc)

	if recAcc.Code == http.StatusOK {
		t.Fatalf("expected non-200 due to insufficient funds, got 200: %s", recAcc.Body.String())
	}
	for _, secret := range []string{"withdrawable balance", "insufficient withdrawable"} {
		if bytes.Contains(recAcc.Body.Bytes(), []byte(secret)) {
			t.Errorf("RespondPrice leaks owner balance detail %q in body: %s", secret, recAcc.Body.String())
		}
	}
}
