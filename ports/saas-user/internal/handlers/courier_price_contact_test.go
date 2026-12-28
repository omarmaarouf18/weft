package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/ports/saas-user/internal/models"
)

const (
	courierContactPhone = "+201011112222"
	courierContactEmp   = "courier-contact-emp"
)

func courierContactAuth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch id := r.URL.Query().Get("id"); id {
	case "cust-name-owner":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": id, "role": "owner", "kyc_status": "approved", "is_active": true, "tenant_id": id,
		})
	case courierContactEmp:
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": id, "role": "employee", "is_active": true, "tenant_id": "cust-name-owner",
		})
	case "cust-name-customer":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": id, "role": "customer", "display_name": "Samir El-Masry", "phone": courierContactPhone, "is_active": true,
		})
	default:
		http.NotFound(w, r)
	}
}

// The jobs list as the courier's app reads it.
func courierJobs(t *testing.T, u *UserService, token string) []models.EmployeeJobResponse {
	t.Helper()
	req := httptest.NewRequest("GET", "/users/jobs/get", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	u.GetJob(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("courier jobs: %d %s", rec.Code, rec.Body.String())
	}
	var jobs []models.EmployeeJobResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &jobs); err != nil {
		t.Fatalf("decode courier jobs: %v", err)
	}
	return jobs
}

// Issue #34 F1/F2/B2: a cash delivery offer carries its fare and trip, and
// the customer's name and phone only once the courier accepted.
func TestCourierSeesFareOnOfferAndContactAfterAccepting(t *testing.T) {
	u, s, ownerID, _, _, customerToken := setupCustomerNameTest(t, courierContactAuth)
	ctx := context.Background()
	if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID: ownerID, EmployeeID: courierContactEmp,
		Latitude: 30.0445, Longitude: 31.2358, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed courier location: %v", err)
	}
	courierToken, _ := testGenerateToken(courierContactEmp, "employee", ownerID, "c@example.com")

	body, _ := json.Marshal(map[string]any{
		"service_id":     "cust-name-service",
		"user_id":        customerToken,
		"payment_method": "cod",
		"location":       models.Location{Latitude: 30.0444, Longitude: 31.2357, Address: "1 Tahrir Square"},
		"destination":    models.Location{Latitude: 30.0900, Longitude: 31.2900, Address: "5 Ramses St"},
	})
	rec := httptest.NewRecorder()
	u.TrackJob(rec, httptest.NewRequest("POST", "/users/jobs/track", bytes.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("book: %d %s", rec.Code, rec.Body.String())
	}

	svc := s.GetServiceByID(ctx, "cust-name-service")
	want := u.priceTrip(ctx, svc, models.Location{Latitude: 30.0444, Longitude: 31.2357}, models.Location{Latitude: 30.0900, Longitude: 31.2900})

	jobs := courierJobs(t, u, courierToken)
	if len(jobs) != 1 || jobs[0].Status != models.JobStatusPendingDispatch {
		t.Fatalf("want one offer, got %+v", jobs)
	}
	offer := jobs[0]
	if offer.TripPrice != want.Price || want.Price <= 20 {
		t.Errorf("offer trip_price = %v, want %v", offer.TripPrice, want.Price)
	}
	if offer.DistanceKM == nil || *offer.DistanceKM != want.DistanceKM || offer.DurationMin == nil {
		t.Errorf("offer trip = %v km / %v min, want %v km", offer.DistanceKM, offer.DurationMin, want.DistanceKM)
	}
	if offer.SuggestedPrice != 0 {
		t.Errorf("a delivery has no negotiable suggested_price, got %v", offer.SuggestedPrice)
	}
	if offer.Recipient != nil {
		t.Errorf("customer contact leaked on an unanswered offer: %+v", offer.Recipient)
	}

	body, _ = json.Marshal(map[string]any{"job_id": offer.ID})
	req := httptest.NewRequest("POST", "/users/employee/jobs/accept", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+courierToken)
	rec = httptest.NewRecorder()
	u.AcceptJobOffer(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("accept: %d %s", rec.Code, rec.Body.String())
	}

	active := courierJobs(t, u, courierToken)[0]
	if active.Status != models.JobStatusActive || active.TripPrice != want.Price {
		t.Errorf("active job: status %q trip_price %v, want active %v", active.Status, active.TripPrice, want.Price)
	}
	if active.Recipient == nil || active.Recipient.Name != "Samir El-Masry" || active.Recipient.Phone != courierContactPhone {
		t.Errorf("active job contact = %+v, want the customer", active.Recipient)
	}
	if stored := s.GetJob(ctx, offer.ID); stored.Recipient != nil {
		t.Errorf("the fallback must not be stored: %+v", stored.Recipient)
	}
}

func TestEmployeeJobDTOContactWindow(t *testing.T) {
	u, _, _, _, customerID, _ := setupCustomerNameTest(t, courierContactAuth)
	booked := &models.JobRecipient{Name: "Mona"}
	cases := []struct {
		name      string
		status    models.JobStatus
		requester string
		recipient *models.JobRecipient
		wantName  string
		wantPhone string
	}{
		{"active, no recipient", models.JobStatusActive, "emp", nil, "Samir El-Masry", courierContactPhone},
		{"active, notes only", models.JobStatusActive, "emp", &models.JobRecipient{Notes: "ring twice"}, "Samir El-Masry", courierContactPhone},
		{"active, named recipient without phone", models.JobStatusActive, "emp", booked, "Mona", ""},
		{"active, another courier", models.JobStatusActive, "other", nil, "", ""},
		{"awaiting price", models.JobStatusAwaitingPriceResponse, "emp", nil, "", ""},
		{"completed", models.JobStatusCompleted, "emp", nil, "", ""},
		{"cancelled", models.JobStatusCancelled, "emp", nil, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dto := u.employeeJobDTO(context.Background(), &models.Job{
				ID: "j", Status: tc.status, EmployeeID: "emp", UserID: customerID, Recipient: tc.recipient,
			}, tc.requester)
			var got models.JobRecipient
			if dto.Recipient != nil {
				got = *dto.Recipient
			}
			if got.Name != tc.wantName || got.Phone != tc.wantPhone {
				t.Errorf("contact = %+v, want %q %q", got, tc.wantName, tc.wantPhone)
			}
			if tc.recipient != nil && got.Notes != tc.recipient.Notes {
				t.Errorf("notes lost: %+v", got)
			}
		})
	}
}
