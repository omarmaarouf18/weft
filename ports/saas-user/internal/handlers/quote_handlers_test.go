package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/ports/saas-user/internal/geo"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/models"
)

func TestQuoteJob_HappyPathMatchesTrackJobAndFallback(t *testing.T) {
	u, s, _, cleanup := setupDispatchTestHarness(t)
	if u == nil {
		return
	}
	defer cleanup()

	ctx := context.Background()
	ownerID := "quote-owner-1"
	empID := "emp-under-quote-owner-1"
	custID := "quote-cust-1"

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
		ID: "svc-quote-deliv", TenantID: ownerID, Name: "Quote Delivery",
		Category: "delivery", TenantBasePrice: 25.0, TenantPricePerKM: 5.0,
		Latitude: 30.0444, Longitude: 31.2357,
	}
	transSvc := &models.Service{
		ID: "svc-quote-trans", TenantID: ownerID, Name: "Quote Transport",
		Category: "transport", TenantBasePrice: 25.0, TenantPricePerKM: 5.0,
		Latitude: 30.0444, Longitude: 31.2357,
	}
	mustCreateService(t, s, ctx, delivSvc)
	mustCreateService(t, s, ctx, transSvc)

	var routeCalls atomic.Int32
	routesSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		routeCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"routes": []map[string]any{
				{"distanceMeters": 12400, "duration": "1460s"},
			},
		})
	}))
	defer routesSrv.Close()
	u.SetGeoClient(geo.NewClient(geo.Config{APIKey: "test-routes-key", RoutesBaseURL: routesSrv.URL}))

	tokenCust, _ := testGenerateToken(custID, "user", ownerID, "cust@quote.test")
	tokenEmp, _ := testGenerateToken(empID, "employee", ownerID, "emp@quote.test")
	pickup := models.Location{Latitude: 30.0444, Longitude: 31.2357}
	dropoff := models.Location{Latitude: 30.0600, Longitude: 31.2200}

	t.Run("delivery quote equals TrackJob charged escrow and does not cache or persist", func(t *testing.T) {
		qBody, _ := json.Marshal(map[string]any{
			"service_id":  delivSvc.ID,
			"location":    pickup,
			"destination": dropoff,
		})

		for attempt := 1; attempt <= 2; attempt++ {
			qReq := httptest.NewRequest(http.MethodPost, "/users/jobs/quote", bytes.NewReader(qBody))
			qReq.Header.Set("Authorization", "Bearer "+tokenCust)
			qRec := httptest.NewRecorder()
			u.QuoteJob(qRec, qReq)

			if qRec.Code != http.StatusOK {
				t.Fatalf("attempt %d QuoteJob status = %d, body = %s", attempt, qRec.Code, qRec.Body.String())
			}
			var qResp models.QuoteJobResponse
			if err := json.Unmarshal(qRec.Body.Bytes(), &qResp); err != nil {
				t.Fatalf("unmarshal quote: %v", err)
			}
			if qResp.Price != 87.0 || qResp.DistanceKM != 12.4 || qResp.DurationMin != 25 || qResp.DistanceSource != models.DistanceSourceRoad {
				t.Errorf("unexpected quote: %+v", qResp)
			}
			if qResp.SuggestedPrice != nil || qResp.MinPrice != nil || qResp.MaxPrice != nil {
				t.Errorf("delivery quote should omit transport bounds: %+v", qResp)
			}
		}
		if routeCalls.Load() != 2 {
			t.Errorf("expected 2 uncached Routes calls, got %d", routeCalls.Load())
		}

		// No job stored by QuoteJob.
		jobsBefore, _ := s.GetJobsByCustomer(ctx, custID)
		if len(jobsBefore) != 0 {
			t.Fatalf("QuoteJob stored %d jobs, expected 0", len(jobsBefore))
		}

		// Booking with TrackJob charges the exact same 87.00.
		tBody, _ := json.Marshal(map[string]any{
			"service_id":     delivSvc.ID,
			"user_id":        tokenCust,
			"employee_id":    tokenEmp,
			"payment_method": "wallet",
			"location":       pickup,
			"destination":    dropoff,
		})
		tReq := httptest.NewRequest(http.MethodPost, "/users/jobs/track", bytes.NewReader(tBody))
		tRec := httptest.NewRecorder()
		u.TrackJob(tRec, tReq)
		if tRec.Code != http.StatusCreated {
			t.Fatalf("TrackJob status = %d, body = %s", tRec.Code, tRec.Body.String())
		}
		var tResp struct {
			EscrowLocked float64 `json:"escrow_locked"`
		}
		_ = json.Unmarshal(tRec.Body.Bytes(), &tResp)
		if tResp.EscrowLocked != 87.0 {
			t.Errorf("TrackJob EscrowLocked = %v, want 87.0 (quote parity)", tResp.EscrowLocked)
		}
	})

	t.Run("transport quote returns suggested_price, min_price, max_price matching TrackJob", func(t *testing.T) {
		qBody, _ := json.Marshal(map[string]any{
			"service_id":  transSvc.ID,
			"location":    pickup,
			"destination": dropoff,
		})
		qReq := httptest.NewRequest(http.MethodPost, "/users/jobs/quote", bytes.NewReader(qBody))
		qReq.Header.Set("Authorization", "Bearer "+tokenCust)
		qRec := httptest.NewRecorder()
		u.QuoteJob(qRec, qReq)
		if qRec.Code != http.StatusOK {
			t.Fatalf("QuoteJob status = %d, body = %s", qRec.Code, qRec.Body.String())
		}
		var qResp models.QuoteJobResponse
		_ = json.Unmarshal(qRec.Body.Bytes(), &qResp)
		if qResp.Price != 87.0 || qResp.SuggestedPrice == nil || *qResp.SuggestedPrice != 87.0 ||
			qResp.MinPrice == nil || *qResp.MinPrice != 43.5 || qResp.MaxPrice == nil || *qResp.MaxPrice != 130.5 {
			t.Errorf("unexpected transport quote: %+v", qResp)
		}
	})

	t.Run("without a Routes key the quote is the plain straight-line price", func(t *testing.T) {
		u.SetGeoClient(geo.NewClient(geo.Config{APIKey: ""}))
		defer u.SetGeoClient(geo.NewClient(geo.Config{APIKey: "test-routes-key", RoutesBaseURL: routesSrv.URL}))

		qBody, _ := json.Marshal(map[string]any{
			"service_id":  delivSvc.ID,
			"location":    pickup,
			"destination": dropoff,
		})
		qReq := httptest.NewRequest(http.MethodPost, "/users/jobs/quote", bytes.NewReader(qBody))
		qReq.Header.Set("Authorization", "Bearer "+tokenCust)
		qRec := httptest.NewRecorder()
		u.QuoteJob(qRec, qReq)
		if qRec.Code != http.StatusOK {
			t.Fatalf("QuoteJob fallback status = %d, body = %s", qRec.Code, qRec.Body.String())
		}
		var qResp models.QuoteJobResponse
		_ = json.Unmarshal(qRec.Body.Bytes(), &qResp)
		wantDist := haversineKm(pickup.Latitude, pickup.Longitude, dropoff.Latitude, dropoff.Longitude)
		wantPrice := roundMoney(delivSvc.TenantBasePrice + wantDist*delivSvc.TenantPricePerKM)
		if qResp.DistanceSource != models.DistanceSourceEstimate || qResp.DistanceKM != wantDist || qResp.Price != wantPrice {
			t.Errorf("fallback quote = %+v, want dist=%v price=%v source=estimate", qResp, wantDist, wantPrice)
		}
	})
}

