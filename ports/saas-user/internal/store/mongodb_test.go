package store

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/omarmaarouf18/weft/ports/saas-user/internal/models"
)

func setupTestMongoDB(t *testing.T) (*MongoDB, func()) {
	mongoURI := os.Getenv("TEST_MONGO_URI")
	if mongoURI == "" {
		mongoURI = "mongodb://localhost:27017"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	dbName := fmt.Sprintf("saas_user_store_test_%d", time.Now().UnixNano())
	s, err := Open(ctx, mongoURI, dbName)
	if err != nil {
		t.Skipf("Skipping MongoDB store tests: MongoDB unreachable at %s (%v)", mongoURI, err)
		return nil, nil
	}

	cleanup := func() {
		cleanupCtx, cCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cCancel()
		_ = s.DropDatabase(cleanupCtx)
		_ = s.Close(cleanupCtx)
	}

	return s, cleanup
}

func TestMongoDB_InvalidURI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	_, err := Open(ctx, "mongodb://127.0.0.1:59999", "testdb")
	if err == nil {
		t.Errorf("Expected error connecting to unreachable MongoDB URI, got nil")
	}
}

func TestMongoDB_ServiceOperations(t *testing.T) {
	s, cleanup := setupTestMongoDB(t)
	if s == nil {
		return
	}
	defer cleanup()

	ctx := context.Background()

	svc := &models.Service{
		ID:               "svc-1",
		TenantID:         "tenant-1",
		Name:             "House Cleaning",
		Category:         "cleaning",
		TenantBasePrice:  50.0,
		TenantPricePerKM: 2.0,
		Latitude:         37.7749,
		Longitude:        -122.4194,
		Location:         models.NewGeoJSONPoint(37.7749, -122.4194),
	}

	// 1. CreateService
	if err := s.CreateService(ctx, svc); err != nil {
		t.Fatalf("CreateService: %v", err)
	}

	// 2. GetServiceByID (returns *models.Service)
	got := s.GetServiceByID(ctx, "svc-1")
	if got == nil || got.Name != "House Cleaning" {
		t.Fatalf("GetServiceByID failed: %v", got)
	}

	// 3. ListServices (returns []models.ServiceWithPrice)
	svcs := s.ListServices(ctx, "distance", true, 37.7750, -122.4195, 10.0, 0, 0)
	if len(svcs) == 0 {
		t.Errorf("ListServices returned 0 items")
	}
}

func TestMongoDB_JobOperations(t *testing.T) {
	s, cleanup := setupTestMongoDB(t)
	if s == nil {
		return
	}
	defer cleanup()

	ctx := context.Background()

	job := &models.Job{
		ID:            "job-store-1",
		OwnerID:       "owner-1",
		EmployeeID:    "emp-1",
		UserID:        "user-1",
		ServiceID:     "svc-1",
		Status:        models.JobStatusPending,
		Location:      models.Location{Latitude: 37.7749, Longitude: -122.4194},
		PaymentMethod: "cod",
		CreatedAt:     time.Now(),
		UpdatedAt:     time.Now(),
	}

	// 1. CreateJob
	if err := s.CreateJob(ctx, job); err != nil {
		t.Fatalf("CreateJob failed: %v", err)
	}

	// 2. GetJob (returns *models.Job)
	gotJob := s.GetJob(ctx, "job-store-1")
	if gotJob == nil || gotJob.OwnerID != "owner-1" {
		t.Fatalf("GetJob failed: %v", gotJob)
	}

	// 3. GetJobsByEmployee
	empJobs, err := s.GetJobsByEmployee(ctx, "emp-1")
	if err != nil || len(empJobs) != 1 {
		t.Errorf("GetJobsByEmployee failed: len=%d, err=%v", len(empJobs), err)
	}

	// 4. UpdateJobStatus
	if err := s.UpdateJobStatus(ctx, "job-store-1", models.JobStatusActive); err != nil {
		t.Fatalf("UpdateJobStatus failed: %v", err)
	}
	activeJob := s.GetJob(ctx, "job-store-1")
	if activeJob.Status != models.JobStatusActive {
		t.Errorf("Expected status active, got %s", activeJob.Status)
	}

	// 5. UpdateJobLocation
	if err := s.UpdateJobLocation(ctx, "job-store-1", 37.7800, -122.4200); err != nil {
		t.Fatalf("UpdateJobLocation failed: %v", err)
	}

	// 6. CountJobsByOwner
	cnt, err := s.CountJobsByOwner(ctx, "owner-1")
	if err != nil || cnt != 1 {
		t.Errorf("CountJobsByOwner failed: cnt=%d, err=%v", cnt, err)
	}

	// 7. DeleteJob
	if err := s.DeleteJob(ctx, "job-store-1"); err != nil {
		t.Fatalf("DeleteJob failed: %v", err)
	}
}

