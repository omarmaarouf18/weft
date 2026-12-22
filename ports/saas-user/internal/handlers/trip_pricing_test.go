package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/ports/saas-user/internal/geo"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/models"
)

func TestPriceTrip_RoadAndFallback(t *testing.T) {
	from := models.Location{Latitude: 30.0444, Longitude: 31.2357}
	to := models.Location{Latitude: 30.0600, Longitude: 31.2200}
	svc := &models.Service{
		ID:               "svc-price-trip",
		Category:         "transport",
		TenantBasePrice:  25.0,
		TenantPricePerKM: 5.0,
	}

	t.Run("uses Routes API road distance and duration when available", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"routes": []map[string]any{
					{"distanceMeters": 12400, "duration": "1460s"},
				},
			})
		}))
		defer srv.Close()

		client := geo.NewClient(geo.Config{APIKey: "test-key", RoutesBaseURL: srv.URL})
		tp := priceTripWithGeo(context.Background(), client, svc, from, to)

		if tp.DistanceKM != 12.4 {
			t.Errorf("DistanceKM = %v, want 12.4", tp.DistanceKM)
		}
		if tp.DurationMin != 25 {
			t.Errorf("DurationMin = %d, want 25", tp.DurationMin)
		}
		if tp.DistanceSource != models.DistanceSourceRoad {
			t.Errorf("DistanceSource = %q, want %q", tp.DistanceSource, models.DistanceSourceRoad)
		}
		// 25 + 12.4 * 5 = 87.00; bounds [43.50, 130.50]
		if tp.Price != 87.0 {
			t.Errorf("Price = %v, want 87.0", tp.Price)
		}
		if tp.SuggestedPrice == nil || *tp.SuggestedPrice != 87.0 {
			t.Errorf("SuggestedPrice = %v, want 87.0", tp.SuggestedPrice)
		}
		if tp.MinPrice == nil || *tp.MinPrice != 43.5 || tp.MaxPrice == nil || *tp.MaxPrice != 130.5 {
			t.Errorf("bounds = [%v, %v], want [43.5, 130.5]", tp.MinPrice, tp.MaxPrice)
		}
	})

	// MAPS-NOKEY: without GOOGLE_MAPS_SERVER_KEY trips are priced exactly as
	// before ROAD-DISTANCE (plain straight-line distance, no 1.3x), so a
	// release without the key does not raise any fare.
	t.Run("prices on plain straight-line distance when no key is configured", func(t *testing.T) {
		straight := haversineKm(from.Latitude, from.Longitude, to.Latitude, to.Longitude)
		legacyPrice := math.Round((svc.TenantBasePrice+(straight*svc.TenantPricePerKM))*100) / 100
		for name, client := range map[string]*geo.Client{
			"empty key":  geo.NewClient(geo.Config{APIKey: ""}),
			"nil client": nil,
		} {
			t.Run(name, func(t *testing.T) {
				tp := priceTripWithGeo(context.Background(), client, svc, from, to)
				if tp.Price != legacyPrice {
					t.Errorf("Price = %v, want pre-ROAD-DISTANCE price %v", tp.Price, legacyPrice)
				}
				if tp.DistanceKM != straight {
					t.Errorf("DistanceKM = %v, want straight-line %v", tp.DistanceKM, straight)
				}
				if tp.DistanceSource != models.DistanceSourceEstimate {
					t.Errorf("DistanceSource = %q, want %q", tp.DistanceSource, models.DistanceSourceEstimate)
				}
				if tp.DurationMin != models.EstimateDurationMinutes(straight) {
					t.Errorf("DurationMin = %d, want %d", tp.DurationMin, models.EstimateDurationMinutes(straight))
				}
			})
		}
	})

	t.Run("falls back to straight-line x 1.3 on upstream error or timeout", func(t *testing.T) {
		straight := haversineKm(from.Latitude, from.Longitude, to.Latitude, to.Longitude)
		wantDist := roundDistanceKM(straight * fallbackRoadFactor)
		wantPrice := roundMoney(svc.TenantBasePrice + wantDist*svc.TenantPricePerKM)
		wantDur := models.EstimateDurationMinutes(wantDist)

		cases := []struct {
			name   string
			client *geo.Client
		}{
			{
				name: "upstream 500",
				client: func() *geo.Client {
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.WriteHeader(http.StatusInternalServerError)
					}))
					t.Cleanup(srv.Close)
					return geo.NewClient(geo.Config{APIKey: "k", RoutesBaseURL: srv.URL})
				}(),
			},
			{
				name: "timeout",
				client: func() *geo.Client {
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						select {
						case <-time.After(250 * time.Millisecond):
						case <-r.Context().Done():
						}
					}))
					t.Cleanup(srv.Close)
					return geo.NewClient(geo.Config{APIKey: "k", RoutesBaseURL: srv.URL, RoutesTimeout: 30 * time.Millisecond})
				}(),
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tp := priceTripWithGeo(context.Background(), tc.client, svc, from, to)
				if tp.DistanceSource != models.DistanceSourceEstimate {
					t.Errorf("DistanceSource = %q, want %q", tp.DistanceSource, models.DistanceSourceEstimate)
				}
				if tp.DistanceKM != wantDist {
					t.Errorf("DistanceKM = %v, want %v", tp.DistanceKM, wantDist)
				}
				if tp.DurationMin != wantDur {
					t.Errorf("DurationMin = %d, want %d", tp.DurationMin, wantDur)
				}
				if tp.Price != wantPrice {
					t.Errorf("Price = %v, want %v", tp.Price, wantPrice)
				}
			})
		}
	})
}