func TestQuoteJob_RateLimitClosedTenantAndValidation(t *testing.T) {
	u, s, _, cleanup := setupDispatchTestHarness(t)
	if u == nil {
		return
	}
	defer cleanup()

	ctx := context.Background()
	openOwner := "quote-open-owner"
	closedOwner := "quote-closed-owner"
	custID := "quote-val-cust"

	if err := s.UpsertSubscription(ctx, &models.Subscription{
		ID: "sub-open", TenantID: openOwner, Tier: models.PlanPaid, ExpiresAt: time.Now().UTC().Add(24 * time.Hour),
	}); err != nil {
		t.Fatalf("UpsertSubscription: %v", err)
	}
	mustCreateService(t, s, ctx, &models.Service{
		ID: "svc-open", TenantID: openOwner, Name: "Open Svc", Category: "delivery",
		TenantBasePrice: 15.0, TenantPricePerKM: 3.0, Latitude: 30.0, Longitude: 31.0,
	})
	mustCreateService(t, s, ctx, &models.Service{
		ID: "svc-closed", TenantID: closedOwner, Name: "Closed Svc", Category: "delivery",
		TenantBasePrice: 15.0, TenantPricePerKM: 3.0, Latitude: 30.0, Longitude: 31.0,
	})

	tokenCust, _ := testGenerateToken(custID, "user", openOwner, "cust@val.test")
	tokenOwner, _ := testGenerateToken(openOwner, "owner", openOwner, "owner@val.test")
	pickup := models.Location{Latitude: 30.0444, Longitude: 31.2357}
	dropoff := models.Location{Latitude: 30.0600, Longitude: 31.2200}

	t.Run("validation and auth checks", func(t *testing.T) {
		// Wrong HTTP method -> 405
		rec := httptest.NewRecorder()
		u.QuoteJob(rec, httptest.NewRequest(http.MethodGet, "/users/jobs/quote", nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("GET status = %d, want 405", rec.Code)
		}

		// Missing token -> 401
		body, _ := json.Marshal(map[string]any{"service_id": "svc-open", "location": pickup, "destination": dropoff})
		rec = httptest.NewRecorder()
		u.QuoteJob(rec, httptest.NewRequest(http.MethodPost, "/users/jobs/quote", bytes.NewReader(body)))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("no-auth status = %d, want 401", rec.Code)
		}

		// Non-customer role -> 401
		req := httptest.NewRequest(http.MethodPost, "/users/jobs/quote", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tokenOwner)
		rec = httptest.NewRecorder()
		u.QuoteJob(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("owner-role status = %d, want 401", rec.Code)
		}

		// Missing service_id -> 400
		badSvc, _ := json.Marshal(map[string]any{"location": pickup, "destination": dropoff})
		req = httptest.NewRequest(http.MethodPost, "/users/jobs/quote", bytes.NewReader(badSvc))
		req.Header.Set("Authorization", "Bearer "+tokenCust)
		rec = httptest.NewRecorder()
		u.QuoteJob(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("missing service_id status = %d, want 400", rec.Code)
		}

		// Missing destination -> 400 invalid_coordinates
		noDest, _ := json.Marshal(map[string]any{"service_id": "svc-open", "location": pickup})
		req = httptest.NewRequest(http.MethodPost, "/users/jobs/quote", bytes.NewReader(noDest))
		req.Header.Set("Authorization", "Bearer "+tokenCust)
		rec = httptest.NewRecorder()
		u.QuoteJob(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("missing destination status = %d, want 400", rec.Code)
		}

		// Out-of-range coordinates -> 400
		badCoord, _ := json.Marshal(map[string]any{
			"service_id":  "svc-open",
			"location":    models.Location{Latitude: 95.0, Longitude: 31.0},
			"destination": dropoff,
		})
		req = httptest.NewRequest(http.MethodPost, "/users/jobs/quote", bytes.NewReader(badCoord))
		req.Header.Set("Authorization", "Bearer "+tokenCust)
		rec = httptest.NewRecorder()
		u.QuoteJob(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("bad coordinates status = %d, want 400", rec.Code)
		}

		// Unknown service -> 400
		unknownSvc, _ := json.Marshal(map[string]any{"service_id": "svc-nope", "location": pickup, "destination": dropoff})
		req = httptest.NewRequest(http.MethodPost, "/users/jobs/quote", bytes.NewReader(unknownSvc))
		req.Header.Set("Authorization", "Bearer "+tokenCust)
		rec = httptest.NewRecorder()
		u.QuoteJob(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("unknown service status = %d, want 400", rec.Code)
		}
	})

	t.Run("closed tenant returns 402 service_unavailable", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{
			"service_id":  "svc-closed",
			"location":    pickup,
			"destination": dropoff,
		})
		req := httptest.NewRequest(http.MethodPost, "/users/jobs/quote", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tokenCust)
		rec := httptest.NewRecorder()
		u.QuoteJob(rec, req)
		if rec.Code != http.StatusPaymentRequired {
			t.Fatalf("closed tenant status = %d, want 402: %s", rec.Code, rec.Body.String())
		}
		var errBody map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &errBody)
		if errBody["error"] != "service_unavailable" {
			t.Errorf("closed tenant error = %q, want service_unavailable", errBody["error"])
		}
	})

	t.Run("per-user rate limit returns 429 after 20 requests/min", func(t *testing.T) {
		rlCust, _ := testGenerateToken("quote-rl-cust", "user", openOwner, "rl@val.test")
		body, _ := json.Marshal(map[string]any{
			"service_id":  "svc-open",
			"location":    pickup,
			"destination": dropoff,
		})
		for i := 0; i < quoteLimitPerMin; i++ {
			req := httptest.NewRequest(http.MethodPost, "/users/jobs/quote", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+rlCust)
			rec := httptest.NewRecorder()
			u.QuoteJob(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("request %d status = %d, want 200: %s", i+1, rec.Code, rec.Body.String())
			}
		}
		req := httptest.NewRequest(http.MethodPost, "/users/jobs/quote", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+rlCust)
		rec := httptest.NewRecorder()
		u.QuoteJob(rec, req)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("21st request status = %d, want 429: %s", rec.Code, rec.Body.String())
		}
	})
}

