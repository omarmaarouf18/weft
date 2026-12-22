package handlers

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/models"
)

// AdminListSubscriptions lists subscriptions globally with optional status/search filters and pagination (ADR-0023).
// GET /users/admin/subscriptions & GET /admin/subscriptions & GET /admin/subscriptions/queue
func (u *UserService) AdminListSubscriptions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	reviewer, err := u.authenticateReviewer(r)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "unauthorized", err)
		return
	}

	ctx := r.Context()
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	search := strings.TrimSpace(r.URL.Query().Get("search"))

	page := int64(1)
	if pStr := r.URL.Query().Get("page"); pStr != "" {
		if p, err := strconv.ParseInt(pStr, 10, 64); err == nil && p > 0 && p <= maxAdminPage {
			page = p
		}
	}

	limit := int64(20)
	if lStr := r.URL.Query().Get("limit"); lStr != "" {
		if l, err := strconv.ParseInt(lStr, 10, 64); err == nil && l > 0 && l <= 100 {
			limit = l
		}
	}

	subs, total, err := u.store.ListSubscriptions(ctx, status, search, page, limit)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to list subscriptions", err)
		return
	}

	u.ship(ctx, "ADMIN_SUBSCRIPTIONS_LISTED", reviewer.ID, "", fmt.Sprintf("listed %d subscriptions (total=%d, status=%s, page=%d)", len(subs), total, status, page), u.clientIP(r))

	writeJSON(w, http.StatusOK, models.AdminSubscriptionListResponse{
		Subscriptions: subs,
		Total:         int(total),
		Page:          int(page),
		Limit:         int(limit),
	})
}

// AdminSubscriptionQueue returns subscriptions waiting in pending_payment status, oldest first (ADR-0023).
// GET /users/admin/subscriptions/queue & GET /admin/subscriptions/queue
func (u *UserService) AdminSubscriptionQueue(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	reviewer, err := u.authenticateReviewer(r)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "unauthorized", err)
		return
	}

	ctx := r.Context()
	page := int64(1)
	if pStr := r.URL.Query().Get("page"); pStr != "" {
		if p, err := strconv.ParseInt(pStr, 10, 64); err == nil && p > 0 && p <= maxAdminPage {
			page = p
		}
	}

	limit := int64(20)
	if lStr := r.URL.Query().Get("limit"); lStr != "" {
		if l, err := strconv.ParseInt(lStr, 10, 64); err == nil && l > 0 && l <= 100 {
			limit = l
		}
	}

	subs, total, err := u.store.ListSubscriptionQueue(ctx, page, limit)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to list subscription queue", err)
		return
	}

	queueItems := make([]models.AdminSubscriptionQueueItem, 0, len(subs))
	for _, sub := range subs {
		item := models.AdminSubscriptionQueueItem{
			ID:             sub.ID,
			SubscriptionID: sub.ID,
			TenantID:       sub.TenantID,
			TenantName:     sub.TenantID,
			RequestedPlan:  string(models.PlanPaid),
			RequestedAt:    sub.StartedAt,
			Tier:           sub.Tier,
			Status:         string(sub.Tier),
			StartedAt:      sub.StartedAt,
			Reason:         sub.Reason,
		}
		if !sub.ExpiresAt.IsZero() {
			item.ExpiresAt = &sub.ExpiresAt
		}

		if u.authServiceURL != "" && sub.TenantID != "" {
			authURL := fmt.Sprintf("%s/auth/user?id=%s", u.authServiceURL, sub.TenantID)
			// #nosec G704 //nolint:gosec -- authServiceURL is trusted internal config
			authReq, err := http.NewRequestWithContext(ctx, http.MethodGet, authURL, nil)
			if err == nil {
				resp, err := u.authClient.Do(authReq)
				if err == nil {
					if resp.StatusCode == http.StatusOK {
						var uResp struct {
							Username    string `json:"username"`
							Name        string `json:"name"`
							CompanyName string `json:"company_name"`
							Email       string `json:"email"`
							Phone       string `json:"phone"`
						}
						if err := json.NewDecoder(resp.Body).Decode(&uResp); err == nil {
							name := uResp.Username
							if name == "" {
								name = uResp.Name
							}
							if name == "" {
								name = uResp.CompanyName
							}
							if name != "" {
								item.TenantName = name
							}
							item.OwnerContact = models.SubscriptionOwnerContact{
								Name:  name,
								Email: uResp.Email,
								Phone: uResp.Phone,
							}
						}
					}
					_ = resp.Body.Close()
				}
			}
		}

		queueItems = append(queueItems, item)
	}

	u.ship(ctx, "ADMIN_SUBSCRIPTIONS_QUEUE_VIEWED", reviewer.ID, "", fmt.Sprintf("viewed subscription queue (count=%d, total=%d, page=%d)", len(queueItems), total, page), u.clientIP(r))

	writeJSON(w, http.StatusOK, models.AdminSubscriptionQueueResponse{
		Queue:         queueItems,
		Subscriptions: queueItems,
		Total:         total,
		Page:          page,
		Limit:         limit,
	})
}

