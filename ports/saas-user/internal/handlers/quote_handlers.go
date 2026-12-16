package handlers

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/models"
)

const quoteLimitPerMin = 20

func (u *UserService) quoteRateLimiter() *ratelimit.RateLimiter {
	if u == nil || u.limits == nil {
		return nil
	}
	return ratelimit.NewRateLimiter(u.limits, quoteLimitPerMin, 1*time.Minute, "user:quote")
}

// QuoteJob handles POST /users/jobs/quote for authenticated customers, returning
// the road-distance (or straight-line estimate) fare computed by priceTrip
// without storing or caching any quote or route result.
func (u *UserService) QuoteJob(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}

	tokenStr := httpx.BearerToken(r)
	var resolvedUserID string
	if tokenStr != "" {
		uid, err := u.resolveTokenWithRole(r.Context(), tokenStr, "user", "customer")
		if err != nil {
			if strings.Contains(err.Error(), "role mismatch") {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
				return
			}
			httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
			return
		}
		resolvedUserID = uid
	}

	var req models.QuoteJobRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}

	if resolvedUserID == "" {
		bodyToken := strings.TrimSpace(req.UserToken)
		if bodyToken == "" {
			bodyToken = strings.TrimSpace(req.UserID)
		}
		if bodyToken == "" {
			httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "authorization token required", nil)
			return
		}
		uid, err := u.resolveTokenWithRole(r.Context(), bodyToken, "user", "customer")
		if err != nil {
			if strings.Contains(err.Error(), "role mismatch") {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
				return
			}
			httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
			return
		}
		resolvedUserID = uid
	}

	if limiter := u.quoteRateLimiter(); limiter != nil {
		if limited, remaining := limiter.CheckAndRecord(resolvedUserID); limited {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{
				"error": fmt.Sprintf("too many requests, locked out for %.0f seconds", math.Ceil(remaining.Seconds())),
				"code":  errCodeGeoRateLimitedClient,
			})
			return
		}
	}

	if strings.TrimSpace(req.ServiceID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "service_id is required"})
		return
	}
	if !isValidCoordinate(req.Location.Latitude, req.Location.Longitude) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "invalid_coordinates",
			"message": "Latitude must be between -90 and 90, and Longitude must be between -180 and 180",
		})
		return
	}
	if req.Destination == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "invalid_coordinates",
			"message": "destination is required",
		})
		return
	}
	if !isValidCoordinate(req.Destination.Latitude, req.Destination.Longitude) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "invalid_coordinates",
			"message": "Destination Latitude must be between -90 and 90, and Longitude must be between -180 and 180",
		})
		return
	}

	ctx := r.Context()
	svc := u.store.GetServiceByID(ctx, req.ServiceID)
	if svc == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "service not found"})
		return
	}

	// ADR-0024: reject quotes against a closed tenant with the exact same 402
	// service_unavailable payload as TrackJob.
	if u.rejectIfTenantClosed(w, r, svc.TenantID, resolvedUserID) {
		return
	}

	tp := u.priceTrip(ctx, svc, req.Location, *req.Destination)
	writeJSON(w, http.StatusOK, models.QuoteJobResponse{
		Price:          tp.Price,
		DistanceKM:     tp.DistanceKM,
		DurationMin:    tp.DurationMin,
		DistanceSource: tp.DistanceSource,
		SuggestedPrice: tp.SuggestedPrice,
		MinPrice:       tp.MinPrice,
		MaxPrice:       tp.MaxPrice,
	})
}