func TestMongoDB_WalletAndEscrow(t *testing.T) {
	s, cleanup := setupTestMongoDB(t)
	if s == nil {
		return
	}
	defer cleanup()

	ctx := context.Background()
	tenantID := "tenant-wallet-1"

	// 1. GetOrCreateWallet
	w, err := s.GetOrCreateWallet(ctx, tenantID)
	if err != nil {
		t.Fatalf("GetOrCreateWallet failed: %v", err)
	}
	if w.TenantID != tenantID {
		t.Errorf("Unexpected tenant ID in wallet: %s", w.TenantID)
	}

	// 2. Deposit
	if err := s.Deposit(ctx, tenantID, 100.0); err != nil {
		t.Fatalf("Deposit failed: %v", err)
	}
	wUpdated := s.GetWallet(ctx, tenantID)
	if wUpdated.TotalBalance != 100.0 || wUpdated.WithdrawableBalance != 100.0 {
		t.Errorf("Unexpected wallet balance after deposit: %v", wUpdated)
	}

	// 3. LockEscrow
	if err := s.LockEscrow(ctx, tenantID, "job-escrow-1", 40.0); err != nil {
		t.Fatalf("LockEscrow failed: %v", err)
	}
	wLocked := s.GetWallet(ctx, tenantID)
	if wLocked.EscrowBalance != 40.0 || wLocked.WithdrawableBalance != 60.0 {
		t.Errorf("Unexpected balance after LockEscrow: %v", wLocked)
	}

	// Create active job with locked escrow for ReleaseEscrowWithSplit
	jobEscrow := &models.Job{
		ID:                 "job-escrow-1",
		OwnerID:            tenantID,
		Status:             models.JobStatusActive,
		LockedEscrowAmount: 40.0,
	}
	_ = s.CreateJob(ctx, jobEscrow)

	// 4. ReleaseEscrowWithSplit
	if err := s.ReleaseEscrowWithSplit(ctx, tenantID, "job-escrow-1", 40.0); err != nil {
		t.Fatalf("ReleaseEscrowWithSplit failed: %v", err)
	}

	// 5. GetLedger (returns []models.TransactionLedger)
	ledger := s.GetLedger(ctx, tenantID, 0, 0)
	if len(ledger) == 0 {
		t.Errorf("GetLedger returned 0 items")
	}
}

func TestMongoDB_SubscriptionsAndRatings(t *testing.T) {
	s, cleanup := setupTestMongoDB(t)
	if s == nil {
		return
	}
	defer cleanup()

	ctx := context.Background()

	// 1. Subscriptions
	sub := &models.Subscription{
		ID:        "sub-1",
		TenantID:  "tenant-sub-1",
		Tier:      models.PlanPaid,
		StartedAt: time.Now(),
		ExpiresAt: time.Now().Add(30 * 24 * time.Hour),
	}
	if err := s.UpsertSubscription(ctx, sub); err != nil {
		t.Fatalf("UpsertSubscription failed: %v", err)
	}

	gotSub := s.GetSubscription(ctx, "tenant-sub-1")
	if gotSub == nil || gotSub.Tier != models.PlanPaid {
		t.Errorf("GetSubscription failed: %v", gotSub)
	}

	// 2. Ratings
	rating := &models.Rating{
		ID:        "rate-1",
		JobID:     "job-rate-1",
		RatedBy:   "user-1",
		RatedUser: "owner-1",
		Stars:     5,
		Comment:   "Great job!",
		CreatedAt: time.Now(),
	}
	if err := s.CreateRating(ctx, rating); err != nil {
		t.Fatalf("CreateRating failed: %v", err)
	}

	gotRatings, err := s.GetRatingsForUser(ctx, "owner-1", 0, 0)
	if err != nil || len(gotRatings) != 1 {
		t.Errorf("GetRatingsForUser failed: len=%d, err=%v", len(gotRatings), err)
	}
}