func TestGeoQuoteBooking_E2E_FakeGoogle(t *testing.T) {
	u, s, _, cleanup := setupDispatchTestHarness(t)
	if u == nil {
		return
	}
	defer cleanup()

	ctx := context.Background()
	ownerDirectID := "e2e-geo-owner-direct"
	ownerCascadeID := "e2e-geo-owner-cascade"
	empDirectID := "emp-under-" + ownerDirectID
	empCascadeID := "emp-under-" + ownerCascadeID
	custID := "e2e-geo-cust-1"

	for _, oid := range []string{ownerDirectID, ownerCascadeID} {
		if err := s.UpsertSubscription(ctx, &models.Subscription{
			ID: "sub-" + oid, TenantID: oid, Tier: models.PlanPaid, ExpiresAt: time.Now().UTC().Add(24 * time.Hour),
		}); err != nil {
			t.Fatalf("UpsertSubscription(%s): %v", oid, err)
		}
		if err := s.Deposit(ctx, oid, 1000.0); err != nil {
			t.Fatalf("Deposit(%s): %v", oid, err)
		}
	}
	mustCreateService(t, s, ctx, &models.Service{
		ID:               "svc-e2e-direct",
		TenantID:         ownerDirectID,
		Name:             "Cairo Direct Express",
		Category:         "delivery",
		TenantBasePrice:  25.0,
		TenantPricePerKM: 5.0,
		Latitude:         30.0444,
		Longitude:        31.2357,
	})
	mustCreateService(t, s, ctx, &models.Service{
		ID:               "svc-e2e-cascade",
		TenantID:         ownerCascadeID,
		Name:             "Cairo Cascade Express",
		Category:         "delivery",
		TenantBasePrice:  25.0,
		TenantPricePerKM: 5.0,
		Latitude:         30.0444,
		Longitude:        31.2357,
	})
	if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID: ownerDirectID, EmployeeID: empDirectID, Latitude: 30.0445, Longitude: 31.2358, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("UpsertEmployeeLocation direct: %v", err)
	}
	if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID: ownerCascadeID, EmployeeID: empCascadeID, Latitude: 30.0446, Longitude: 31.2359, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("UpsertEmployeeLocation cascade: %v", err)
	}

	fakeGoogle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/places:autocomplete":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"suggestions": []map[string]any{
					{
						"placePrediction": map[string]any{
							"placeId": "ChIJ_zamalek_1",
							"structuredFormat": map[string]any{
								"mainText":      map[string]any{"text": "26th of July Corridor"},
								"secondaryText": map[string]any{"text": "Zamalek, Cairo"},
							},
						},
					},
				},
			})
		case "/v1/places/ChIJ_zamalek_1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"location":              map[string]any{"latitude": 30.0600, "longitude": 31.2200},
				"shortFormattedAddress": "26th of July St, Zamalek",
				"addressComponents": []map[string]any{
					{"types": []string{"sublocality"}, "longText": "Zamalek"},
				},
			})
		case "/maps/api/geocode/json":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "OK",
				"results": []map[string]any{
					{
						"formatted_address": "15 Kasr El Nil St, Downtown",
						"address_components": []map[string]any{
							{"types": []string{"sublocality"}, "long_name": "Downtown"},
						},
					},
				},
			})
		case "/directions/v2:computeRoutes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"routes": []map[string]any{
					{"distanceMeters": 12400, "duration": "1460s"},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeGoogle.Close()

	u.SetGeoClient(geo.NewClient(geo.Config{
		APIKey:         "e2e-fake-key",
		PlacesBaseURL:  fakeGoogle.URL,
		GeocodeBaseURL: fakeGoogle.URL,
		RoutesBaseURL:  fakeGoogle.URL,
	}))

	tokenCustDirect, _ := testGenerateToken(custID, "user", ownerDirectID, "cust@e2e.test")
	tokenEmpDirect, _ := testGenerateToken(empDirectID, "employee", ownerDirectID, "empdirect@e2e.test")
	tokenCustCascade, _ := testGenerateToken(custID, "user", ownerCascadeID, "cust@e2e.test")
	tokenEmpCascade, _ := testGenerateToken(empCascadeID, "employee", ownerCascadeID, "empcascade@e2e.test")

	pickup := models.Location{Latitude: 30.0444, Longitude: 31.2357}

	t.Run("search -> pick -> quote -> direct book keeps booked price equal to quoted price", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/users/geo/autocomplete?q=Zamalek&session=sess123", nil)
		req.Header.Set("Authorization", "Bearer "+tokenCustDirect)
		rec := httptest.NewRecorder()
		u.GeoAutocomplete(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("autocomplete = %d: %s", rec.Code, rec.Body.String())
		}
		var acResp struct {
			Suggestions []geo.Suggestion `json:"suggestions"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &acResp)
		if len(acResp.Suggestions) != 1 || acResp.Suggestions[0].PlaceID != "ChIJ_zamalek_1" {
			t.Fatalf("unexpected suggestions: %+v", acResp.Suggestions)
		}

		req = httptest.NewRequest(http.MethodGet, "/users/geo/place?place_id="+acResp.Suggestions[0].PlaceID+"&session=sess123", nil)
		req.Header.Set("Authorization", "Bearer "+tokenCustDirect)
		rec = httptest.NewRecorder()
		u.GeoPlace(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("place = %d: %s", rec.Code, rec.Body.String())
		}
		var place geo.PlaceDetails
		_ = json.Unmarshal(rec.Body.Bytes(), &place)

		dropoff := models.Location{Latitude: place.Lat, Longitude: place.Lng, Address: place.Address}
		quoteBody, _ := json.Marshal(map[string]any{
			"service_id":  "svc-e2e-direct",
			"location":    pickup,
			"destination": dropoff,
		})
		req = httptest.NewRequest(http.MethodPost, "/users/jobs/quote", bytes.NewReader(quoteBody))
		req.Header.Set("Authorization", "Bearer "+tokenCustDirect)
		rec = httptest.NewRecorder()
		u.QuoteJob(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("quote = %d: %s", rec.Code, rec.Body.String())
		}
		var quoteResp models.QuoteJobResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &quoteResp)

		bookBody, _ := json.Marshal(map[string]any{
			"service_id":     "svc-e2e-direct",
			"user_id":        tokenCustDirect,
			"employee_id":    tokenEmpDirect,
			"location":       pickup,
			"destination":    dropoff,
			"payment_method": "wallet",
		})
		req = httptest.NewRequest(http.MethodPost, "/users/jobs/track", bytes.NewReader(bookBody))
		req.Header.Set("Authorization", "Bearer "+tokenCustDirect)
		rec = httptest.NewRecorder()
		u.TrackJob(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("track = %d: %s", rec.Code, rec.Body.String())
		}
		var trackResp struct {
			Job models.Job `json:"job"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &trackResp)
		if trackResp.Job.LockedEscrowAmount != quoteResp.Price {
			t.Errorf("booked LockedEscrowAmount = %v, want quoted %v", trackResp.Job.LockedEscrowAmount, quoteResp.Price)
		}
		if trackResp.Job.DistanceKM == nil || *trackResp.Job.DistanceKM != quoteResp.DistanceKM {
			t.Errorf("booked DistanceKM = %v, want %v", trackResp.Job.DistanceKM, quoteResp.DistanceKM)
		}
		if trackResp.Job.DurationMin == nil || *trackResp.Job.DurationMin != quoteResp.DurationMin {
			t.Errorf("booked DurationMin = %v, want %v", trackResp.Job.DurationMin, quoteResp.DurationMin)
		}
		if trackResp.Job.DistanceSource != models.DistanceSourceRoad {
			t.Errorf("booked DistanceSource = %q, want road", trackResp.Job.DistanceSource)
		}
	})

	t.Run("pin move -> reverse -> quote -> book", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/users/geo/reverse?lat=30.0444&lng=31.2357", nil)
		req.Header.Set("Authorization", "Bearer "+tokenCustDirect)
		rec := httptest.NewRecorder()
		u.GeoReverse(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("reverse = %d: %s", rec.Code, rec.Body.String())
		}
		var rev geo.ReverseResult
		_ = json.Unmarshal(rec.Body.Bytes(), &rev)
		if rev.Address == "" {
			t.Fatalf("expected non-empty reversed address")
		}

		pinPickup := models.Location{Latitude: 30.0444, Longitude: 31.2357, Address: rev.Address}
		dropoff := models.Location{Latitude: 30.0600, Longitude: 31.2200, Address: "Zamalek"}
		quoteBody, _ := json.Marshal(map[string]any{
			"service_id":  "svc-e2e-direct",
			"location":    pinPickup,
			"destination": dropoff,
		})
		req = httptest.NewRequest(http.MethodPost, "/users/jobs/quote", bytes.NewReader(quoteBody))
		req.Header.Set("Authorization", "Bearer "+tokenCustDirect)
		rec = httptest.NewRecorder()
		u.QuoteJob(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("quote = %d: %s", rec.Code, rec.Body.String())
		}
		var quoteResp models.QuoteJobResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &quoteResp)

		bookBody, _ := json.Marshal(map[string]any{
			"service_id":     "svc-e2e-direct",
			"user_id":        tokenCustDirect,
			"employee_id":    tokenEmpDirect,
			"location":       pinPickup,
			"destination":    dropoff,
			"payment_method": "wallet",
		})
		req = httptest.NewRequest(http.MethodPost, "/users/jobs/track", bytes.NewReader(bookBody))
		req.Header.Set("Authorization", "Bearer "+tokenCustDirect)
		rec = httptest.NewRecorder()
		u.TrackJob(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("track = %d: %s", rec.Code, rec.Body.String())
		}
		var trackResp struct {
			Job models.Job `json:"job"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &trackResp)
		if trackResp.Job.LockedEscrowAmount != quoteResp.Price {
			t.Errorf("booked price = %v, want quoted %v", trackResp.Job.LockedEscrowAmount, quoteResp.Price)
		}
	})

	t.Run("cascade booking defers price until accept, then stores road distance and price", func(t *testing.T) {
		dropoff := models.Location{Latitude: 30.0600, Longitude: 31.2200}

		quoteBody, _ := json.Marshal(map[string]any{
			"service_id":  "svc-e2e-cascade",
			"location":    pickup,
			"destination": dropoff,
		})
		req := httptest.NewRequest(http.MethodPost, "/users/jobs/quote", bytes.NewReader(quoteBody))
		req.Header.Set("Authorization", "Bearer "+tokenCustCascade)
		rec := httptest.NewRecorder()
		u.QuoteJob(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("quote = %d: %s", rec.Code, rec.Body.String())
		}
		var quoteResp models.QuoteJobResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &quoteResp)

		bookBody, _ := json.Marshal(map[string]any{
			"service_id":     "svc-e2e-cascade",
			"user_id":        tokenCustCascade,
			"location":       pickup,
			"destination":    dropoff,
			"payment_method": "wallet",
		})
		req = httptest.NewRequest(http.MethodPost, "/users/jobs/track", bytes.NewReader(bookBody))
		req.Header.Set("Authorization", "Bearer "+tokenCustCascade)
		rec = httptest.NewRecorder()
		u.TrackJob(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("cascade track = %d: %s", rec.Code, rec.Body.String())
		}
		var trackResp struct {
			Job models.Job `json:"job"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &trackResp)
		if trackResp.Job.Status != "pending_dispatch" || trackResp.Job.BookedDistance != 0 || trackResp.Job.LockedEscrowAmount != 0 {
			t.Fatalf("cascade booking must defer pricing: status=%s dist=%v escrow=%v", trackResp.Job.Status, trackResp.Job.BookedDistance, trackResp.Job.LockedEscrowAmount)
		}

		acceptBody, _ := json.Marshal(map[string]string{
			"job_id":      trackResp.Job.ID,
			"employee_id": tokenEmpCascade,
		})
		req = httptest.NewRequest(http.MethodPost, "/users/employee/jobs/accept", bytes.NewReader(acceptBody))
		req.Header.Set("Authorization", "Bearer "+tokenEmpCascade)
		rec = httptest.NewRecorder()
		u.AcceptJobOffer(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("accept = %d: %s", rec.Code, rec.Body.String())
		}
		var acceptResp struct {
			Job models.Job `json:"job"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &acceptResp)
		if acceptResp.Job.LockedEscrowAmount != quoteResp.Price {
			t.Errorf("accepted escrow = %v, want quoted %v", acceptResp.Job.LockedEscrowAmount, quoteResp.Price)
		}
		if acceptResp.Job.DistanceKM == nil || *acceptResp.Job.DistanceKM != 12.4 {
			t.Errorf("accepted DistanceKM = %v, want 12.4", acceptResp.Job.DistanceKM)
		}
		if acceptResp.Job.DurationMin == nil || *acceptResp.Job.DurationMin != 25 {
			t.Errorf("accepted DurationMin = %v, want 25", acceptResp.Job.DurationMin)
		}
		if acceptResp.Job.DistanceSource != models.DistanceSourceRoad {
			t.Errorf("accepted DistanceSource = %q, want road", acceptResp.Job.DistanceSource)
		}
	})
}
