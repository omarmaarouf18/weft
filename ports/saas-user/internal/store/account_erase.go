package store

import (
	"context"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/omarmaarouf18/weft/ports/saas-user/internal/models"
)

// Codes of the things that stop an account from being deleted. The app maps
// them to a localized text, so they are part of the API contract.
const (
	AccountBlockerOpenJobs      = "open_jobs"
	AccountBlockerWalletBalance = "wallet_balance"
	AccountBlockerPendingPayout = "pending_payout"
)

// AccountBlocker is one reason an account cannot be deleted yet.
type AccountBlocker struct {
	Code  string `json:"code"`
	Count int64  `json:"count"`
}

// closedJobStatuses are the statuses a job never leaves. Anything else is
// still being carried out or still has money to settle.
var closedJobStatuses = []models.JobStatus{
	models.JobStatusCompleted,
	models.JobStatusCancelled,
	models.JobStatusUnavailable,
}

func jobPartyFilter(userIDs []string) bson.M {
	in := bson.M{"$in": userIDs}
	return bson.M{"$or": []bson.M{{"user_id": in}, {"owner_id": in}, {"employee_id": in}}}
}

// AccountDeletionBlockers returns what stops the accounts from being deleted:
// open jobs they are a party to, money in their wallet, payouts not settled.
func (s *MongoDB) AccountDeletionBlockers(ctx context.Context, userIDs []string) ([]AccountBlocker, error) {
	openJobs := jobPartyFilter(userIDs)
	openJobs["status"] = bson.M{"$nin": closedJobStatuses}

	checks := []struct {
		code   string
		coll   *mongo.Collection
		filter bson.M
	}{
		{AccountBlockerOpenJobs, s.jobs, openJobs},
		{AccountBlockerWalletBalance, s.wallets, bson.M{
			"tenant_id": bson.M{"$in": userIDs},
			// Half a piaster: below it is float rounding, not money.
			"$or": []bson.M{
				{"total_balance": bson.M{"$gte": 0.005}},
				{"escrow_balance": bson.M{"$gte": 0.005}},
				{"withdrawable_balance": bson.M{"$gte": 0.005}},
			},
		}},
		{AccountBlockerPendingPayout, s.payoutRequests, bson.M{
			"tenant_id": bson.M{"$in": userIDs},
			"status":    bson.M{"$in": []models.PayoutStatus{models.PayoutStatusRequested, models.PayoutStatusApproved}},
		}},
	}

	blockers := []AccountBlocker{}
	for _, c := range checks {
		n, err := c.coll.CountDocuments(ctx, c.filter)
		if err != nil {
			return nil, fmt.Errorf("account deletion blockers: %s: %w", c.code, err)
		}
		if n > 0 {
			blockers = append(blockers, AccountBlocker{Code: c.code, Count: n})
		}
	}
	return blockers, nil
}

// SetAccountsClosed takes the services of the accounts off the market while
// their deletion is pending, and their couriers off the map, or puts the
// services back. A courier who comes back reports a new position.
func (s *MongoDB) SetAccountsClosed(ctx context.Context, userIDs []string, closed bool) error {
	in := bson.M{"$in": userIDs}
	update := bson.M{"$unset": bson.M{"owner_closed": ""}}
	if closed {
		update = bson.M{"$set": bson.M{"owner_closed": true}}
	}
	if _, err := s.services.UpdateMany(ctx, bson.M{"tenant_id": in}, update); err != nil {
		return fmt.Errorf("set services closed=%t: %w", closed, err)
	}
	if !closed {
		return nil
	}
	if _, err := s.employeeLocations.DeleteMany(ctx, bson.M{"$or": []bson.M{{"employee_id": in}, {"tenant_id": in}}}); err != nil {
		return fmt.Errorf("remove courier locations: %w", err)
	}
	return nil
}

// GetServicesByTenants returns every service of the tenants, hidden included.
func (s *MongoDB) GetServicesByTenants(ctx context.Context, tenantIDs []string) ([]models.Service, error) {
	cur, err := s.services.Find(ctx, bson.M{"tenant_id": bson.M{"$in": tenantIDs}})
	if err != nil {
		return nil, fmt.Errorf("services by tenants: %w", err)
	}
	var out []models.Service
	if err := cur.All(ctx, &out); err != nil {
		return nil, fmt.Errorf("services by tenants: decode: %w", err)
	}
	return out, nil
}

// EraseAccountData removes the personal data of deleted accounts. Jobs, the
// ledger, wallets, subscriptions and payouts stay as business records, with
// nothing left in them that names or locates the person: they only carry the
// random account ID, whose user record auth-service deletes.
//
// Every step can be repeated, so a failed erase is retried as a whole. The
// caller must have checked AccountDeletionBlockers: open jobs lose the address
// their courier needs.
func (s *MongoDB) EraseAccountData(ctx context.Context, userIDs []string) error {
	in := bson.M{"$in": userIDs}

	// What the customer typed about themselves and about the recipient. The
	// pin is kept to about 1 km: enough for the owner's records, not a home.
	coarse := func(field string) bson.M {
		return bson.M{"$cond": bson.A{
			bson.M{"$isNumber": "$" + field},
			bson.M{"$round": bson.A{"$" + field, 2}},
			0.0,
		}}
	}
	customerErase := bson.A{
		bson.M{"$set": bson.M{
			"location.latitude":     coarse("location.latitude"),
			"location.longitude":    coarse("location.longitude"),
			"destination.latitude":  coarse("destination.latitude"),
			"destination.longitude": coarse("destination.longitude"),
		}},
		bson.M{"$unset": bson.A{
			"customer_name", "recipient", "package_details.notes",
			"location.address", "location.building", "location.floor", "location.apartment", "location.address_note",
			"destination.address", "destination.building", "destination.floor", "destination.apartment", "destination.address_note",
			"waypoints", "current_location",
		}},
	}
	// Where the courier was.
	courierErase := bson.M{"$unset": bson.M{
		"assigned_employee_location": "", "current_location": "", "waypoints": "", "cancellation_request_reason": "",
	}}

	steps := []struct {
		name string
		run  func() error
	}{
		{"customer jobs", func() error {
			_, err := s.jobs.UpdateMany(ctx, bson.M{"user_id": in}, customerErase)
			return err
		}},
		{"courier jobs", func() error {
			_, err := s.jobs.UpdateMany(ctx, bson.M{"employee_id": in}, courierErase)
			return err
		}},
		{"employee locations", func() error {
			_, err := s.employeeLocations.DeleteMany(ctx, bson.M{"$or": []bson.M{{"employee_id": in}, {"tenant_id": in}}})
			return err
		}},
		{"ratings received", func() error {
			_, err := s.ratings.DeleteMany(ctx, bson.M{"rated_user": in})
			return err
		}},
		{"ratings given", func() error {
			// The stars belong to the rated party's average.
			_, err := s.ratings.UpdateMany(ctx, bson.M{"rated_by": in}, bson.M{"$unset": bson.M{"comment": ""}})
			return err
		}},
		{"payout accounts", func() error {
			_, err := s.payoutRequests.UpdateMany(ctx, bson.M{"tenant_id": in}, bson.M{"$unset": bson.M{"account_details": ""}})
			return err
		}},
		{"services", func() error {
			_, err := s.services.DeleteMany(ctx, bson.M{"tenant_id": in})
			return err
		}},
	}
	for _, st := range steps {
		if err := st.run(); err != nil {
			return fmt.Errorf("erase account data: %s: %w", st.name, err)
		}
	}
	return nil
}
