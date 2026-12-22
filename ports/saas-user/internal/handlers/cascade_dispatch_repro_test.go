package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/ports/saas-user/internal/geo"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/models"
)

// ---------------------------------------------------------------------------
// 1. TrackJob Creates PendingDispatch Without Pricing (Auto-Dispatch)
// ---------------------------------------------------------------------------

func TestCascade_TrackJob_CreatesPendingDispatchWithoutPricing(t *testing.T) {
	u, s, _, cleanup := setupDispatchTestHarness(t)
	if u == nil {
		return
	}
	defer cleanup()

	ctx := context.Background()
	ownerID := "tenant-cascade-create"
	// ADR-0024: open subscription so TrackJob passes the closed-tenant gate.
	if err := s.UpsertSubscription(ctx, &models.Subscription{TenantID: ownerID, Tier: models.PlanPaid, ExpiresAt: time.Now().UTC().Add(24 * time.Hour)}); err != nil {
		t.Fatalf("seed UpsertSubscription: %v", err)
	}
	custID := "cust-cascade-create"
	empID := "emp-under-tenant-cascade-create"
	svcID := "svc-cascade-create"

	mustCreateService(t, s, ctx, &models.Service{
		ID:               svcID,
		TenantID:         ownerID,
		Name:             "Delivery Service",
		Category:         "delivery",
		TenantBasePrice:  25.0,
		TenantPricePerKM: 2.0,
		Latitude:         30.0444,
		Longitude:        31.2357,
	})

	// Seed fresh courier location (1 km away)
	now := time.Now().UTC()
	if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID:   ownerID,
		EmployeeID: empID,
		Latitude:   30.0450,
		Longitude:  31.2360,
		UpdatedAt:  now,
	}); err != nil {
		t.Fatalf("seed UpsertEmployeeLocation: %v", err)
	}

	tokenCust, _ := testGenerateToken(custID, "user", ownerID, "cust@test.com")

	body, _ := json.Marshal(map[string]any{
		"service_id":     svcID,
		"user_id":        tokenCust,
		"payment_method": "cod",
		"location":       models.Location{Latitude: 30.0444, Longitude: 31.2357},
		"destination":    models.Location{Latitude: 30.0500, Longitude: 31.2400},
	})
	req := httptest.NewRequest("POST", "/users/jobs/track", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	u.TrackJob(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("Expected 201 Created for cascade dispatch job, got %d. Body: %s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Message string     `json:"message"`
		Job     models.Job `json:"job"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if resp.Job.Status != models.JobStatusPendingDispatch {
		t.Errorf("Expected job status %q, got %q", models.JobStatusPendingDispatch, resp.Job.Status)
	}
	if resp.Job.EmployeeID != "" {
		t.Errorf("Expected job.EmployeeID to be empty before acceptance, got %q", resp.Job.EmployeeID)
	}
	if resp.Job.CurrentOfferedEmployeeID != empID {
		t.Errorf("Expected CurrentOfferedEmployeeID to be %q, got %q", empID, resp.Job.CurrentOfferedEmployeeID)
	}
	if resp.Job.OfferExpiresAt == nil {
		t.Errorf("Expected OfferExpiresAt to be set")
	} else if resp.Job.OfferExpiresAt.Before(now.Add(50 * time.Second)) {
		t.Errorf("Expected OfferExpiresAt to be ~60s in future, got %v", resp.Job.OfferExpiresAt)
	}
	// PRICING MUST NOT BE CALCULATED BEFORE ACCEPTANCE
	if resp.Job.BookedDistance != 0 {
		t.Errorf("Expected BookedDistance to be 0 before acceptance, got %v", resp.Job.BookedDistance)
	}
	if resp.Job.LockedEscrowAmount != 0 {
		t.Errorf("Expected LockedEscrowAmount to be 0 before acceptance, got %v", resp.Job.LockedEscrowAmount)
	}
}

// ---------------------------------------------------------------------------
// 2. Zero Couriers Available Transitions to Unavailable (NOT 422)
// ---------------------------------------------------------------------------

func TestCascade_TrackJob_ZeroCouriers_ReturnsUnavailableNot422(t *testing.T) {
	u, s, _, cleanup := setupDispatchTestHarness(t)
	if u == nil {
		return
	}
	defer cleanup()

	ctx := context.Background()
	ownerID := "tenant-zero-couriers"
	// ADR-0024: open subscription so TrackJob passes the closed-tenant gate.
	if err := s.UpsertSubscription(ctx, &models.Subscription{TenantID: ownerID, Tier: models.PlanPaid, ExpiresAt: time.Now().UTC().Add(24 * time.Hour)}); err != nil {
		t.Fatalf("seed UpsertSubscription: %v", err)
	}
	custID := "cust-zero-couriers"
	svcID := "svc-zero-couriers"

	mustCreateService(t, s, ctx, &models.Service{
		ID:               svcID,
		TenantID:         ownerID,
		Name:             "Delivery Service",
		Category:         "delivery",
		TenantBasePrice:  25.0,
		TenantPricePerKM: 2.0,
		Latitude:         30.0444,
		Longitude:        31.2357,
	})

	tokenCust, _ := testGenerateToken(custID, "user", ownerID, "cust@test.com")

	body, _ := json.Marshal(map[string]any{
		"service_id":     svcID,
		"user_id":        tokenCust,
		"payment_method": "cod",
		"location":       models.Location{Latitude: 30.0444, Longitude: 31.2357},
		"destination":    models.Location{Latitude: 30.0500, Longitude: 31.2400},
	})
	req := httptest.NewRequest("POST", "/users/jobs/track", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	u.TrackJob(rec, req)

	// MUST NOT be 422 UnprocessableEntity!
	if rec.Code != http.StatusCreated {
		t.Fatalf("Expected 201 Created with unavailable job, got %d. Body: %s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Job models.Job `json:"job"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)

	if resp.Job.Status != models.JobStatusUnavailable {
		t.Errorf("Expected job status %q, got %q", models.JobStatusUnavailable, resp.Job.Status)
	}
	if resp.Job.BookedDistance != 0 {
		t.Errorf("Expected BookedDistance to be 0, got %v", resp.Job.BookedDistance)
	}
}

// ---------------------------------------------------------------------------
// 3. Sequential Cascade: Decline Advances to Next Nearest, Pricing at Accept
// ---------------------------------------------------------------------------

func TestCascade_SequentialOffers_DeclineAdvancesAndPricingAtAccept(t *testing.T) {
	u, s, _, cleanup := setupDispatchTestHarness(t)
	if u == nil {
		return
	}
	defer cleanup()

	routesSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"routes": []map[string]any{
				{"distanceMeters": 29400, "duration": "2100s"},
			},
		})
	}))
	defer routesSrv.Close()
	u.SetGeoClient(geo.NewClient(geo.Config{APIKey: "test-routes-key", RoutesBaseURL: routesSrv.URL}))

	ctx := context.Background()
	ownerID := "tenant-cascade-adv"
	// ADR-0024: open subscription so TrackJob passes the closed-tenant gate.
	if err := s.UpsertSubscription(ctx, &models.Subscription{TenantID: ownerID, Tier: models.PlanPaid, ExpiresAt: time.Now().UTC().Add(24 * time.Hour)}); err != nil {
		t.Fatalf("seed UpsertSubscription: %v", err)
	}
	custID := "cust-cascade-adv"
	empClose := "emp-close-under-tenant-cascade-adv"
	empFar := "emp-far-under-tenant-cascade-adv"
	svcID := "svc-cascade-adv"

	mustCreateService(t, s, ctx, &models.Service{
		ID:               svcID,
		TenantID:         ownerID,
		Name:             "Transport Service",
		Category:         "transport",
		TenantBasePrice:  20.0,
		TenantPricePerKM: 5.0,
		Latitude:         30.0000,
		Longitude:        31.0000,
	})

	now := time.Now().UTC()
	// Customer at (30.0, 31.0)
	custLoc := models.Location{Latitude: 30.0000, Longitude: 31.0000}

	// empClose is ~1.11 km away (0.01 deg lat difference)
	if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID:   ownerID,
		EmployeeID: empClose,
		Latitude:   30.0100,
		Longitude:  31.0000,
		UpdatedAt:  now,
	}); err != nil {
		t.Fatalf("seed UpsertEmployeeLocation: %v", err)
	}

	// empFar is ~5.55 km away (0.05 deg lat difference)
	if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID:   ownerID,
		EmployeeID: empFar,
		Latitude:   30.0500,
		Longitude:  31.0000,
		UpdatedAt:  now,
	}); err != nil {
		t.Fatalf("seed UpsertEmployeeLocation: %v", err)
	}

	tokenCust, _ := testGenerateToken(custID, "user", ownerID, "cust@test.com")
	tokenClose, _ := testGenerateToken(empClose, "employee", ownerID, "close@test.com")
	tokenFar, _ := testGenerateToken(empFar, "employee", ownerID, "far@test.com")

	destLoc := models.Location{Latitude: 30.0800, Longitude: 31.2800}

	// 1. Customer creates job without employee_id
	body, _ := json.Marshal(map[string]any{
		"service_id":     svcID,
		"user_id":        tokenCust,
		"payment_method": "cod",
		"location":       custLoc,
		"destination":    destLoc,
	})
	req := httptest.NewRequest("POST", "/users/jobs/track", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	u.TrackJob(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("TrackJob failed: %d, body: %s", rec.Code, rec.Body.String())
	}
	var trackResp struct {
		Job models.Job `json:"job"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &trackResp)
	jobID := trackResp.Job.ID

	// First offer must go to empClose (nearest)
	if trackResp.Job.CurrentOfferedEmployeeID != empClose {
		t.Fatalf("Expected first offer to go to nearest courier %q, got %q", empClose, trackResp.Job.CurrentOfferedEmployeeID)
	}

	// 2. empClose declines the offer
	declineBody, _ := json.Marshal(map[string]any{
		"job_id": jobID,
	})
	declineReq := httptest.NewRequest("POST", fmt.Sprintf("/users/employee/jobs/%s/decline", jobID), bytes.NewReader(declineBody))
	declineReq.Header.Set("Authorization", "Bearer "+tokenClose)
	declineRec := httptest.NewRecorder()
	u.DeclineJobOffer(declineRec, declineReq)

	if declineRec.Code != http.StatusOK {
		t.Fatalf("DeclineJobOffer failed: %d, body: %s", declineRec.Code, declineRec.Body.String())
	}

	// 3. Verify job advanced to empFar
	jobAfterDecline := s.GetJob(ctx, jobID)
	if jobAfterDecline == nil {
		t.Fatalf("Job %s not found", jobID)
	}
	if jobAfterDecline.Status != models.JobStatusPendingDispatch {
		t.Errorf("Expected status pending_dispatch after decline, got %q", jobAfterDecline.Status)
	}
	if jobAfterDecline.CurrentOfferedEmployeeID != empFar {
		t.Fatalf("Expected offer to cascade to next nearest %q, got %q", empFar, jobAfterDecline.CurrentOfferedEmployeeID)
	}
	// Distance and pricing STILL not calculated!
	if jobAfterDecline.BookedDistance != 0 {
		t.Errorf("Expected BookedDistance still 0, got %v", jobAfterDecline.BookedDistance)
	}

	// 4. empFar accepts the offer!
	acceptBody, _ := json.Marshal(map[string]any{
		"job_id": jobID,
	})
	acceptReq := httptest.NewRequest("POST", fmt.Sprintf("/users/employee/jobs/%s/accept", jobID), bytes.NewReader(acceptBody))
	acceptReq.Header.Set("Authorization", "Bearer "+tokenFar)
	acceptRec := httptest.NewRecorder()
	u.AcceptJobOffer(acceptRec, acceptReq)

	if acceptRec.Code != http.StatusOK {
		t.Fatalf("AcceptJobOffer failed: %d, body: %s", acceptRec.Code, acceptRec.Body.String())
	}

	// 5. Verify final accepted state & pricing derives from trip distance (NOT courier proximity)
	jobFinal := s.GetJob(ctx, jobID)
	if jobFinal.EmployeeID != empFar {
		t.Errorf("Expected assigned EmployeeID to be %q, got %q", empFar, jobFinal.EmployeeID)
	}
	if jobFinal.Status != models.JobStatusAwaitingPriceResponse {
		t.Errorf("Expected transport job status to be awaiting_price_response, got %q", jobFinal.Status)
	}
	expectedDist := 29.4
	if math.Abs(jobFinal.BookedDistance-expectedDist) > 0.01 {
		t.Errorf("Expected BookedDistance to be road distance (%.3f km), got %.3f km", expectedDist, jobFinal.BookedDistance)
	}
	if jobFinal.DistanceSource != models.DistanceSourceRoad {
		t.Errorf("Expected DistanceSource %q, got %q", models.DistanceSourceRoad, jobFinal.DistanceSource)
	}
	expectedPrice := math.Round((20.0+(expectedDist*5.0))*100) / 100
	if math.Abs(jobFinal.SuggestedPrice-expectedPrice) > 0.02 {
		t.Errorf("Expected SuggestedPrice based on road distance (~%.2f), got %.2f", expectedPrice, jobFinal.SuggestedPrice)
	}
}

// ---------------------------------------------------------------------------
// 4. Race 1: Two jobs cascading to the same courier — courier accepts only one
// ---------------------------------------------------------------------------

func TestCascade_Race1_TwoJobsToSameCourier_AcceptOnlyOne(t *testing.T) {
	u, s, _, cleanup := setupDispatchTestHarness(t)
	if u == nil {
		return
	}
	defer cleanup()

	ctx := context.Background()
	ownerID := "tenant-race-two-jobs"
	// ADR-0024: open subscription so TrackJob passes the closed-tenant gate.
	if err := s.UpsertSubscription(ctx, &models.Subscription{TenantID: ownerID, Tier: models.PlanPaid, ExpiresAt: time.Now().UTC().Add(24 * time.Hour)}); err != nil {
		t.Fatalf("seed UpsertSubscription: %v", err)
	}
	empSolo := "emp-solo-under-tenant-race-two-jobs"
	empBackup := "emp-backup-under-tenant-race-two-jobs"
	svcID := "svc-race-two-jobs"

	mustCreateService(t, s, ctx, &models.Service{
		ID:               svcID,
		TenantID:         ownerID,
		Name:             "Delivery Service",
		Category:         "delivery",
		TenantBasePrice:  30.0,
		TenantPricePerKM: 3.0,
		Latitude:         30.0000,
		Longitude:        31.0000,
	})

	now := time.Now().UTC()
	// empSolo is closest (1 km away)
	if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID:   ownerID,
		EmployeeID: empSolo,
		Latitude:   30.0100,
		Longitude:  31.0000,
		UpdatedAt:  now,
	}); err != nil {
		t.Fatalf("seed UpsertEmployeeLocation: %v", err)
	}
	// empBackup is farther (5 km away)
	if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID:   ownerID,
		EmployeeID: empBackup,
		Latitude:   30.0500,
		Longitude:  31.0000,
		UpdatedAt:  now,
	}); err != nil {
		t.Fatalf("seed UpsertEmployeeLocation: %v", err)
	}

	tokenCust1, _ := testGenerateToken("cust-1", "user", ownerID, "cust1@test.com")
	tokenSolo, _ := testGenerateToken(empSolo, "employee", ownerID, "solo@test.com")

	// Create Job 1 -> offered to empSolo
	body1, _ := json.Marshal(map[string]any{
		"service_id":     svcID,
		"user_id":        tokenCust1,
		"payment_method": "cod",
		"location":       models.Location{Latitude: 30.0, Longitude: 31.0},
		"destination":    models.Location{Latitude: 30.05, Longitude: 31.05},
	})
	req1 := httptest.NewRequest("POST", "/users/jobs/track", bytes.NewReader(body1))
	rec1 := httptest.NewRecorder()
	u.TrackJob(rec1, req1)
	var resp1 struct{ Job models.Job }
	_ = json.Unmarshal(rec1.Body.Bytes(), &resp1)
	job1ID := resp1.Job.ID

	// Create Job 2 offered to empSolo (simulating concurrent offer scenario)
	expires := now.Add(60 * time.Second)
	job2ID := "job-race1-job2"
	if err := s.CreateJob(ctx, &models.Job{
		ID:                       job2ID,
		OwnerID:                  ownerID,
		UserID:                   "cust-2",
		ServiceID:                svcID,
		Status:                   models.JobStatusPendingDispatch,
		CurrentOfferedEmployeeID: empSolo,
		OfferExpiresAt:           &expires,
		OfferedEmployeeIDs:       []string{empSolo},
		PaymentMethod:            "cod",
		Location:                 models.Location{Latitude: 30.0, Longitude: 31.0},
		Destination:              models.Location{Latitude: 30.05, Longitude: 31.05},
		CreatedAt:                now,
		UpdatedAt:                now,
	}); err != nil {
		t.Fatalf("seed CreateJob: %v", err)
	}

	// Courier accepts Job 1 -> SUCCESS!
	acceptReq1 := httptest.NewRequest("POST", fmt.Sprintf("/users/employee/jobs/%s/accept", job1ID), nil)
	acceptReq1.Header.Set("Authorization", "Bearer "+tokenSolo)
	acceptRec1 := httptest.NewRecorder()
	u.AcceptJobOffer(acceptRec1, acceptReq1)

	if acceptRec1.Code != http.StatusOK {
		t.Fatalf("Accepting Job 1 failed: %d, body: %s", acceptRec1.Code, acceptRec1.Body.String())
	}

	job1 := s.GetJob(ctx, job1ID)
	if job1.Status != models.JobStatusActive {
		t.Fatalf("Expected Job 1 to be active, got %s", job1.Status)
	}

	// Courier tries to accept Job 2 -> MUST BE REJECTED (courier is already busy with active Job 1)
	acceptReq2 := httptest.NewRequest("POST", fmt.Sprintf("/users/employee/jobs/%s/accept", job2ID), nil)
	acceptReq2.Header.Set("Authorization", "Bearer "+tokenSolo)
	acceptRec2 := httptest.NewRecorder()
	u.AcceptJobOffer(acceptRec2, acceptReq2)

	if acceptRec2.Code != http.StatusConflict {
		t.Fatalf("Expected 409 Conflict when busy courier tries to accept second job, got %d. Body: %s", acceptRec2.Code, acceptRec2.Body.String())
	}

	// Job 2 offer to empSolo should be invalidated and cascaded to empBackup!
	job2 := s.GetJob(ctx, job2ID)
	if job2.CurrentOfferedEmployeeID != empBackup {
		t.Errorf("Expected Job 2 to cascade to empBackup, got %q", job2.CurrentOfferedEmployeeID)
	}
}

// ---------------------------------------------------------------------------
// 5. Race 2: Boundary Expiry Race
// ---------------------------------------------------------------------------

func TestCascade_Race2_BoundaryExpiry(t *testing.T) {
	u, s, _, cleanup := setupDispatchTestHarness(t)
	if u == nil {
		return
	}
	defer cleanup()

	ctx := context.Background()
	ownerID := "tenant-race-boundary"
	// ADR-0024: open subscription so TrackJob passes the closed-tenant gate.
	if err := s.UpsertSubscription(ctx, &models.Subscription{TenantID: ownerID, Tier: models.PlanPaid, ExpiresAt: time.Now().UTC().Add(24 * time.Hour)}); err != nil {
		t.Fatalf("seed UpsertSubscription: %v", err)
	}
	empID := "emp-under-tenant-race-boundary"
	svcID := "svc-race-boundary"

	mustCreateService(t, s, ctx, &models.Service{
		ID:               svcID,
		TenantID:         ownerID,
		Name:             "Delivery Service",
		Category:         "delivery",
		TenantBasePrice:  30.0,
		TenantPricePerKM: 3.0,
		Latitude:         30.0000,
		Longitude:        31.0000,
	})

	now := time.Now().UTC()
	if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID:   ownerID,
		EmployeeID: empID,
		Latitude:   30.0100,
		Longitude:  31.0000,
		UpdatedAt:  now,
	}); err != nil {
		t.Fatalf("seed UpsertEmployeeLocation: %v", err)
	}

	// Create job with an offer that expired 1 millisecond ago
	expired := now.Add(-1 * time.Millisecond)
	job := &models.Job{
		ID:                       "job-boundary-expired",
		OwnerID:                  ownerID,
		UserID:                   "cust-boundary",
		ServiceID:                svcID,
		Status:                   models.JobStatusPendingDispatch,
		CurrentOfferedEmployeeID: empID,
		OfferExpiresAt:           &expired,
		OfferedEmployeeIDs:       []string{empID},
		Location:                 models.Location{Latitude: 30.0, Longitude: 31.0},
		PaymentMethod:            "cod",
		CreatedAt:                now.Add(-61 * time.Second),
		UpdatedAt:                now.Add(-61 * time.Second),
	}
	if err := s.CreateJob(ctx, job); err != nil {
		t.Fatalf("seed CreateJob: %v", err)
	}

	tokenEmp, _ := testGenerateToken(empID, "employee", ownerID, "emp@test.com")

	// Courier attempts to accept expired offer
	req := httptest.NewRequest("POST", "/users/employee/jobs/job-boundary-expired/accept", nil)
	req.Header.Set("Authorization", "Bearer "+tokenEmp)
	rec := httptest.NewRecorder()
	u.AcceptJobOffer(rec, req)

	// Must be rejected deterministically as expired!
	if rec.Code != http.StatusConflict {
		t.Fatalf("Expected 409 Conflict for accept on expired offer, got %d. Body: %s", rec.Code, rec.Body.String())
	}

	// Job should have cascaded to unavailable (since empID was only courier)
	updated := s.GetJob(ctx, job.ID)
	if updated.Status != models.JobStatusUnavailable {
		t.Errorf("Expected job status to be unavailable after cascade exhaustion, got %q", updated.Status)
	}
}

// ---------------------------------------------------------------------------
// 6. Race 3: Stale Courier Location Auto-Declines Offer
// ---------------------------------------------------------------------------

func TestCascade_Race3_StaleCourierLocation_AutoDeclines(t *testing.T) {
	u, s, _, cleanup := setupDispatchTestHarness(t)
	if u == nil {
		return
	}
	defer cleanup()

	ctx := context.Background()
	ownerID := "tenant-stale-loc"
	// ADR-0024: open subscription so TrackJob passes the closed-tenant gate.
	if err := s.UpsertSubscription(ctx, &models.Subscription{TenantID: ownerID, Tier: models.PlanPaid, ExpiresAt: time.Now().UTC().Add(24 * time.Hour)}); err != nil {
		t.Fatalf("seed UpsertSubscription: %v", err)
	}
	empStale := "emp-stale-under-tenant-stale-loc"
	empFresh := "emp-fresh-under-tenant-stale-loc"
	svcID := "svc-stale-loc"

	mustCreateService(t, s, ctx, &models.Service{
		ID:               svcID,
		TenantID:         ownerID,
		Name:             "Delivery Service",
		Category:         "delivery",
		TenantBasePrice:  30.0,
		TenantPricePerKM: 3.0,
		Latitude:         30.0000,
		Longitude:        31.0000,
	})

	now := time.Now().UTC()
	// empStale ping was 6 minutes ago (> 5 min freshness window)
	if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID:   ownerID,
		EmployeeID: empStale,
		Latitude:   30.0100,
		Longitude:  31.0000,
		UpdatedAt:  now.Add(-6 * time.Minute),
	}); err != nil {
		t.Fatalf("seed UpsertEmployeeLocation: %v", err)
	}

	// empFresh ping was just now
	if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID:   ownerID,
		EmployeeID: empFresh,
		Latitude:   30.0200,
		Longitude:  31.0000,
		UpdatedAt:  now,
	}); err != nil {
		t.Fatalf("seed UpsertEmployeeLocation: %v", err)
	}

	// Create job with offer to empStale
	future := now.Add(50 * time.Second)
	job := &models.Job{
		ID:                       "job-stale-location",
		OwnerID:                  ownerID,
		UserID:                   "cust-stale",
		ServiceID:                svcID,
		Status:                   models.JobStatusPendingDispatch,
		CurrentOfferedEmployeeID: empStale,
		OfferExpiresAt:           &future,
		OfferedEmployeeIDs:       []string{empStale},
		Location:                 models.Location{Latitude: 30.0, Longitude: 31.0},
		PaymentMethod:            "cod",
		CreatedAt:                now,
		UpdatedAt:                now,
	}
	if err := s.CreateJob(ctx, job); err != nil {
		t.Fatalf("seed CreateJob: %v", err)
	}

	tokenStale, _ := testGenerateToken(empStale, "employee", ownerID, "stale@test.com")

	// Courier attempts to accept with stale location
	req := httptest.NewRequest("POST", "/users/employee/jobs/job-stale-location/accept", nil)
	req.Header.Set("Authorization", "Bearer "+tokenStale)
	rec := httptest.NewRecorder()
	u.AcceptJobOffer(rec, req)

	// Must be rejected due to stale location!
	if rec.Code != http.StatusConflict {
		t.Fatalf("Expected 409 Conflict when courier with stale location tries to accept, got %d. Body: %s", rec.Code, rec.Body.String())
	}

	// Cascade should have automatically advanced to empFresh
	updated := s.GetJob(ctx, job.ID)
	if updated.CurrentOfferedEmployeeID != empFresh {
		t.Errorf("Expected job offer to cascade to empFresh, got %q", updated.CurrentOfferedEmployeeID)
	}
}

// ---------------------------------------------------------------------------
// 7. Cancellation during pending_dispatch halts cascade cleanly
// ---------------------------------------------------------------------------

func TestCascade_CustomerCancelsDuringPendingDispatch_HaltsCascade(t *testing.T) {
	u, s, _, cleanup := setupDispatchTestHarness(t)
	if u == nil {
		return
	}
	defer cleanup()

	ctx := context.Background()
	ownerID := "tenant-cancel-cascade"
	// ADR-0024: open subscription so TrackJob passes the closed-tenant gate.
	if err := s.UpsertSubscription(ctx, &models.Subscription{TenantID: ownerID, Tier: models.PlanPaid, ExpiresAt: time.Now().UTC().Add(24 * time.Hour)}); err != nil {
		t.Fatalf("seed UpsertSubscription: %v", err)
	}
	emp1 := "emp1-under-tenant-cancel-cascade"
	emp2 := "emp2-under-tenant-cancel-cascade"
	svcID := "svc-cancel-cascade"
	custID := "cust-canceller"

	mustCreateService(t, s, ctx, &models.Service{
		ID:               svcID,
		TenantID:         ownerID,
		Name:             "Delivery Service",
		Category:         "delivery",
		TenantBasePrice:  25.0,
		TenantPricePerKM: 2.0,
		Latitude:         30.0000,
		Longitude:        31.0000,
	})

	now := time.Now().UTC()
	if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID:   ownerID,
		EmployeeID: emp1,
		Latitude:   30.0100,
		Longitude:  31.0000,
		UpdatedAt:  now,
	}); err != nil {
		t.Fatalf("seed UpsertEmployeeLocation: %v", err)
	}
	if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID:   ownerID,
		EmployeeID: emp2,
		Latitude:   30.0200,
		Longitude:  31.0000,
		UpdatedAt:  now,
	}); err != nil {
		t.Fatalf("seed UpsertEmployeeLocation: %v", err)
	}

	tokenCust, _ := testGenerateToken(custID, "user", ownerID, "cust@test.com")
	tokenEmp1, _ := testGenerateToken(emp1, "employee", ownerID, "emp1@test.com")

	// 1. Customer books a job (triggers pending_dispatch cascade)
	trackBody := map[string]any{
		"user_id":        tokenCust,
		"service_id":     svcID,
		"payment_method": "wallet",
		"location": models.Location{
			Latitude:  30.0000,
			Longitude: 31.0000,
		},
		"destination": models.Location{
			Latitude:  30.0500,
			Longitude: 31.0500,
		},
	}
	b, _ := json.Marshal(trackBody)
	req := httptest.NewRequest("POST", "/users/jobs/track", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+tokenCust)
	rec := httptest.NewRecorder()
	u.TrackJob(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("TrackJob failed: %d, body: %s", rec.Code, rec.Body.String())
	}
	var trackResp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &trackResp)
	jobMap := trackResp["job"].(map[string]any)
	jobID := jobMap["id"].(string)

	// Verify job created in pending_dispatch and offered to emp1
	job := s.GetJob(ctx, jobID)
	if job.Status != models.JobStatusPendingDispatch || job.CurrentOfferedEmployeeID != emp1 {
		t.Fatalf("Expected job in pending_dispatch with offer to emp1, got status=%s, offered=%s", job.Status, job.CurrentOfferedEmployeeID)
	}

	// 2. Customer cancels the job while it is still in pending_dispatch
	cancelBody := map[string]any{
		"job_id":       jobID,
		"requester_id": tokenCust,
		"reason":       "Customer changed their mind",
	}
	cb, _ := json.Marshal(cancelBody)
	cancelReq := httptest.NewRequest("POST", "/users/jobs/cancel", bytes.NewReader(cb))
	cancelReq.Header.Set("Authorization", "Bearer "+tokenCust)
	cancelRec := httptest.NewRecorder()
	u.CancelJob(cancelRec, cancelReq)

	if cancelRec.Code != http.StatusOK {
		t.Fatalf("Expected 200 OK for cancelling pending_dispatch job, got %d. Body: %s", cancelRec.Code, cancelRec.Body.String())
	}

	// Verify job is cancelled and current offer is cleared
	cancelledJob := s.GetJob(ctx, jobID)
	if cancelledJob.Status != models.JobStatusCancelled {
		t.Errorf("Expected job status to be cancelled, got %q", cancelledJob.Status)
	}
	if cancelledJob.CurrentOfferedEmployeeID != "" {
		t.Errorf("Expected current_offered_employee_id to be cleared, got %q", cancelledJob.CurrentOfferedEmployeeID)
	}
	if cancelledJob.CancellationReason != "Customer changed their mind" {
		t.Errorf("Expected cancellation reason 'Customer changed their mind', got %q", cancelledJob.CancellationReason)
	}

	// 3. Courier emp1 tries to accept the now-cancelled job -> Must be rejected with 409 Conflict!
	acceptReq := httptest.NewRequest("POST", "/users/employee/jobs/"+jobID+"/accept", nil)
	acceptReq.Header.Set("Authorization", "Bearer "+tokenEmp1)
	acceptRec := httptest.NewRecorder()
	u.AcceptJobOffer(acceptRec, acceptReq)

	if acceptRec.Code != http.StatusConflict {
		t.Fatalf("Expected 409 Conflict when accepting cancelled job, got %d. Body: %s", acceptRec.Code, acceptRec.Body.String())
	}

	// 4. Verify cascade did NOT advance to emp2 (cascade halted)
	afterAttempt := s.GetJob(ctx, jobID)
	if afterAttempt.Status != models.JobStatusCancelled {
		t.Errorf("Job status should remain cancelled, got %q", afterAttempt.Status)
	}
	if afterAttempt.CurrentOfferedEmployeeID != "" {
		t.Errorf("Job should not have been offered to anyone else, got offered: %q", afterAttempt.CurrentOfferedEmployeeID)
	}
}

// ---------------------------------------------------------------------------
// 7. F-01 Repro: Offered Courier Can View Job Details During Pending Dispatch
// ---------------------------------------------------------------------------

func TestCascade_OfferedCourierCanViewJobDetails_F01(t *testing.T) {
	u, s, _, cleanup := setupDispatchTestHarness(t)
	if u == nil {
		return
	}
	defer cleanup()

	ctx := context.Background()
	ownerID := "tenant-f01-view"
	// ADR-0024: open subscription so TrackJob passes the closed-tenant gate.
	if err := s.UpsertSubscription(ctx, &models.Subscription{TenantID: ownerID, Tier: models.PlanPaid, ExpiresAt: time.Now().UTC().Add(24 * time.Hour)}); err != nil {
		t.Fatalf("seed UpsertSubscription: %v", err)
	}
	custID := "cust-f01-view"
	empOffered := "emp-under-tenant-f01-view-1"
	empOther := "emp-under-tenant-f01-view-2"
	svcID := "svc-f01-view"

	mustCreateService(t, s, ctx, &models.Service{
		ID:               svcID,
		TenantID:         ownerID,
		Name:             "Delivery F01",
		Category:         "delivery",
		TenantBasePrice:  20.0,
		TenantPricePerKM: 2.0,
		Latitude:         30.0444,
		Longitude:        31.2357,
	})

	now := time.Now().UTC()
	if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID:   ownerID,
		EmployeeID: empOffered,
		Latitude:   30.0444,
		Longitude:  31.2357,
		UpdatedAt:  now,
	}); err != nil {
		t.Fatalf("seed UpsertEmployeeLocation: %v", err)
	}
	if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID:   ownerID,
		EmployeeID: empOther,
		Latitude:   30.0450,
		Longitude:  31.2360,
		UpdatedAt:  now,
	}); err != nil {
		t.Fatalf("seed UpsertEmployeeLocation: %v", err)
	}

	expiry := now.Add(60 * time.Second)
	job := &models.Job{
		ID:                       "job-f01-test",
		OwnerID:                  ownerID,
		UserID:                   custID,
		ServiceID:                svcID,
		Status:                   models.JobStatusPendingDispatch,
		CurrentOfferedEmployeeID: empOffered,
		OfferExpiresAt:           &expiry,
		OfferedEmployeeIDs:       []string{empOffered},
		PaymentMethod:            "wallet",
		Location:                 models.Location{Latitude: 30.0444, Longitude: 31.2357},
		CreatedAt:                now,
		UpdatedAt:                now,
	}
	if err := s.CreateJob(ctx, job); err != nil {
		t.Fatalf("Failed to create job: %v", err)
	}

	tokenOffered, _ := testGenerateToken(empOffered, "employee", ownerID, "emp1@test.com")
	tokenOther, _ := testGenerateToken(empOther, "employee", ownerID, "emp2@test.com")

	// 1. Offered courier should be able to view job details (200 OK)
	req := httptest.NewRequest("GET", "/users/jobs/get?id=job-f01-test&requester_id="+tokenOffered, nil)
	rec := httptest.NewRecorder()
	u.GetJob(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("F-01 Repro failure: expected 200 OK for offered courier viewing job details, got %d. Body: %s", rec.Code, rec.Body.String())
	}

	var respJob models.Job
	if err := json.NewDecoder(rec.Body).Decode(&respJob); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}
	if respJob.ID != "job-f01-test" {
		t.Errorf("Expected job ID job-f01-test, got %q", respJob.ID)
	}

	// 2. Unoffered courier must still be rejected with 403 Forbidden
	reqOther := httptest.NewRequest("GET", "/users/jobs/get?id=job-f01-test&requester_id="+tokenOther, nil)
	recOther := httptest.NewRecorder()
	u.GetJob(recOther, reqOther)

	if recOther.Code != http.StatusForbidden {
		t.Errorf("Expected 403 Forbidden for unoffered courier, got %d. Body: %s", recOther.Code, recOther.Body.String())
	}
}

// ---------------------------------------------------------------------------
// 8. F-02 Repro: Courier Double-Accept Race Condition
// ---------------------------------------------------------------------------

func TestCascade_CourierDoubleAcceptRace_F02(t *testing.T) {
	u, s, _, cleanup := setupDispatchTestHarness(t)
	if u == nil {
		return
	}
	defer cleanup()

	ctx := context.Background()
	ownerID := "tenant-f02-race"
	// ADR-0024: open subscription so TrackJob passes the closed-tenant gate.
	if err := s.UpsertSubscription(ctx, &models.Subscription{TenantID: ownerID, Tier: models.PlanPaid, ExpiresAt: time.Now().UTC().Add(24 * time.Hour)}); err != nil {
		t.Fatalf("seed UpsertSubscription: %v", err)
	}
	empID := "emp-under-tenant-f02-race"
	svcID := "svc-f02-race"

	mustCreateService(t, s, ctx, &models.Service{
		ID:               svcID,
		TenantID:         ownerID,
		Name:             "Delivery F02",
		Category:         "delivery",
		TenantBasePrice:  20.0,
		TenantPricePerKM: 2.0,
		Latitude:         30.0444,
		Longitude:        31.2357,
	})

	now := time.Now().UTC()
	if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID:   ownerID,
		EmployeeID: empID,
		Latitude:   30.0444,
		Longitude:  31.2357,
		UpdatedAt:  now,
	}); err != nil {
		t.Fatalf("seed UpsertEmployeeLocation: %v", err)
	}

	expiry := now.Add(60 * time.Second)
	job1 := &models.Job{
		ID:                       "job-f02-race-1",
		OwnerID:                  ownerID,
		UserID:                   "cust-f02-1",
		ServiceID:                svcID,
		Status:                   models.JobStatusPendingDispatch,
		CurrentOfferedEmployeeID: empID,
		OfferExpiresAt:           &expiry,
		OfferedEmployeeIDs:       []string{empID},
		PaymentMethod:            "cod",
		Location:                 models.Location{Latitude: 30.0444, Longitude: 31.2357},
		CreatedAt:                now,
		UpdatedAt:                now,
	}
	job2 := &models.Job{
		ID:                       "job-f02-race-2",
		OwnerID:                  ownerID,
		UserID:                   "cust-f02-2",
		ServiceID:                svcID,
		Status:                   models.JobStatusPendingDispatch,
		CurrentOfferedEmployeeID: empID,
		OfferExpiresAt:           &expiry,
		OfferedEmployeeIDs:       []string{empID},
		PaymentMethod:            "cod",
		Location:                 models.Location{Latitude: 30.0444, Longitude: 31.2357},
		CreatedAt:                now,
		UpdatedAt:                now,
	}
	if err := s.CreateJob(ctx, job1); err != nil {
		t.Fatalf("Failed to create job1: %v", err)
	}
	if err := s.CreateJob(ctx, job2); err != nil {
		t.Fatalf("Failed to create job2: %v", err)
	}

	tokenEmp, _ := testGenerateToken(empID, "employee", ownerID, "emp@test.com")

	// Set up concurrency synchronization using hook
	inHookCh := make(chan struct{})
	releaseHookCh := make(chan struct{})
	u.acceptJobOfferBeforeCommitHook = func(hookCtx context.Context, jobID string) {
		if jobID == "job-f02-race-1" {
			close(inHookCh)
			<-releaseHookCh
		}
	}

	var code1, code2 int
	var body1, body2 string
	var wg sync.WaitGroup
	wg.Add(2)

	// Goroutine 1: accepts job1, pauses in hook after checking existingJobs
	go func() {
		defer wg.Done()
		req1 := httptest.NewRequest("POST", "/users/employee/jobs/accept?job_id=job-f02-race-1", nil)
		req1.SetPathValue("id", "job-f02-race-1")
		req1.Header.Set("Authorization", "Bearer "+tokenEmp)
		rec1 := httptest.NewRecorder()
		u.AcceptJobOffer(rec1, req1)
		code1 = rec1.Code
		body1 = rec1.Body.String()
	}()

	// Wait until Goroutine 1 has passed existingJobs check and is inside hook
	<-inHookCh

	// Goroutine 2: accepts job2 while Goroutine 1 is paused
	go func() {
		defer wg.Done()
		req2 := httptest.NewRequest("POST", "/users/employee/jobs/accept?job_id=job-f02-race-2", nil)
		req2.SetPathValue("id", "job-f02-race-2")
		req2.Header.Set("Authorization", "Bearer "+tokenEmp)
		rec2 := httptest.NewRecorder()
		u.AcceptJobOffer(rec2, req2)
		code2 = rec2.Code
		body2 = rec2.Body.String()

		// Release Goroutine 1 once Goroutine 2 has completed
		close(releaseHookCh)
	}()

	wg.Wait()

	t.Logf("Accept results: job1=%d, job2=%d", code1, code2)

	// In pre-fix code, BOTH succeed with 200 OK -> double accept race!
	// In post-fix code, exactly ONE succeeds (200 OK), and the other gets 409 Conflict (courier_busy)
	successCount := 0
	conflictCount := 0
	for _, code := range []int{code1, code2} {
		if code == http.StatusOK {
			successCount++
		} else if code == http.StatusConflict {
			conflictCount++
		}
	}

	if successCount == 2 {
		t.Fatalf("F-02 Repro confirmed: BOTH concurrent accepts succeeded (200 OK). Courier accepted two jobs simultaneously! job1: %d (%s), job2: %d (%s)", code1, body1, code2, body2)
	}

	if successCount != 1 || conflictCount != 1 {
		t.Fatalf("Expected exactly 1 success (200) and 1 conflict (409), got codes %d and %d. Bodies: %s, %s", code1, code2, body1, body2)
	}
}

// ---------------------------------------------------------------------------
// 9. F-05: Escrow Lock Failure Cancels Job and Stops Cascade
// ---------------------------------------------------------------------------

func TestCascade_EscrowLockFailureCancelsJob_F05(t *testing.T) {
	u, s, _, cleanup := setupDispatchTestHarness(t)
	if u == nil {
		return
	}
	defer cleanup()

	ctx := context.Background()
	ownerID := "tenant-f05-escrow"
	// ADR-0024: open subscription so TrackJob passes the closed-tenant gate.
	if err := s.UpsertSubscription(ctx, &models.Subscription{TenantID: ownerID, Tier: models.PlanPaid, ExpiresAt: time.Now().UTC().Add(24 * time.Hour)}); err != nil {
		t.Fatalf("seed UpsertSubscription: %v", err)
	}
	custID := "cust-f05-escrow"
	emp1 := "emp-under-tenant-f05-escrow-1"
	emp2 := "emp-under-tenant-f05-escrow-2"
	svcID := "svc-f05-escrow"

	mustCreateService(t, s, ctx, &models.Service{
		ID:               svcID,
		TenantID:         ownerID,
		Name:             "Delivery F05",
		Category:         "delivery",
		TenantBasePrice:  30.0,
		TenantPricePerKM: 2.0,
		Latitude:         30.0444,
		Longitude:        31.2357,
	})

	now := time.Now().UTC()
	if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID:   ownerID,
		EmployeeID: emp1,
		Latitude:   30.0444,
		Longitude:  31.2357,
		UpdatedAt:  now,
	}); err != nil {
		t.Fatalf("seed UpsertEmployeeLocation: %v", err)
	}
	if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID:   ownerID,
		EmployeeID: emp2,
		Latitude:   30.0450,
		Longitude:  31.2360,
		UpdatedAt:  now,
	}); err != nil {
		t.Fatalf("seed UpsertEmployeeLocation: %v", err)
	}

	// Ensure wallet has 0 withdrawable balance
	if _, err := s.GetOrCreateWallet(ctx, ownerID); err != nil {
		t.Fatalf("seed GetOrCreateWallet: %v", err)
	}

	expiry := now.Add(60 * time.Second)
	job := &models.Job{
		ID:                       "job-f05-escrow-test",
		OwnerID:                  ownerID,
		UserID:                   custID,
		ServiceID:                svcID,
		Status:                   models.JobStatusPendingDispatch,
		CurrentOfferedEmployeeID: emp1,
		OfferExpiresAt:           &expiry,
		OfferedEmployeeIDs:       []string{emp1},
		PaymentMethod:            "wallet", // requires escrow locking
		Location:                 models.Location{Latitude: 30.0444, Longitude: 31.2357},
		CreatedAt:                now,
		UpdatedAt:                now,
	}
	if err := s.CreateJob(ctx, job); err != nil {
		t.Fatalf("Failed to create job: %v", err)
	}

	tokenEmp1, _ := testGenerateToken(emp1, "employee", ownerID, "emp1@test.com")

	// Emp1 tries to accept the job offer -> escrow lock must fail because owner has 0 funds
	req := httptest.NewRequest("POST", "/users/employee/jobs/accept?job_id=job-f05-escrow-test", nil)
	req.SetPathValue("id", "job-f05-escrow-test")
	req.Header.Set("Authorization", "Bearer "+tokenEmp1)
	rec := httptest.NewRecorder()
	u.AcceptJobOffer(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("Expected 400 Bad Request for escrow lock failure, got %d. Body: %s", rec.Code, rec.Body.String())
	}

	// Verify job is immediately cancelled with cancellation_reason = "owner_escrow_lock_failed"
	updatedJob := s.GetJob(ctx, "job-f05-escrow-test")
	if updatedJob == nil {
		t.Fatalf("Job not found after accept attempt")
	}
	if updatedJob.Status != models.JobStatusCancelled {
		t.Errorf("Expected job status cancelled, got %q", updatedJob.Status)
	}
	if updatedJob.CancellationReason != "owner_escrow_lock_failed" {
		t.Errorf("Expected cancellation_reason 'owner_escrow_lock_failed', got %q", updatedJob.CancellationReason)
	}
	if updatedJob.CurrentOfferedEmployeeID != "" {
		t.Errorf("Expected current_offered_employee_id to be cleared, got %q", updatedJob.CurrentOfferedEmployeeID)
	}

	// Verify courier lock was released
	empLoc, _ := s.GetEmployeeLocation(ctx, ownerID, emp1)
	if empLoc != nil && empLoc.ActiveJobID != "" {
		t.Errorf("Expected emp1 active_job_id to be released, got %q", empLoc.ActiveJobID)
	}
}

// ---------------------------------------------------------------------------
// 10. F-06: Missing Body Size Limits on Offer Actions
// ---------------------------------------------------------------------------

func TestCascade_OfferActions_OversizedBodyRejected_F06(t *testing.T) {
	u, _, _, cleanup := setupDispatchTestHarness(t)
	if u == nil {
		return
	}
	defer cleanup()

	oversizedBody := strings.Repeat(" ", 2*1024*1024)

	t.Run("AcceptJobOffer with oversized body is handled with LimitReader", func(t *testing.T) {
		req := httptest.NewRequest("POST", "/users/employee/jobs/accept?job_id=non-existent", strings.NewReader(oversizedBody))
		req.SetPathValue("id", "non-existent")
		rec := httptest.NewRecorder()
		u.AcceptJobOffer(rec, req)

		if rec.Code != http.StatusUnauthorized {
			t.Errorf("expected 401 Unauthorized for missing token after reading limited body, got %d", rec.Code)
		}
	})

	t.Run("DeclineJobOffer with oversized body is handled with LimitReader", func(t *testing.T) {
		req := httptest.NewRequest("POST", "/users/employee/jobs/decline?job_id=non-existent", strings.NewReader(oversizedBody))
		req.SetPathValue("id", "non-existent")
		rec := httptest.NewRecorder()
		u.DeclineJobOffer(rec, req)

		if rec.Code != http.StatusUnauthorized {
			t.Errorf("expected 401 Unauthorized for missing token after reading limited body, got %d", rec.Code)
		}
	})
}
