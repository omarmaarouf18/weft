package geo

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestComputeRoute_MissingKeyUnavailable(t *testing.T) {
	c := NewClient(Config{APIKey: ""})
	if _, err := c.ComputeRoute(context.Background(), 30.0444, 31.2357, 30.0600, 31.2200); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ComputeRoute err = %v, want ErrUnavailable", err)
	}
}

func TestComputeRoute_HappyPathHeadersBodyAndNoCache(t *testing.T) {
	var calls atomic.Int32
	var gotMethod, gotPath, gotKey, gotFieldMask string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotKey = r.Header.Get("X-Goog-Api-Key")
		gotFieldMask = r.Header.Get("X-Goog-FieldMask")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"routes": []map[string]any{
				{
					"distanceMeters": 12400,
					"duration":       "1460s",
				},
			},
		})
	}))
	defer srv.Close()

	c := NewClient(Config{
		APIKey:        "secret-routes-key",
		RoutesBaseURL: srv.URL,
	})

	route1, err := c.ComputeRoute(context.Background(), 30.0444, 31.2357, 30.0600, 31.2200)
	if err != nil {
		t.Fatalf("ComputeRoute 1 failed: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/directions/v2:computeRoutes" {
		t.Errorf("request = %s %s, want POST /directions/v2:computeRoutes", gotMethod, gotPath)
	}
	if gotKey != "secret-routes-key" {
		t.Errorf("X-Goog-Api-Key = %q, want secret-routes-key", gotKey)
	}
	if gotFieldMask != "routes.distanceMeters,routes.duration" {
		t.Errorf("X-Goog-FieldMask = %q, want routes.distanceMeters,routes.duration", gotFieldMask)
	}
	if gotBody["travelMode"] != "DRIVE" {
		t.Errorf("travelMode = %v, want DRIVE", gotBody["travelMode"])
	}
	if gotBody["routingPreference"] != "TRAFFIC_UNAWARE" {
		t.Errorf("routingPreference = %v, want TRAFFIC_UNAWARE", gotBody["routingPreference"])
	}
	if route1.DistanceMeters != 12400 || route1.DurationSeconds != 1460 {
		t.Errorf("route1 = %+v, want {12400 1460}", route1)
	}
	if route1.DistanceKM() != 12.4 || route1.DurationMinutes() != 25 {
		t.Errorf("DistanceKM=%.2f DurationMinutes=%d, want 12.40 and 25", route1.DistanceKM(), route1.DurationMinutes())
	}

	// Identical call must reach Google fake twice (never cached).
	route2, err := c.ComputeRoute(context.Background(), 30.0444, 31.2357, 30.0600, 31.2200)
	if err != nil {
		t.Fatalf("ComputeRoute 2 failed: %v", err)
	}
	if route2 != route1 {
		t.Errorf("route2 = %+v != route1 = %+v", route2, route1)
	}
	if calls.Load() != 2 {
		t.Errorf("upstream calls = %d, want 2", calls.Load())
	}
}

func TestComputeRoute_Timeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(400 * time.Millisecond):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"routes": []map[string]any{{"distanceMeters": 1000, "duration": "60s"}},
			})
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	c := NewClient(Config{
		APIKey:        "AIzaSecretTimeoutKey",
		RoutesBaseURL: srv.URL,
		RoutesTimeout: 50 * time.Millisecond,
	})

	start := time.Now()
	_, err := c.ComputeRoute(context.Background(), 30.0444, 31.2357, 30.0600, 31.2200)
	elapsed := time.Since(start)
	if !errors.Is(err, ErrUpstreamError) {
		t.Fatalf("timeout err = %v, want ErrUpstreamError", err)
	}
	if elapsed > 250*time.Millisecond {
		t.Errorf("timeout took %v, expected <= 250ms", elapsed)
	}
	if strings.Contains(err.Error(), "AIzaSecretTimeoutKey") {
		t.Errorf("error leaked API key: %v", err)
	}
}

func TestComputeRoute_UpstreamErrorsAndInvalidPayloads(t *testing.T) {
	statusCode := http.StatusInternalServerError
	payload := map[string]any{"error": map[string]any{"message": "bad upstream"}}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(statusCode)
		_ = json.NewEncoder(w).Encode(payload)
	}))
	defer srv.Close()

	c := NewClient(Config{
		APIKey:        "secret-key",
		RoutesBaseURL: srv.URL,
	})

	// 1. 500 -> ErrUpstreamError
	if _, err := c.ComputeRoute(context.Background(), 30.0444, 31.2357, 30.0600, 31.2200); !errors.Is(err, ErrUpstreamError) {
		t.Errorf("500 err = %v, want ErrUpstreamError", err)
	}

	// 2. 429 -> ErrRateLimited
	statusCode = http.StatusTooManyRequests
	if _, err := c.ComputeRoute(context.Background(), 30.0444, 31.2357, 30.0600, 31.2200); !errors.Is(err, ErrRateLimited) {
		t.Errorf("429 err = %v, want ErrRateLimited", err)
	}

	// 3. Empty routes -> ErrUpstreamError
	statusCode = http.StatusOK
	payload = map[string]any{"routes": []any{}}
	if _, err := c.ComputeRoute(context.Background(), 30.0444, 31.2357, 30.0600, 31.2200); !errors.Is(err, ErrUpstreamError) {
		t.Errorf("empty routes err = %v, want ErrUpstreamError", err)
	}

	// 4. Negative distance -> ErrUpstreamError
	payload = map[string]any{"routes": []map[string]any{{"distanceMeters": -10, "duration": "60s"}}}
	if _, err := c.ComputeRoute(context.Background(), 30.0444, 31.2357, 30.0600, 31.2200); !errors.Is(err, ErrUpstreamError) {
		t.Errorf("negative distance err = %v, want ErrUpstreamError", err)
	}

	// 5. Malformed duration -> ErrUpstreamError
	payload = map[string]any{"routes": []map[string]any{{"distanceMeters": 500, "duration": "60"}}}
	if _, err := c.ComputeRoute(context.Background(), 30.0444, 31.2357, 30.0600, 31.2200); !errors.Is(err, ErrUpstreamError) {
		t.Errorf("malformed duration err = %v, want ErrUpstreamError", err)
	}

	// 6. Invalid coordinates rejected before network call
	if _, err := c.ComputeRoute(context.Background(), math.NaN(), 31.2357, 30.0600, 31.2200); !errors.Is(err, ErrUpstreamError) {
		t.Errorf("NaN lat err = %v, want ErrUpstreamError", err)
	}
}