func TestPriceTrip_FallbackLogging(t *testing.T) {
	from := models.Location{Latitude: 30.0444, Longitude: 31.2357}
	to := models.Location{Latitude: 30.0600, Longitude: 31.2200}
	svc := &models.Service{
		ID:               "svc-fallback-log",
		Category:         "delivery",
		TenantBasePrice:  20.0,
		TenantPricePerKM: 5.0,
	}

	t.Run("road path does not log", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"routes": []map[string]any{
					{"distanceMeters": 5000, "duration": "600s"},
				},
			})
		}))
		defer srv.Close()

		var logged []string
		logger := newFallbackLogger(nil, func(reason string) {
			logged = append(logged, reason)
		})
		client := geo.NewClient(geo.Config{APIKey: "test-key", RoutesBaseURL: srv.URL})
		tp := priceTripWithGeoAndLogger(context.Background(), client, svc, from, to, logger)
		if tp.DistanceSource != models.DistanceSourceRoad {
			t.Fatalf("DistanceSource = %q, want %q", tp.DistanceSource, models.DistanceSourceRoad)
		}
		if len(logged) != 0 {
			t.Fatalf("expected 0 fallback logs on road path, got %v", logged)
		}
	})

	t.Run("fallback logs error class once per minute per reason without leaking key or coords", func(t *testing.T) {
		now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		var logged []string
		logger := newFallbackLogger(func() time.Time { return now }, func(reason string) {
			logged = append(logged, reason)
		})

		srv429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv429.Close()
		srv500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv500.Close()
		srvTimeout := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(250 * time.Millisecond):
			case <-r.Context().Done():
			}
		}))
		defer srvTimeout.Close()

		unavailableClient := geo.NewClient(geo.Config{APIKey: ""})
		rateLimitedClient := geo.NewClient(geo.Config{APIKey: "k", RoutesBaseURL: srv429.URL})
		upstreamClient := geo.NewClient(geo.Config{APIKey: "k", RoutesBaseURL: srv500.URL})
		timeoutClient := geo.NewClient(geo.Config{APIKey: "k", RoutesBaseURL: srvTimeout.URL, RoutesTimeout: 30 * time.Millisecond})

		// nil & missing key -> "unavailable" once within 1 min
		priceTripWithGeoAndLogger(context.Background(), nil, svc, from, to, logger)
		now = now.Add(20 * time.Second)
		priceTripWithGeoAndLogger(context.Background(), unavailableClient, svc, from, to, logger)

		// Distinct reasons log immediately within the same minute
		priceTripWithGeoAndLogger(context.Background(), timeoutClient, svc, from, to, logger)
		priceTripWithGeoAndLogger(context.Background(), upstreamClient, svc, from, to, logger)
		priceTripWithGeoAndLogger(context.Background(), rateLimitedClient, svc, from, to, logger)

		wantBeforeWindow := []string{"unavailable", "timeout", "upstream", "rate-limited"}
		if strings.Join(logged, ",") != strings.Join(wantBeforeWindow, ",") {
			t.Fatalf("logged = %v, want %v", logged, wantBeforeWindow)
		}

		// After 1 minute from the first "unavailable" log, "unavailable" logs again.
		now = now.Add(45 * time.Second)
		priceTripWithGeoAndLogger(context.Background(), unavailableClient, svc, from, to, logger)
		wantAfterWindow := []string{"unavailable", "timeout", "upstream", "rate-limited", "unavailable"}
		if strings.Join(logged, ",") != strings.Join(wantAfterWindow, ",") {
			t.Fatalf("logged after 1m = %v, want %v", logged, wantAfterWindow)
		}

		// Verify real default log output carries reason class and never leaks key or coordinates.
		var buf bytes.Buffer
		origOut := log.Writer()
		log.SetOutput(&buf)
		defer log.SetOutput(origOut)

		secretKey := "AIzaSy-DO-NOT-LOG-THIS-KEY"
		defaultTripFallbackLogger.mu.Lock()
		delete(defaultTripFallbackLogger.lastSent, fallbackReasonRateLimited)
		defaultTripFallbackLogger.mu.Unlock()

		secretClient := geo.NewClient(geo.Config{APIKey: secretKey, RoutesBaseURL: srv429.URL})
		priceTripWithGeo(context.Background(), secretClient, svc, from, to)

		out := buf.String()
		if !strings.Contains(out, "reason=rate-limited") {
			t.Fatalf("expected reason=rate-limited in log output, got %q", out)
		}
		for _, forbidden := range []string{secretKey, "30.0444", "31.2357", "30.06", "31.22"} {
			if strings.Contains(out, forbidden) {
				t.Fatalf("log leaked forbidden token %q: %q", forbidden, out)
			}
		}
	})
}

