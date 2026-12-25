package store

import (
	"context"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/omarmaarouf18/weft/ports/saas-user/internal/models"
)

func TestAccountDeletionBlockers(t *testing.T) {
	s, cleanup := setupTestMongoDB(t)
	if s == nil {
		return
	}
	defer cleanup()
	ctx := context.Background()

	blockersOf := func(ids ...string) map[string]int64 {
		t.Helper()
		got, err := s.AccountDeletionBlockers(ctx, ids)
		if err != nil {
			t.Fatalf("AccountDeletionBlockers(%v): %v", ids, err)
		}
		m := map[string]int64{}
		for _, b := range got {
			m[b.Code] = b.Count
		}
		return m
	}

	// Every status that is not final blocks each party of the job.
	for _, tc := range []struct {
		status models.JobStatus
		blocks bool
	}{
		{models.JobStatusPending, true},
		{models.JobStatusPendingDispatch, true},
		{models.JobStatusAwaitingPriceResponse, true},
		{models.JobStatusActive, true},
		{models.JobStatusEscrowReconciliationRequired, true},
		{models.JobStatusCompleted, false},
		{models.JobStatusCancelled, false},
		{models.JobStatusUnavailable, false},
	} {
		p := string(tc.status)
		if err := s.CreateJob(ctx, &models.Job{ID: "job-" + p, UserID: "cust-" + p, OwnerID: "own-" + p, EmployeeID: "emp-" + p, Status: tc.status}); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"cust-" + p, "own-" + p, "emp-" + p} {
			if got := blockersOf(id)[AccountBlockerOpenJobs]; (got == 1) != tc.blocks {
				t.Errorf("status %s, party %s: open_jobs=%d, want blocking=%t", tc.status, id, got, tc.blocks)
			}
		}
	}

	if _, err := s.wallets.InsertMany(ctx, []any{
		models.Wallet{ID: "w1", TenantID: "rich", TotalBalance: 10, WithdrawableBalance: 10},
		models.Wallet{ID: "w2", TenantID: "zero"},
		models.Wallet{ID: "w3", TenantID: "rounding", TotalBalance: 0.0000001},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.payoutRequests.InsertMany(ctx, []any{
		models.PayoutRequest{ID: "p1", TenantID: "waiting", Status: models.PayoutStatusRequested},
		models.PayoutRequest{ID: "p2", TenantID: "zero", Status: models.PayoutStatusPaid},
	}); err != nil {
		t.Fatal(err)
	}
	if got := blockersOf("rich"); len(got) != 1 || got[AccountBlockerWalletBalance] != 1 {
		t.Errorf("rich: %v, want only wallet_balance", got)
	}
	if got := blockersOf("waiting"); len(got) != 1 || got[AccountBlockerPendingPayout] != 1 {
		t.Errorf("waiting: %v, want only pending_payout", got)
	}
	if got := blockersOf("zero", "rounding", "nobody"); len(got) != 0 {
		t.Errorf("settled accounts are blocked: %v", got)
	}
}

func TestEraseAccountData(t *testing.T) {
	s, cleanup := setupTestMongoDB(t)
	if s == nil {
		return
	}
	defer cleanup()
	ctx := context.Background()

	price := 75.0
	fullJob := func(id, customer, owner, employee string) *models.Job {
		loc := func(lat, lon float64) models.Location {
			return models.Location{Latitude: lat, Longitude: lon, Address: "12 Tahrir St", Building: "B", Floor: "3", Apartment: "9", AddressNote: "beside the kiosk"}
		}
		return &models.Job{
			ID: id, UserID: customer, OwnerID: owner, EmployeeID: employee, ServiceID: "svc-other",
			Status: models.JobStatusCompleted, PaymentMethod: "cod", AgreedPrice: &price, ActualCashAmount: &price,
			Location: loc(30.044419, 31.235712), Destination: loc(30.112233, 31.998877),
			CurrentLocation: &models.Location{Latitude: 30.1, Longitude: 31.2}, Waypoints: []models.Location{{Latitude: 30.1, Longitude: 31.2}},
			AssignedEmployeeLocation: &models.Location{Latitude: 30.2, Longitude: 31.3},
			Recipient:                &models.JobRecipient{Name: "Mona", Phone: "01012345678"},
			PackageDetails:           &models.PackageDetails{Size: "small", Notes: "gift for Mona"},
			CustomerName:             "Ahmed", CancellationRequestReason: "I was ill",
		}
	}
	for _, j := range []*models.Job{
		fullJob("j-cust", "gone-cust", "stay-owner", "stay-emp"),
		fullJob("j-emp", "stay-cust", "stay-owner", "gone-emp"),
		fullJob("j-other", "stay-cust", "stay-owner", "stay-emp"),
	} {
		if err := s.CreateJob(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	insert := func(coll string, docs ...any) {
		t.Helper()
		if _, err := s.db.Collection(coll).InsertMany(ctx, docs); err != nil {
			t.Fatalf("seed %s: %v", coll, err)
		}
	}
	insert("services",
		models.Service{ID: "svc-gone", TenantID: "gone-owner", Location: models.GeoJSONPoint{Type: "Point", Coordinates: []float64{31, 30}}},
		models.Service{ID: "svc-stay", TenantID: "stay-owner", Location: models.GeoJSONPoint{Type: "Point", Coordinates: []float64{31, 30}}})
	insert("employee_locations",
		models.EmployeeLocation{TenantID: "stay-owner", EmployeeID: "gone-emp", UpdatedAt: time.Now()},
		models.EmployeeLocation{TenantID: "stay-owner", EmployeeID: "stay-emp", UpdatedAt: time.Now()})
	insert("ratings",
		models.Rating{ID: "r-about", JobID: "a", RatedBy: "stay-cust", RatedUser: "gone-emp", Stars: 2, Comment: "late"},
		models.Rating{ID: "r-by", JobID: "b", RatedBy: "gone-cust", RatedUser: "stay-owner", Stars: 5, Comment: "I live nearby"})
	insert("payout_requests", models.PayoutRequest{ID: "p", TenantID: "gone-owner", Amount: 50, Status: models.PayoutStatusPaid, AccountDetails: "EG12 3456"})
	insert("transaction_ledger", models.TransactionLedger{ID: "tx", TenantID: "gone-owner", Amount: 50})

	// Twice: a retry after a partial failure must work the same.
	for i := 0; i < 2; i++ {
		if err := s.EraseAccountData(ctx, []string{"gone-cust", "gone-emp", "gone-owner"}); err != nil {
			t.Fatalf("EraseAccountData run %d: %v", i+1, err)
		}
	}

	j := s.GetJob(ctx, "j-cust")
	if j == nil {
		t.Fatal("the job itself must stay")
	}
	if j.CustomerName != "" || j.Recipient != nil || j.PackageDetails == nil || j.PackageDetails.Notes != "" || j.Waypoints != nil || j.CurrentLocation != nil {
		t.Errorf("customer data left on the job: %+v", j)
	}
	if want := (models.Location{Latitude: 30.04, Longitude: 31.24}); j.Location != want {
		t.Errorf("pickup = %+v, want %+v", j.Location, want)
	}
	if want := (models.Location{Latitude: 30.11, Longitude: 32}); j.Destination != want {
		t.Errorf("destination = %+v, want %+v", j.Destination, want)
	}
	if j.AgreedPrice == nil || *j.AgreedPrice != price || j.ActualCashAmount == nil || j.OwnerID != "stay-owner" || j.PackageDetails.Size != "small" {
		t.Errorf("business record damaged: %+v", j)
	}

	j = s.GetJob(ctx, "j-emp")
	if j.AssignedEmployeeLocation != nil || j.CurrentLocation != nil || j.Waypoints != nil || j.CancellationRequestReason != "" {
		t.Errorf("courier data left on the job: %+v", j)
	}
	if j.CustomerName != "Ahmed" || j.Recipient == nil || j.Location.Address == "" {
		t.Errorf("another customer's data was erased: %+v", j)
	}

	j = s.GetJob(ctx, "j-other")
	if j.CustomerName != "Ahmed" || j.Location.Latitude != 30.044419 || j.Waypoints == nil || j.AssignedEmployeeLocation == nil {
		t.Errorf("an unrelated job was changed: %+v", j)
	}

	count := func(coll string, filter bson.M, want int64) {
		t.Helper()
		n, err := s.db.Collection(coll).CountDocuments(ctx, filter)
		if err != nil || n != want {
			t.Errorf("%s %v: count=%d err=%v, want %d", coll, filter, n, err, want)
		}
	}
	count("services", bson.M{"tenant_id": "gone-owner"}, 0)
	count("services", bson.M{"tenant_id": "stay-owner"}, 1)
	count("employee_locations", bson.M{"employee_id": "gone-emp"}, 0)
	count("employee_locations", bson.M{"employee_id": "stay-emp"}, 1)
	count("ratings", bson.M{"_id": "r-about"}, 0)
	count("ratings", bson.M{"_id": "r-by", "stars": 5, "comment": bson.M{"$exists": false}}, 1)
	count("payout_requests", bson.M{"_id": "p", "amount": 50, "account_details": bson.M{"$exists": false}}, 1)
	count("transaction_ledger", bson.M{"_id": "tx"}, 1)
}

// A job from before the destination field must still decode after the erase.
func TestEraseAccountData_LegacyJobWithoutDestination(t *testing.T) {
	s, cleanup := setupTestMongoDB(t)
	if s == nil {
		return
	}
	defer cleanup()
	ctx := context.Background()
	if _, err := s.jobs.InsertOne(ctx, bson.M{"_id": "old", "user_id": "u", "status": "completed", "location": bson.M{"latitude": 30.123456, "longitude": 31}}); err != nil {
		t.Fatal(err)
	}
	if err := s.EraseAccountData(ctx, []string{"u"}); err != nil {
		t.Fatal(err)
	}
	j := s.GetJob(ctx, "old")
	if j == nil || j.Location.Latitude != 30.12 || j.Destination != (models.Location{}) {
		t.Errorf("legacy job after erase: %+v", j)
	}
}
