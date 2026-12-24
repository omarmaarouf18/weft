package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/ports/saas-user/internal/models"
)

func callJSON(h http.HandlerFunc, method, path, tok string, body any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	r := httptest.NewRequest(method, path, bytes.NewReader(b))
	if tok != "" {
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

// bookTransport books a transport job without a courier (auto dispatch).
// The fare of the service is 100 for any trip.
func bookTransport(t *testing.T, e *payCODEnv, u *UserService, method string, price *float64) *httptest.ResponseRecorder {
	t.Helper()
	if e.s.GetServiceByID(context.Background(), "tr") == nil {
		mustCreateService(t, e.s, context.Background(), &models.Service{ID: "tr", TenantID: payCODOwner, Name: "T", Category: "transport",
			TenantBasePrice: 100, TenantPricePerKM: 0, Latitude: 30.0444, Longitude: 31.2357})
	}
	body := map[string]any{
		"user_token": e.custTok, "service_id": "tr", "payment_method": method,
		"location":    models.Location{Latitude: 30.0444, Longitude: 31.2357},
		"destination": models.Location{Latitude: 30.05, Longitude: 31.24},
	}
	if price != nil {
		body["proposed_price"] = *price
	}
	return callJSON(u.TrackJob, http.MethodPost, "/users/jobs/track", "", body)
}

// The auto-dispatch booking applies the same price bounds as the direct one.
func TestAutoDispatchBooking_ChecksProposedPrice(t *testing.T) {
	e := setupPayCOD(t)
	for _, tc := range []struct {
		price float64
		want  int
	}{
		{-1000000, http.StatusBadRequest},
		{0, http.StatusBadRequest},
		{0.01, http.StatusBadRequest},
		{49.99, http.StatusBadRequest},
		{150.01, http.StatusBadRequest},
		{1e308, http.StatusBadRequest},
		{50, http.StatusCreated},
		{150, http.StatusCreated},
	} {
		for _, method := range []string{"cod", "wallet"} {
			if rec := bookTransport(t, e, e.service(true), method, &tc.price); rec.Code != tc.want {
				t.Errorf("proposed_price %v (%s): got %d, want %d: %s", tc.price, method, rec.Code, tc.want, rec.Body)
			}
		}
	}
	if rec := bookTransport(t, e, e.service(true), "cod", nil); rec.Code != http.StatusCreated {
		t.Errorf("booking without a proposal: got %d: %s", rec.Code, rec.Body)
	}
}

// A job that already carries a negative proposal cannot be agreed, and no
// money moves.
func TestRespondPrice_RefusesStoredInvalidProposal(t *testing.T) {
	e := setupPayCOD(t)
	u := e.service(true)
	ctx := context.Background()
	ok := 100.0
	if rec := bookTransport(t, e, u, "wallet", &ok); rec.Code != http.StatusCreated { // also creates the service
		t.Fatalf("setup booking: %d %s", rec.Code, rec.Body)
	}
	emp, _ := testGenerateToken(payCODCourier, "employee", payCODOwner, "e@paycod.test")
	for id, price := range map[string]float64{"neg": -1000000, "zero": 0} {
		if err := e.s.CreateJob(ctx, &models.Job{ID: id, OwnerID: payCODOwner, EmployeeID: payCODCourier, UserID: "paycod-cust", ServiceID: "tr",
			Status: models.JobStatusAwaitingPriceResponse, PaymentMethod: "wallet", SuggestedPrice: 100, ProposedPrice: &price, ProposedBy: "customer",
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		rec := callJSON(u.RespondPrice, http.MethodPost, "/users/jobs/respond-price", emp, map[string]string{"job_id": id, "decision": "accept"})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_proposed_price") {
			t.Errorf("%s: accept = %d %s, want 400 invalid_proposed_price", id, rec.Code, rec.Body)
		}
		if got := e.s.GetJob(ctx, id).Status; got != models.JobStatusAwaitingPriceResponse {
			t.Errorf("%s: job status = %s, want unchanged", id, got)
		}
	}
	w, err := e.s.GetOrCreateWallet(ctx, payCODOwner)
	if err != nil {
		t.Fatal(err)
	}
	if w.WithdrawableBalance != 0 || w.EscrowBalance != 0 || w.TotalBalance != 0 {
		t.Errorf("wallet moved: %+v", w)
	}
}

// Customers may name any tenant: they get rough positions and nothing that
// identifies a courier. The tenant itself keeps the exact view.
func TestAvailableEmployees_CustomerViewIsCoarse(t *testing.T) {
	e := setupPayCOD(t)
	u := e.service(false)
	ctx := context.Background()
	if err := e.s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{TenantID: payCODOwner, EmployeeID: payCODCourier,
		Latitude: 30.04443, Longitude: 31.23571, UpdatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if ok, err := e.s.TryAcquireCourierLock(ctx, payCODOwner, payCODCourier, "job-secret"); err != nil || !ok {
		t.Fatalf("setup lock: %v %v", ok, err)
	}
	list := func(tok string) (models.EmployeeLocation, string) {
		rec := callJSON(u.GetAvailableEmployees, http.MethodGet, "/users/employees/available?tenant_id="+payCODOwner, tok, nil)
		var out struct {
			Count     int                       `json:"count"`
			Employees []models.EmployeeLocation `json:"employees"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK || out.Count != 1 || len(out.Employees) != 1 {
			t.Fatalf("got %d %s", rec.Code, rec.Body)
		}
		return out.Employees[0], rec.Body.String()
	}
	for _, role := range []string{"user", "customer"} {
		stranger, _ := testGenerateToken("stranger", role, "", "s@x.test")
		got, raw := list(stranger)
		if got.Latitude != 30.04 || got.Longitude != 31.24 {
			t.Errorf("%s: position = %v,%v, want 30.04,31.24", role, got.Latitude, got.Longitude)
		}
		if got.UpdatedAt.Second() != 0 || strings.Contains(raw, payCODCourier) || strings.Contains(raw, "job-secret") {
			t.Errorf("%s: response identifies the courier: %s", role, raw)
		}
	}
	got, _ := list(e.ownerTok)
	if got.EmployeeID != payCODCourier || got.Latitude != 30.04443 || got.ActiveJobID != "job-secret" {
		t.Errorf("owner view changed: %+v", got)
	}
}