func TestMongoDB_ReleaseEscrowFallbackCompensate(t *testing.T) {
	s, cleanup := setupTestMongoDB(t)
	if s == nil {
		return
	}
	defer cleanup()

	ctx := context.Background()
	tenantID := "tenant-fallback-1"
	jobID := "job-fallback-1"

	// Create wallet with $100 withdrawable balance
	_ = s.Deposit(ctx, tenantID, 100.0)
	// Lock $40 in escrow
	_ = s.LockEscrow(ctx, tenantID, jobID, 40.0)

	job := &models.Job{
		ID:                 jobID,
		OwnerID:            tenantID,
		Status:             models.JobStatusActive,
		LockedEscrowAmount: 40.0,
	}
	_ = s.CreateJob(ctx, job)

	// Inject failure hook before platform wallet update
	s.releaseEscrowBeforePlatformWalletHook = func(c context.Context) error {
		return fmt.Errorf("injected platform wallet update failure")
	}

	// Direct call to runTx in fallback mode
	// Call store method which triggers fallback
	err := s.ReleaseEscrowWithSplit(ctx, tenantID, jobID, 40.0)
	if err == nil {
		t.Fatalf("Expected error from injected failure hook, got nil")
	}

	// Verify job status and locked escrow were reverted
	revertedJob := s.GetJob(ctx, jobID)
	if revertedJob.Status != models.JobStatusActive {
		t.Errorf("Expected job status to be reverted to active, got %s", revertedJob.Status)
	}
	if revertedJob.LockedEscrowAmount != 40.0 {
		t.Errorf("Expected job locked escrow to be reverted to 40.0, got %.2f", revertedJob.LockedEscrowAmount)
	}

	// Verify tenant wallet balance was reverted
	revertedWallet := s.GetWallet(ctx, tenantID)
	if revertedWallet.EscrowBalance != 40.0 || revertedWallet.WithdrawableBalance != 60.0 {
		t.Errorf("Expected wallet balances to be reverted (escrow=40, withdrawable=60), got escrow=%.2f withdrawable=%.2f",
			revertedWallet.EscrowBalance, revertedWallet.WithdrawableBalance)
	}
}

