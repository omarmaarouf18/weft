package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/testutil"

	"github.com/omarmaarouf18/weft/ports/saas-user/internal/config"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/models"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/store"
)

func TestADR0007_E2E_DeliveryGPSReconciliation(t *testing.T) {
	jwtSecret := "NrrYbDqT4bRD/ADvJ5U2VKmLqXr8nk21IRVAbrzVI1mqEhuMhII3IO26PPa4qJtR"
	os.Setenv("JWT_SECRET", jwtSecret)

	mongoURI := os.Getenv("TEST_MONGO_URI")
	if mongoURI == "" {
		mongoURI = "mongodb://localhost:27017"
	}

	// NewMongoDB gets the short connect budget; seed writes and the rest of
	// the test use ctx, which does not inherit what setup used up (TST-02).
	connectCtx, connectCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer connectCancel()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	dbName := fmt.Sprintf("saas_platform_e2e_adr0007_%d", time.Now().UnixNano())
	s, err := store.Open(connectCtx, mongoURI, dbName)
	if err != nil {
		t.Skipf("Skipping E2E test: MongoDB not available at %s (%v)", mongoURI, err)
		return
	}
	defer func() {
		_ = s.DropDatabase(context.Background())
		s.Close(context.Background())
	}()

	ownerID := testutil.ID("owner-e2e-adr0007")
	empID := testutil.ID("emp-e2e-adr0007")
	custID := testutil.ID("cust-e2e-adr0007")

	mockAuthServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		id := r.URL.Query().Get("id")

		if id == ownerID {
			json.NewEncoder(w).Encode(map[string]any{
				"id":         id,
				"role":       "owner",
				"kyc_status": "approved",
				"is_active":  true,
				"tenant_id":  id,
			})
			return
		}
		if id == empID {
			json.NewEncoder(w).Encode(map[string]any{
				"id":        id,
				"role":      "employee",
				"is_active": true,
				"tenant_id": ownerID,
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"id":        id,
			"role":      "customer",
			"is_active": true,
			"tenant_id": id,
		})
	}))
	defer mockAuthServer.Close()

	rdb := newFakeRedis()

	cfg := &config.Config{
		AuthServiceURL:         mockAuthServer.URL,
		AppEnv:                 "test",
		AllowTestPaymentBypass: true,
	}
	u := legacyNew(s, cfg, rdb)

	tokenOwner, _ := testGenerateToken(ownerID, "owner", ownerID, "owner@example.com")
	tokenEmp, _ := testGenerateToken(empID, "employee", ownerID, "emp@example.com")
	tokenCust, _ := testGenerateToken(custID, "customer", ownerID, "cust@example.com")

	// Seed active subscription for owner
	if err := s.UpsertSubscription(ctx, &models.Subscription{
		ID:        "sub-e2e-adr0007",
		TenantID:  ownerID,
		Tier:      models.PlanPaid,
		StartedAt: time.Now().UTC(),
		ExpiresAt: time.Now().UTC().Add(30 * 24 * time.Hour),
	}); err != nil {
		t.Fatalf("seed UpsertSubscription: %v", err)
	}

	// Long Delivery Service: Base=$10, Rate=$2/km, Pickup at (30.9, 30.0) -> Booked distance ~100 km ($209.80)
	svcLongDelivery := &models.Service{
		ID:               "svc-e2e-deliv-long",
		TenantID:         ownerID,
		Name:             "Long Range Delivery",
		Category:         "delivery",
		TenantBasePrice:  10.0,
		TenantPricePerKM: 2.0,
		Latitude:         30.9,
		Longitude:        30.0,
	}
	mustCreateService(t, s, ctx, svcLongDelivery)

	// Standard Delivery Service: Base=$10, Rate=$2/km, Pickup at (30.1, 30.0) -> Booked distance ~11.1 km ($32.22)
	svcStdDelivery := &models.Service{
		ID:               "svc-e2e-deliv-std",
		TenantID:         ownerID,
		Name:             "Standard Delivery",
		Category:         "delivery",
		TenantBasePrice:  10.0,
		TenantPricePerKM: 2.0,
		Latitude:         30.1,
		Longitude:        30.0,
	}
	mustCreateService(t, s, ctx, svcStdDelivery)

	if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID:   ownerID,
		EmployeeID: empID,
		Latitude:   30.9,
		Longitude:  30.0,
		UpdatedAt:  time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed UpsertEmployeeLocation: %v", err)
	}

	// The X-Real-IP values double as Redis rate-limiter keys
	// (ratelimit:<prefix>:count:<ip>): testutil.IP gives a valid IPv4 per
	// request that differs between concurrent runs.
	var reqCounter int
	nextIP := func() string {
		reqCounter++
		return testutil.IP("rate-ip-e2e-adr0007", reqCounter)
	}

	// -------------------------------------------------------------------------
	// STEP 3: UNDER-DISTANCE RECONCILIATION REVIEW FLAG
	// -------------------------------------------------------------------------
	// FIX-COD-RECON: a COD job completes (cash recorded) with a
	// distance_review flag instead of entering escrow reconciliation.
	t.Run("E2E Step 3: Under-distance tracked waypoints (< 70% of booked) completes COD job with review flag", func(t *testing.T) {
		trackReq := map[string]any{
			"owner_id":       tokenOwner,
			"service_id":     svcLongDelivery.ID,
			"user_id":        tokenCust,
			"employee_id":    tokenEmp,
			"payment_method": "cod",
			"location":       models.Location{Latitude: 30.0, Longitude: 30.0},
			"destination":    models.Location{Latitude: 30.9, Longitude: 30.0},
		}
		body, _ := json.Marshal(trackReq)
		req := httptest.NewRequest("POST", "/users/jobs/track", bytes.NewReader(body))
		req.Header.Set("X-Real-IP", nextIP())
		rec := httptest.NewRecorder()
		u.TrackJob(rec, req)

		if rec.Code != http.StatusCreated {
			t.Fatalf("Expected 201 Created on TrackJob Step 3, got %d: %s", rec.Code, rec.Body.String())
		}
		var trackResp map[string]any
		json.Unmarshal(rec.Body.Bytes(), &trackResp)
		jobData, _ := trackResp["job"].(map[string]any)
		if jobData == nil {
			t.Fatalf("jobData is nil in TrackJob Step 3 response: %s", rec.Body.String())
		}
		jobID, _ := jobData["id"].(string)
		if jobID == "" {
			t.Fatalf("jobID is empty in TrackJob Step 3 response: %s", rec.Body.String())
		}

		// Simulate employee recording waypoints total ~5 km (far less than booked 100 km)
		if err := s.UpdateJobLocation(ctx, jobID, 30.045, 30.0); err != nil {
			t.Fatalf("seed UpdateJobLocation: %v", err)
		}

		// Attempt CompleteJob
		compReq := map[string]any{
			"job_id":          jobID,
			"cash_collected":  true,
			"requester_token": tokenEmp,
		}
		body, _ = json.Marshal(compReq)
		req = httptest.NewRequest("POST", "/users/jobs/complete", bytes.NewReader(body))
		req.Header.Set("X-Real-IP", nextIP())
		rec = httptest.NewRecorder()
		u.CompleteJob(rec, req)

		t.Logf("[RAW RESPONSE CompleteJob Under-Distance]: status=%d body=%s", rec.Code, rec.Body.String())
		if rec.Code != http.StatusOK {
			t.Fatalf("Expected 200 OK on COD completion with review flag, got %d", rec.Code)
		}
		var compResp map[string]any
		json.Unmarshal(rec.Body.Bytes(), &compResp)

		review, _ := compResp["distance_review"].(map[string]any)
		if review == nil {
			t.Errorf("Expected distance_review in response, got %v", compResp)
		}
		if _, ok := compResp["cash_amount_recorded"]; !ok {
			t.Errorf("Expected cash_amount_recorded in response, got %v", compResp)
		}

		// Confirm DB status is completed with the flag and the cash recorded
		dbJob := s.GetJob(ctx, jobID)
		if dbJob == nil {
			t.Fatalf("dbJob is nil for jobID %s in Step 3", jobID)
		}
		if dbJob.Status != models.JobStatusCompleted {
			t.Errorf("Expected DB job status completed, got %s", dbJob.Status)
		}
		if dbJob.DistanceReview == nil || dbJob.ActualCashAmount == nil {
			t.Errorf("Expected distance_review and actual_cash_amount on DB job, got review=%+v cash=%v", dbJob.DistanceReview, dbJob.ActualCashAmount)
		}
	})

	// -------------------------------------------------------------------------
	// STEP 4: OVER-DISTANCE LEGITIMATE DETOUR & GUARANTEED FLOOR + ESCROW CAP
	// -------------------------------------------------------------------------
	t.Run("E2E Step 4: Over-distance detour applies guaranteed floor and non-COD escrow cap", func(t *testing.T) {
		// Deposit $100 in owner wallet
		if err := s.Deposit(ctx, ownerID, 100.0); err != nil {
			t.Fatalf("seed Deposit: %v", err)
		}

		tokenCust2, _ := testGenerateToken(testutil.ID("cust2-adr0007"), "customer", ownerID, "cust2@example.com")
		if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
			TenantID:   ownerID,
			EmployeeID: empID,
			Latitude:   30.1,
			Longitude:  30.0,
			UpdatedAt:  time.Now().UTC(),
		}); err != nil {
			t.Fatalf("seed UpsertEmployeeLocation: %v", err)
		}
		trackReq := map[string]any{
			"owner_id":       tokenOwner,
			"service_id":     svcStdDelivery.ID,
			"user_id":        tokenCust2,
			"employee_id":    tokenEmp,
			"payment_method": "wallet",
			"location":       models.Location{Latitude: 30.0, Longitude: 30.0},
			"destination":    models.Location{Latitude: 30.1, Longitude: 30.0},
		}
		body, _ := json.Marshal(trackReq)
		req := httptest.NewRequest("POST", "/users/jobs/track", bytes.NewReader(body))
		req.Header.Set("X-Real-IP", nextIP())
		rec := httptest.NewRecorder()
		u.TrackJob(rec, req)

		if rec.Code != http.StatusCreated {
			t.Fatalf("Expected 201 Created on TrackJob Step 4, got %d: %s", rec.Code, rec.Body.String())
		}
		var trackResp map[string]any
		json.Unmarshal(rec.Body.Bytes(), &trackResp)
		jobData, _ := trackResp["job"].(map[string]any)
		if jobData == nil {
			t.Fatalf("jobData is nil in TrackJob Step 4 response: %s", rec.Body.String())
		}
		jobID, _ := jobData["id"].(string)
		if jobID == "" {
			t.Fatalf("jobID is empty in TrackJob Step 4 response: %s", rec.Body.String())
		}
		lockedEscrow, _ := jobData["locked_escrow_amount"].(float64)

		// Simulate driver taking a detour (waypoints adding ~27 km -> A_actual ~$65.60)
		if err := s.UpdateJobLocation(ctx, jobID, 30.15, 30.0); err != nil {
			t.Fatalf("seed UpdateJobLocation: %v", err)
		}
		if err := s.UpdateJobLocation(ctx, jobID, 30.25, 30.0); err != nil {
			t.Fatalf("seed UpdateJobLocation: %v", err)
		}

		// Complete job
		compReq := map[string]any{
			"job_id":          jobID,
			"requester_token": tokenEmp,
		}
		body, _ = json.Marshal(compReq)
		req = httptest.NewRequest("POST", "/users/jobs/complete", bytes.NewReader(body))
		req.Header.Set("X-Real-IP", nextIP())
		rec = httptest.NewRecorder()
		u.CompleteJob(rec, req)

		t.Logf("[RAW RESPONSE CompleteJob Over-Distance Escrow Cap]: status=%d body=%s", rec.Code, rec.Body.String())
		if rec.Code != http.StatusOK {
			t.Fatalf("Expected 200 OK on complete job, got %d: %s", rec.Code, rec.Body.String())
		}
		var compResp map[string]any
		json.Unmarshal(rec.Body.Bytes(), &compResp)
		totalAmount, _ := compResp["total_amount"].(float64)

		// Payout MUST be capped at lockedEscrow ($32.22) for non-COD job
		if totalAmount != lockedEscrow {
			t.Errorf("Expected payout capped at locked escrow (%.2f), got %.2f", lockedEscrow, totalAmount)
		}
	})

	// -------------------------------------------------------------------------
	// STEP 5: GPS SPEED-PLAUSIBILITY CHECK (>150 KM/H REJECTION)
	// -------------------------------------------------------------------------
	t.Run("E2E Step 5: Speed check (>150km/h) rejects teleportation jumps", func(t *testing.T) {
		tokenCust3, _ := testGenerateToken(testutil.ID("cust3-adr0007"), "customer", ownerID, "cust3@example.com")
		trackReq := map[string]any{
			"owner_id":       tokenOwner,
			"service_id":     svcStdDelivery.ID,
			"user_id":        tokenCust3,
			"employee_id":    tokenEmp,
			"payment_method": "cod",
			"location":       models.Location{Latitude: 30.0, Longitude: 30.0},
			"destination":    models.Location{Latitude: 30.1, Longitude: 30.0},
		}
		body, _ := json.Marshal(trackReq)
		req := httptest.NewRequest("POST", "/users/jobs/track", bytes.NewReader(body))
		req.Header.Set("X-Real-IP", nextIP())
		rec := httptest.NewRecorder()
		u.TrackJob(rec, req)

		if rec.Code != http.StatusCreated {
			t.Fatalf("Expected 201 Created on TrackJob Step 5, got %d: %s", rec.Code, rec.Body.String())
		}
		var trackResp map[string]any
		json.Unmarshal(rec.Body.Bytes(), &trackResp)
		jobData, _ := trackResp["job"].(map[string]any)
		if jobData == nil {
			t.Fatalf("jobData is nil in TrackJob Step 5 response: %s", rec.Body.String())
		}
		jobID, _ := jobData["id"].(string)
		if jobID == "" {
			t.Fatalf("jobID is empty in TrackJob Step 5 response: %s", rec.Body.String())
		}

		// Submit instantaneous jump: (30.0, 30.0) -> (40.0, 40.0) = ~1400 km jump in 1 second
		locReq := map[string]any{
			"job_id":          jobID,
			"latitude":        40.0,
			"longitude":       40.0,
			"requester_token": tokenEmp,
		}
		body, _ = json.Marshal(locReq)
		req = httptest.NewRequest("POST", "/users/jobs/location", bytes.NewReader(body))
		req.Header.Set("X-Real-IP", nextIP())
		rec = httptest.NewRecorder()
		u.UpdateJobLocation(rec, req)

		t.Logf("[RAW RESPONSE UpdateJobLocation Teleportation Jump]: status=%d body=%s", rec.Code, rec.Body.String())
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("Expected 400 Bad Request on teleportation speed jump, got %d", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "speed") && !strings.Contains(rec.Body.String(), "implausible") {
			t.Errorf("Expected speed warning in response, got %s", rec.Body.String())
		}
	})
}