// AdminActivateSubscription activates a tenant's subscription to PlanPaid with durationDays (ADR-0023).
// POST /users/admin/subscriptions/activate & POST /admin/subscriptions/activate
func (u *UserService) AdminActivateSubscription(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	reviewer, err := u.authenticateReviewer(r)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "unauthorized", err)
		return
	}

	var req models.AdminActivateSubscriptionRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}

	tenantID := strings.TrimSpace(req.TenantID)
	subID := strings.TrimSpace(req.SubscriptionID)
	if tenantID == "" && subID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id or subscription_id is required"})
		return
	}

	ctx := r.Context()

	// F-07: Verify tenant account status via auth-service; reject if suspended
	targetTenantID := tenantID
	if targetTenantID == "" && subID != "" {
		existingSub := u.store.GetSubscriptionByID(ctx, subID)
		if existingSub != nil {
			targetTenantID = existingSub.TenantID
		}
	}

	if targetTenantID != "" {
		authURL := fmt.Sprintf("%s/auth/user?id=%s", u.authServiceURL, targetTenantID)
		// #nosec G704 //nolint:gosec -- authServiceURL is trusted internal config
		authReq, err := http.NewRequestWithContext(ctx, "GET", authURL, nil)
		if err == nil {
			authResp, err := u.authClient.Do(authReq)
			if err == nil {
				defer authResp.Body.Close()
				if authResp.StatusCode == http.StatusOK {
					var tenantUser struct {
						IsActive      bool   `json:"is_active"`
						AccountStatus string `json:"account_status"`
					}
					if err := json.NewDecoder(authResp.Body).Decode(&tenantUser); err == nil {
						if !tenantUser.IsActive || tenantUser.AccountStatus == "suspended" {
							writeJSON(w, http.StatusForbidden, map[string]string{
								"error":   "tenant_suspended",
								"message": "cannot activate subscription for a suspended tenant",
							})
							return
						}
					}
				}
			}
		}
	}

	sub, err := u.store.AdminActivateSubscription(ctx, tenantID, subID, req.DurationDays, reviewer.ID)
	if err != nil {
		if strings.Contains(err.Error(), "already active") || strings.Contains(err.Error(), "concurrently modified") {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		if strings.Contains(err.Error(), "not found") {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal server error", err)
		return
	}

	u.ship(ctx, "ADMIN_SUBSCRIPTION_ACTIVATED", reviewer.ID, sub.TenantID, fmt.Sprintf("activated paid subscription %s for tenant %s (expires=%s)", sub.ID, sub.TenantID, sub.ExpiresAt.Format("2006-01-02")), u.clientIP(r))
	u.recordAdminAudit(r, reviewer.ID, auditSubscriptionActivate, "subscription", sub.ID, "", fmt.Sprintf("tenant=%s expires=%s", sub.TenantID, sub.ExpiresAt.Format("2006-01-02")))

	writeJSON(w, http.StatusOK, map[string]any{
		"message":      "subscription activated successfully",
		"subscription": sub,
	})
}

// AdminRevokeSubscription revokes a tenant's active or pending subscription with mandatory reason (ADR-0023).
// POST /users/admin/subscriptions/revoke & POST /admin/subscriptions/revoke
func (u *UserService) AdminRevokeSubscription(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	reviewer, err := u.authenticateReviewer(r)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "unauthorized", err)
		return
	}

	var req models.AdminRevokeSubscriptionRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}

	tenantID := strings.TrimSpace(req.TenantID)
	subID := strings.TrimSpace(req.SubscriptionID)
	if tenantID == "" && subID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id or subscription_id is required"})
		return
	}

	reason := strings.TrimSpace(req.Reason)
	if len(reason) < 1 || len(reason) > 1000 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reason is required (1-1000 characters)"})
		return
	}

	ctx := r.Context()
	sub, err := u.store.AdminRevokeSubscription(ctx, tenantID, subID, reason, reviewer.ID)
	if err != nil {
		if strings.Contains(err.Error(), "not found") || strings.Contains(err.Error(), "not active") || strings.Contains(err.Error(), "concurrently modified") {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal server error", err)
		return
	}

	u.ship(ctx, "ADMIN_SUBSCRIPTION_REVOKED", reviewer.ID, sub.TenantID, fmt.Sprintf("revoked subscription %s for tenant %s: reason=%s", sub.ID, sub.TenantID, reason), u.clientIP(r))
	u.recordAdminAudit(r, reviewer.ID, auditSubscriptionRevoke, "subscription", sub.ID, reason, "tenant="+sub.TenantID)

	writeJSON(w, http.StatusOK, map[string]any{
		"message":      "subscription revoked successfully",
		"subscription": sub,
	})
}