func TestMongoDB_EmployeeLocationOperations(t *testing.T) {
	s, cleanup := setupTestMongoDB(t)
	if s == nil {
		return
	}
	defer cleanup()

	ctx := context.Background()
	tenantID := "tenant-loc-1"
	emp1 := "emp-1"
	emp2 := "emp-2"

	// 1. Employee with no location recorded yet returns nil, nil
	loc, err := s.GetEmployeeLocation(ctx, tenantID, emp1)
	if err != nil {
		t.Fatalf("unexpected error querying unrecorded employee location: %v", err)
	}
	if loc != nil {
		t.Fatalf("expected nil location for unrecorded employee, got %+v", loc)
	}

	// 2. Upsert fresh location for emp1
	now := time.Now().UTC()
	err = s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID:   tenantID,
		EmployeeID: emp1,
		Latitude:   37.7749,
		Longitude:  -122.4194,
		UpdatedAt:  now,
	})
	if err != nil {
		t.Fatalf("UpsertEmployeeLocation failed: %v", err)
	}

	// 3. Query emp1 location
	loc, err = s.GetEmployeeLocation(ctx, tenantID, emp1)
	if err != nil {
		t.Fatalf("GetEmployeeLocation failed: %v", err)
	}
	if loc == nil || loc.EmployeeID != emp1 || loc.Latitude != 37.7749 || loc.Longitude != -122.4194 {
		t.Fatalf("unexpected location data returned: %+v", loc)
	}

	// 4. Upsert stale location for emp2 (10 minutes ago)
	staleTime := now.Add(-10 * time.Minute)
	err = s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID:   tenantID,
		EmployeeID: emp2,
		Latitude:   37.7800,
		Longitude:  -122.4100,
		UpdatedAt:  staleTime,
	})
	if err != nil {
		t.Fatalf("UpsertEmployeeLocation failed for emp2: %v", err)
	}

	// 5. Query fresh locations with 5-minute freshness window
	freshLocs, err := s.GetFreshEmployeeLocations(ctx, tenantID, 5*time.Minute)
	if err != nil {
		t.Fatalf("GetFreshEmployeeLocations failed: %v", err)
	}
	if len(freshLocs) != 1 {
		t.Fatalf("expected exactly 1 fresh location (emp1), got %d: %+v", len(freshLocs), freshLocs)
	}
	if freshLocs[0].EmployeeID != emp1 {
		t.Errorf("expected fresh location for %s, got %s", emp1, freshLocs[0].EmployeeID)
	}

	// 6. Overwrite emp1 location with newer coordinates
	updatedNow := now.Add(1 * time.Minute)
	err = s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID:   tenantID,
		EmployeeID: emp1,
		Latitude:   37.7755,
		Longitude:  -122.4180,
		UpdatedAt:  updatedNow,
	})
	if err != nil {
		t.Fatalf("UpsertEmployeeLocation update failed: %v", err)
	}

	loc, err = s.GetEmployeeLocation(ctx, tenantID, emp1)
	if err != nil {
		t.Fatalf("GetEmployeeLocation failed: %v", err)
	}
	if loc.Latitude != 37.7755 || loc.Longitude != -122.4180 {
		t.Errorf("expected updated coords (37.7755, -122.4180), got (%f, %f)", loc.Latitude, loc.Longitude)
	}
}

