package handlers

import (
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

func TestListServices_CoordinateBoundsValidation(t *testing.T) {
	mongoURI := os.Getenv("TEST_MONGO_URI")
	if mongoURI == "" {
		mongoURI = "mongodb://localhost:27017"
	}

	// NewMongoDB gets the short connect budget; seed writes and the rest of
	// the test use ctx, which does not inherit what setup used up (TST-02).
	connectCtx, connectCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer connectCancel()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	dbName := fmt.Sprintf("saas_platform_list_svc_%d", time.Now().UnixNano())
	s, err := store.Open(connectCtx, mongoURI, dbName)
	if err != nil {
		t.Skipf("Skipping ListServices test: MongoDB not available at %s (%v)", mongoURI, err)
		return
	}
	defer func() {
		_ = s.DropDatabase(context.Background())
		s.Close(context.Background())
	}()

	mr := newFakeRedis()
	defer mr.Close()
	rdb := mr
	defer rdb.Close()

	cfg := &config.Config{}
	u := legacyNew(s, cfg, rdb)

	for i := 1; i <= 3; i++ {
		mustCreateService(t, s, ctx, &models.Service{
			ID:               fmt.Sprintf("test-list-svc-%d", i),
			TenantID:         "test-owner-list",
			Name:             fmt.Sprintf("Test Service %d", i),
			Category:         "delivery",
			TenantBasePrice:  10.0 * float64(i),
			TenantPricePerKM: 1.0,
			Latitude:         30.0444,
			Longitude:        31.2357,
		})
	}

	// ADR-0024: the public listing excludes closed tenants, so the fixture
	// tenant needs an open subscription (paid, unexpired) for the
	// below-threshold subtests to observe the seeded services.
	if err := s.UpsertSubscription(ctx, &models.Subscription{
		ID:        "sub-test-owner-list",
		TenantID:  "test-owner-list",
		Tier:      models.PlanPaid,
		StartedAt: time.Now().UTC(),
		ExpiresAt: time.Now().UTC().Add(24 * time.Hour),
	}); err != nil {
		t.Fatalf("seed UpsertSubscription: %v", err)
	}

	// (a) Out-of-range lat (999) is rejected with 400 invalid_coordinates when near_by=true
	t.Run("Invalid Latitude Bounds (near_by=true)", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/users/services?near_by=true&lat=999.0&lon=31.2357", nil)
		rec := httptest.NewRecorder()
		u.ListServices(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("Expected 400 Bad Request for out-of-range lat, got %d: %s", rec.Code, rec.Body.String())
		}
		var resp map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("Failed to parse response JSON: %v", err)
		}
		if resp["error"] != "invalid_coordinates" {
			t.Errorf("Expected error 'invalid_coordinates', got %q", resp["error"])
		}
	})

	// (b) Out-of-range lon (999) is rejected with 400 invalid_coordinates
	t.Run("Invalid Longitude Bounds", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/users/services?lat=30.0444&lon=999.0", nil)
		rec := httptest.NewRecorder()
		u.ListServices(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("Expected 400 Bad Request for out-of-range lon, got %d: %s", rec.Code, rec.Body.String())
		}
		var resp map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("Failed to parse response JSON: %v", err)
		}
		if resp["error"] != "invalid_coordinates" {
			t.Errorf("Expected error 'invalid_coordinates', got %q", resp["error"])
		}
	})

	// (c) Valid coordinates still return results normally
	t.Run("Valid Coordinates (near_by=true)", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/users/services?near_by=true&lat=30.0444&lon=31.2357", nil)
		rec := httptest.NewRecorder()
		u.ListServices(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("Expected 200 OK for valid coordinates, got %d: %s", rec.Code, rec.Body.String())
		}
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("Failed to parse response JSON: %v", err)
		}
		if _, ok := resp["services"]; !ok {
			t.Errorf("Expected response to contain 'services' key")
		}
	})

	// (d) Omitting lat/lon (falling back to defaults) still works without triggering validation error
	t.Run("Omitted Coordinates Default Fallback", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/users/services", nil)
		rec := httptest.NewRecorder()
		u.ListServices(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("Expected 200 OK for default coordinates fallback, got %d: %s", rec.Code, rec.Body.String())
		}
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("Failed to parse response JSON: %v", err)
		}
		if _, ok := resp["services"]; !ok {
			t.Errorf("Expected response to contain 'services' key")
		}
	})

	// (e) Q22: Pagination limit and offset clamps and respects limits
	t.Run("Pagination Limit and Offset", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/users/services?limit=2&offset=0", nil)
		rec := httptest.NewRecorder()
		u.ListServices(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("Expected 200 OK for paginated ListServices, got %d: %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Count    int                       `json:"count"`
			Services []models.ServiceWithPrice `json:"services"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("Failed to parse response JSON: %v", err)
		}
		if resp.Count != 2 {
			t.Errorf("Expected exactly 2 services with limit=2, got %d", resp.Count)
		}
	})
}
