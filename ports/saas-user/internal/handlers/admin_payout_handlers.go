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

// maxAdminPage bounds the page number of the admin list routes. A larger value
// is ignored like any other invalid one (page 1), so (page-1)*limit cannot
// overflow into a negative skip that MongoDB rejects, and the page fits an int
// on every platform.
const maxAdminPage = 100000

// AdminListPayouts lists payout requests across all tenants with optional status filter and pagination.
// GET /users/admin/payouts & GET /admin/payouts
func (u *UserService) AdminListPayouts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	reviewer, err := u.authenticateReviewer(r)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "unauthorized", err)
		return
	}

	status := strings.TrimSpace(r.URL.Query().Get("status"))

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

	ctx := r.Context()
	payouts, total, err := u.store.AdminListPayoutRequests(ctx, status, page, limit)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal server error", err)
		return
	}

	u.ship(ctx, "ADMIN_PAYOUTS_LISTED", reviewer.ID, "", fmt.Sprintf("listed %d payouts status=%q page=%d limit=%d total=%d", len(payouts), status, page, limit, total), u.clientIP(r))

	writeJSON(w, http.StatusOK, models.AdminPayoutListResponse{
		Payouts: payouts,
		Total:   int(total),
		Page:    int(page),
		Limit:   int(limit),
	})
}

// AdminRejectPayoutRequest rejects a requested payout with mandatory reason, restores wallet balance, and writes refund ledger entry.
// POST /users/admin/payouts/reject & POST /admin/payouts/reject
func (u *UserService) AdminRejectPayoutRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	reviewer, err := u.authenticateReviewer(r)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "unauthorized", err)
		return
	}

	var req models.AdminRejectPayoutRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}

	payoutID := strings.TrimSpace(req.PayoutID)
	if payoutID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "payout_id is required"})
		return
	}

	reason := strings.TrimSpace(req.Reason)
	if len(reason) < 1 || len(reason) > 1000 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reason is required (1-1000 characters)"})
		return
	}

	ctx := r.Context()
	err = u.store.RejectPayoutRequest(ctx, payoutID, reason)
	if err != nil {
		if strings.Contains(err.Error(), "not found") || strings.Contains(err.Error(), "not in requested state") {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to reject payout", err)
		return
	}

	u.ship(ctx, "ADMIN_PAYOUT_REJECTED", reviewer.ID, "", fmt.Sprintf("rejected payout %s: %s", payoutID, reason), u.clientIP(r))
	u.recordAdminAudit(r, reviewer.ID, auditPayoutReject, "payout", payoutID, reason, "")

	writeJSON(w, http.StatusOK, map[string]any{
		"message":   "payout request rejected",
		"payout_id": payoutID,
	})
}