func TestMongoDB_EnsureSeedData_OptIn(t *testing.T) {
	mongoURI := os.Getenv("TEST_MONGO_URI")
	if mongoURI == "" {
		mongoURI = "mongodb://localhost:27017"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. By default (SEED_DEMO_DATA unset or not "true"), no seed services are inserted.
	t.Setenv("SEED_DEMO_DATA", "")
	dbName1 := fmt.Sprintf("saas_user_store_noseed_%d", time.Now().UnixNano())
	s1, err := Open(ctx, mongoURI, dbName1)
	if err != nil {
		t.Skipf("Skipping test: MongoDB unreachable at %s (%v)", mongoURI, err)
		return
	}
	defer func() {
		_ = s1.DropDatabase(context.Background())
		s1.Close(context.Background())
	}()

	count1, err := s1.services.CountDocuments(ctx, bson.M{"tenant_id": "seed"})
	if err != nil {
		t.Fatalf("failed to count services: %v", err)
	}
	if count1 != 0 {
		t.Fatalf("expected 0 seed services when SEED_DEMO_DATA is unset, got %d", count1)
	}

	// 2. When SEED_DEMO_DATA="true", exactly 10 seed services are inserted.
	t.Setenv("SEED_DEMO_DATA", "true")
	dbName2 := fmt.Sprintf("saas_user_store_seed_%d", time.Now().UnixNano())
	s2, err := Open(ctx, mongoURI, dbName2)
	if err != nil {
		t.Skipf("Skipping test: MongoDB unreachable at %s (%v)", mongoURI, err)
		return
	}
	defer func() {
		_ = s2.DropDatabase(context.Background())
		s2.Close(context.Background())
	}()

	count2, err := s2.services.CountDocuments(ctx, bson.M{"tenant_id": "seed"})
	if err != nil {
		t.Fatalf("failed to count services: %v", err)
	}
	if count2 != 10 {
		t.Fatalf("expected 10 seed services when SEED_DEMO_DATA=true, got %d", count2)
	}

	// Also verify platform config was seeded in both cases
	cfg1 := s1.GetPlatformConfig(ctx)
	if cfg1 == nil || cfg1.ID != "global" {
		t.Errorf("expected platform config to exist in s1 without SEED_DEMO_DATA, got %+v", cfg1)
	}
	cfg2 := s2.GetPlatformConfig(ctx)
	if cfg2 == nil || cfg2.ID != "global" {
		t.Errorf("expected platform config to exist in s2 with SEED_DEMO_DATA, got %+v", cfg2)
	}
}

func TestMongoDB_AcceptJobOffer_PersistsRoadDistanceAndSingleWinner(t *testing.T) {
	s, cleanup := setupTestMongoDB(t)
	if s == nil {
		return
	}
	defer cleanup()

	ctx := context.Background()
	now := time.Now().UTC()
	exp := now.Add(60 * time.Second)
	jobID := "job-store-accept-distance-1"
	if err := s.CreateJob(ctx, &models.Job{
		ID:                       jobID,
		OwnerID:                  "owner-store-1",
		UserID:                   "cust-store-1",
		ServiceID:                "svc-store-1",
		Status:                   models.JobStatusPendingDispatch,
		PaymentMethod:            "cod",
		CurrentOfferedEmployeeID: "emp-1",
		OfferExpiresAt:           &exp,
		OfferedEmployeeIDs:       []string{"emp-1"},
		Location:                 models.Location{Latitude: 30.0444, Longitude: 31.2357},
		Destination:              models.Location{Latitude: 30.0600, Longitude: 31.2200},
		CreatedAt:                now,
		UpdatedAt:                now,
	}); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	empLoc := &models.Location{Latitude: 30.045, Longitude: 31.236}
	hist := models.JobStatusHistoryEntry{
		Status:    models.JobStatusActive,
		SubStatus: models.SubStatusHeadingToPickup,
		At:        now,
		ActorRole: models.ActorRoleEmployee,
		ActorID:   "emp-1",
	}

	// First accept wins and persists distance_km, duration_min, distance_source.
	if err := s.AcceptJobOffer(ctx, jobID, "emp-1", models.JobStatusActive, 12.4, 12.4, 25, models.DistanceSourceRoad, empLoc, 44.8, nil, 0, 7, hist); err != nil {
		t.Fatalf("first AcceptJobOffer failed: %v", err)
	}

	got := s.GetJob(ctx, jobID)
	if got == nil {
		t.Fatalf("GetJob returned nil")
	}
	if got.BookedDistance != 12.4 {
		t.Errorf("BookedDistance = %v, want 12.4", got.BookedDistance)
	}
	if got.DistanceKM == nil || *got.DistanceKM != 12.4 {
		t.Errorf("DistanceKM = %v, want 12.4", got.DistanceKM)
	}
	if got.DurationMin == nil || *got.DurationMin != 25 {
		t.Errorf("DurationMin = %v, want 25", got.DurationMin)
	}
	if got.DistanceSource != models.DistanceSourceRoad {
		t.Errorf("DistanceSource = %q, want %q", got.DistanceSource, models.DistanceSourceRoad)
	}

	// Second concurrent/duplicate accept loses with job_state_changed (ADR-0009 CAS unchanged).
	err := s.AcceptJobOffer(ctx, jobID, "emp-1", models.JobStatusActive, 99.0, 99.0, 99, models.DistanceSourceEstimate, empLoc, 99.0, nil, 0, 7, hist)
	if err == nil {
		t.Fatalf("expected second AcceptJobOffer to fail, got nil")
	}
	gotAfter := s.GetJob(ctx, jobID)
	if gotAfter.DistanceKM == nil || *gotAfter.DistanceKM != 12.4 || gotAfter.DistanceSource != models.DistanceSourceRoad {
		t.Errorf("second accept mutated job fields: %+v", gotAfter)
	}
}
