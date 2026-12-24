package store

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/ports/saas-user/internal/models"
)

// Every wallet operation refuses an amount that would run it backwards,
// whatever its caller checked.
func TestWalletOperations_RefuseInvalidAmounts(t *testing.T) {
	s, cleanup := setupTestMongoDB(t)
	defer cleanup()
	ctx := context.Background()
	const tenant = "amount-guard"
	if err := s.Deposit(ctx, tenant, 100); err != nil {
		t.Fatal(err)
	}
	if err := s.LockEscrow(ctx, tenant, "j", 40); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateJob(ctx, &models.Job{ID: "j", OwnerID: tenant, Status: models.JobStatusActive, LockedEscrowAmount: 40, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	for _, amount := range []float64{-0.01, -1000000, math.NaN(), math.Inf(1), math.Inf(-1)} {
		for name, op := range map[string]func() error{
			"Deposit":                func() error { return s.Deposit(ctx, tenant, amount) },
			"LockEscrow":             func() error { return s.LockEscrow(ctx, tenant, "j", amount) },
			"UpdateJobLockedEscrow":  func() error { return s.UpdateJobLockedEscrow(ctx, "j", amount) },
			"ReleaseEscrowWithSplit": func() error { return s.ReleaseEscrowWithSplit(ctx, tenant, "j", amount) },
			"RefundEscrow":           func() error { return s.RefundEscrow(ctx, tenant, "j", amount) },
			"RollbackEscrow":         func() error { return s.RollbackEscrow(ctx, tenant, amount) },
		} {
			if err := op(); !errors.Is(err, ErrInvalidAmount) {
				t.Errorf("%s(%v) = %v, want ErrInvalidAmount", name, amount, err)
			}
		}
	}
	w := s.GetWallet(ctx, tenant)
	if w.WithdrawableBalance != 60 || w.EscrowBalance != 40 || w.TotalBalance != 100 {
		t.Errorf("wallet moved: %+v", w)
	}
	if j := s.GetJob(ctx, "j"); j.Status != models.JobStatusActive || j.LockedEscrowAmount != 40 {
		t.Errorf("job changed: %+v", j)
	}
}
