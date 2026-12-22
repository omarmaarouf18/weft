package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/ports/saas-user/internal/models"
)

// TestUpdateJobLocation_NoThrottleReservationBeforeAuth reproduces the
// ordering defect: the throttle reservation (the limiter slot reserving the
// per-job in-flight slot and consuming the minimum-interval budget) executed
// BEFORE requester authentication. Any unauthenticated caller who knows a job
// ID could continuously claim the reservation window, starving the assigned
// employee's legitimate updates with 429s and burning Redis EVAL capacity.
//
// Pre-fix expectation: an unauthenticated request touches the throttle script
// (evalCalls >= 1) before failing auth.
// Post-fix expectation: authentication happens first — zero EVALs on the
// unauthenticated path.
func TestUpdateJobLocation_NoThrottleReservationBeforeAuth(t *testing.T) {
	h, s, ctx := setupCODFeeHarness(t)
	if h == nil {
		return
	}

	ownerID := "owner-throttle-order"
	mustCreateService(t, s, ctx, &models.Service{
		ID: "svc-throttle", TenantID: ownerID, Name: "T", Category: "delivery",
		TenantBasePrice: 10, Latitude: 30.0444, Longitude: 31.2357,
	})
	jobID := "job-throttle-order"
	if err := s.CreateJob(ctx, &models.Job{
		ID: jobID, OwnerID: ownerID, UserID: "cust-throttle", ServiceID: "svc-throttle",
		EmployeeID: "emp-throttle", Status: models.JobStatusActive, PaymentMethod: "cod",
		Location:  models.Location{Latitude: 30.0444, Longitude: 31.2357},
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("create job: %v", err)
	}

	body, _ := json.Marshal(map[string]any{
		"job_id":       jobID,
		"requester_id": "not-a-valid-jwt",
		"latitude":     30.05,
		"longitude":    31.24,
	})
	req := httptest.NewRequest("POST", "/users/jobs/location/update", bytes.NewReader(body))
	w := httptest.NewRecorder()
	h.UpdateJobLocation(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for invalid token, got %d %s", w.Code, w.Body.String())
	}

	if got := h.limits.(*flushLimits).calls("loc:inflight:"); got != 0 {
		t.Fatalf("THROTTLE RESERVATION BEFORE AUTH: unauthenticated request touched the in-flight reservation %d time(s); authentication must precede the reservation", got)
	}
}