func TestBookingRoadDistance_LockedPriceTransportBoundsAndLegacyRead(t *testing.T) {
	u, s, _, cleanup := setupDispatchTestHarness(t)
	if u == nil {
		return
	}
	defer cleanup()

	ctx := context.Background()
	ownerID := "road-owner-1"
	empID := "emp-under-road-owner-1"
	custID := "road-cust-1"

	if err := s.UpsertSubscription(ctx, &models.Subscription{
		ID: "sub-" + ownerID, TenantID: ownerID, Tier: models.PlanPaid, ExpiresAt: time.Now().UTC().Add(24 * time.Hour),
	}); err != nil {
		t.Fatalf("UpsertSubscription: %v", err)
	}
	if err := s.Deposit(ctx, ownerID, 1000.0); err != nil {
		t.Fatalf("Deposit: %v", err)
	}
	if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID: ownerID, EmployeeID: empID, Latitude: 30.0444, Longitude: 31.2357, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("UpsertEmployeeLocation: %v", err)
	}

	delivSvc := &models.Service{
		ID: "svc-road-deliv", TenantID: ownerID, Name: "Road Delivery",
		Category: "delivery", TenantBasePrice: 25.0, TenantPricePerKM: 5.0,
		Latitude: 30.0444, Longitude: 31.2357,
	}
	transSvc := &models.Service{
		ID: "svc-road-trans", TenantID: ownerID, Name: "Road Ride",
		Category: "transport", TenantBasePrice: 25.0, TenantPricePerKM: 5.0,
		Latitude: 30.0444, Longitude: 31.2357,
	}
	mustCreateService(t, s, ctx, delivSvc)
	mustCreateService(t, s, ctx, transSvc)

	routesSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"routes": []map[string]any{
				{"distanceMeters": 12400, "duration": "1460s"},
			},
		})
	}))
	defer routesSrv.Close()
	u.SetGeoClient(geo.NewClient(geo.Config{APIKey: "test-routes-key", RoutesBaseURL: routesSrv.URL}))

	tokenCust, _ := testGenerateToken(custID, "user", ownerID, "cust@road.test")
	tokenEmp, _ := testGenerateToken(empID, "employee", ownerID, "emp@road.test")

	pickup := models.Location{Latitude: 30.0444, Longitude: 31.2357}
	dropoff := models.Location{Latitude: 30.0600, Longitude: 31.2200}

	t.Run("direct delivery booking locks road distance and price against GPS changes", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{
			"service_id":     delivSvc.ID,
			"user_id":        tokenCust,
			"employee_id":    tokenEmp,
			"payment_method": "wallet",
			"location":       pickup,
			"destination":    dropoff,
		})
		req := httptest.NewRequest(http.MethodPost, "/users/jobs/track", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		u.TrackJob(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("TrackJob status = %d, body = %s", rec.Code, rec.Body.String())
		}

		var resp struct {
			EscrowLocked float64    `json:"escrow_locked"`
			Job          models.Job `json:"job"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		// 25 + 12.4 * 5 = 87.00
		if resp.EscrowLocked != 87.0 {
			t.Errorf("EscrowLocked = %v, want 87.0", resp.EscrowLocked)
		}
		if resp.Job.BookedDistance != 12.4 {
			t.Errorf("BookedDistance = %v, want 12.4", resp.Job.BookedDistance)
		}
		if resp.Job.DistanceKM == nil || *resp.Job.DistanceKM != 12.4 {
			t.Errorf("DistanceKM = %v, want 12.4", resp.Job.DistanceKM)
		}
		if resp.Job.DurationMin == nil || *resp.Job.DurationMin != 25 {
			t.Errorf("DurationMin = %v, want 25", resp.Job.DurationMin)
		}
		if resp.Job.DistanceSource != models.DistanceSourceRoad {
			t.Errorf("DistanceSource = %q, want %q", resp.Job.DistanceSource, models.DistanceSourceRoad)
		}

		// Simulate later GPS update on job — booked distance and locked price remain unchanged.
		if err := s.UpdateJobLocation(ctx, resp.Job.ID, 30.1000, 31.3000); err != nil {
			t.Fatalf("UpdateJobLocation: %v", err)
		}
		afterGPS := s.GetJob(ctx, resp.Job.ID)
		if afterGPS.LockedEscrowAmount != 87.0 || afterGPS.BookedDistance != 12.4 ||
			afterGPS.DistanceKM == nil || *afterGPS.DistanceKM != 12.4 {
			t.Errorf("GPS update altered locked price/distance: %+v", afterGPS)
		}

		// CompleteJob releases exact LockedEscrowAmount = 87.00 regardless of later GPS.
		compBody, _ := json.Marshal(map[string]any{"job_id": resp.Job.ID, "requester_token": tokenEmp})
		compReq := httptest.NewRequest(http.MethodPost, "/users/jobs/complete", bytes.NewReader(compBody))
		compRec := httptest.NewRecorder()
		u.CompleteJob(compRec, compReq)
		if compRec.Code != http.StatusOK {
			t.Fatalf("CompleteJob status = %d, body = %s", compRec.Code, compRec.Body.String())
		}
		var compResp map[string]any
		_ = json.Unmarshal(compRec.Body.Bytes(), &compResp)
		if compResp["total_amount"] != 87.0 {
			t.Errorf("CompleteJob total_amount = %v, want 87.0", compResp["total_amount"])
		}
	})

	t.Run("transport P_system and +/-50% bounds come from road distance", func(t *testing.T) {
		// Road price = 87.00 -> valid bounds [43.50, 130.50]. Outside (43.00) must be rejected.
		badBody, _ := json.Marshal(map[string]any{
			"service_id":     transSvc.ID,
			"user_id":        tokenCust,
			"employee_id":    tokenEmp,
			"payment_method": "cod",
			"proposed_price": 43.00,
			"location":       pickup,
			"destination":    dropoff,
		})
		badReq := httptest.NewRequest(http.MethodPost, "/users/jobs/track", bytes.NewReader(badBody))
		badRec := httptest.NewRecorder()
		u.TrackJob(badRec, badReq)
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for out-of-bounds proposal, got %d: %s", badRec.Code, badRec.Body.String())
		}

		// 130.50 is exact 1.5x of road P_system (87.00) -> accepted.
		okBody, _ := json.Marshal(map[string]any{
			"service_id":     transSvc.ID,
			"user_id":        tokenCust,
			"employee_id":    tokenEmp,
			"payment_method": "cod",
			"proposed_price": 130.50,
			"location":       pickup,
			"destination":    dropoff,
		})
		okReq := httptest.NewRequest(http.MethodPost, "/users/jobs/track", bytes.NewReader(okBody))
		okRec := httptest.NewRecorder()
		u.TrackJob(okRec, okReq)
		if okRec.Code != http.StatusCreated {
			t.Fatalf("expected 201 for 1.5x road proposal, got %d: %s", okRec.Code, okRec.Body.String())
		}
		var okResp struct {
			Job models.Job `json:"job"`
		}
		_ = json.Unmarshal(okRec.Body.Bytes(), &okResp)
		if okResp.Job.SuggestedPrice != 87.0 {
			t.Errorf("SuggestedPrice = %v, want 87.0", okResp.Job.SuggestedPrice)
		}
		if okResp.Job.DistanceSource != models.DistanceSourceRoad {
			t.Errorf("DistanceSource = %q, want %q", okResp.Job.DistanceSource, models.DistanceSourceRoad)
		}
	})

	t.Run("old jobs without new distance fields still read and omit them in JSON", func(t *testing.T) {
		legacyJob := &models.Job{
			ID:            "job-legacy-no-road-fields",
			OwnerID:       ownerID,
			UserID:        custID,
			EmployeeID:    empID,
			ServiceID:     delivSvc.ID,
			Status:        models.JobStatusCompleted,
			PaymentMethod: "cod",
			Location:      pickup,
			Destination:   dropoff,
			CreatedAt:     time.Now().UTC(),
			UpdatedAt:     time.Now().UTC(),
		}
		if err := s.CreateJob(ctx, legacyJob); err != nil {
			t.Fatalf("CreateJob legacy: %v", err)
		}

		getReq := httptest.NewRequest(http.MethodGet, "/users/jobs/get?id="+legacyJob.ID+"&requester_id="+tokenCust, nil)
		getRec := httptest.NewRecorder()
		u.GetJob(getRec, getReq)
		if getRec.Code != http.StatusOK {
			t.Fatalf("GetJob legacy status = %d: %s", getRec.Code, getRec.Body.String())
		}
		var raw map[string]any
		_ = json.Unmarshal(getRec.Body.Bytes(), &raw)
		for _, k := range []string{"distance_km", "duration_min", "distance_source"} {
			if _, exists := raw[k]; exists {
				t.Errorf("legacy job JSON unexpectedly contains %q: %v", k, raw[k])
			}
		}
	})
}
