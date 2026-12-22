package handlers

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/logsafe"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/store"
)

// Admin audit action names. One scheme across every service:
// "<resource>.<verb>", lower snake case. The full list is in
// docs/api/ADMIN_API.md section 10 (ADMIN-API-FIX).
const (
	auditJobSearch             = "job.search"
	auditJobView               = "job.view"
	auditJobCancel             = "job.cancel"
	auditJobCompleteStuckCOD   = "job.complete_stuck_cod"
	auditServiceHide           = "service.hide"
	auditServiceUnhide         = "service.unhide"
	auditServicePhotoRemove    = "service.photo_remove"
	auditSubscriptionActivate  = "subscription.activate"
	auditSubscriptionRevoke    = "subscription.revoke"
	auditPayoutReject          = "payout.reject"
	auditReconciliationResolve = "reconciliation.resolve"
)

// adminAuditMaxLimit caps how many records one /internal/admin-audit call
// returns; auth-service pages over the merged result.
const adminAuditMaxLimit = 1000

var adminAuditRequestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// adminAuditRequestID returns the caller's X-Request-ID when it is a safe
// token, else a fresh random id, so every record carries one.
func adminAuditRequestID(r *http.Request) string {
	if rid := strings.TrimSpace(r.Header.Get("X-Request-ID")); adminAuditRequestIDPattern.MatchString(rid) {
		return rid
	}
	return newAdminAuditID()
}

func newAdminAuditID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// recordAdminAudit stores one admin audit record in this service's own
// admin_audit collection. It runs after the action succeeded: a failed write
// is logged and shipped as ADMIN_AUDIT_WRITE_FAILED but does not undo the
// action. ShipSecurityEvent calls stay alongside it.
func (u *UserService) recordAdminAudit(r *http.Request, actorID, action, targetType, targetID, reason, details string) {
	if u.store == nil {
		return
	}
	rec := &store.AdminAuditRecord{
		ID:         newAdminAuditID(),
		Source:     "user-service",
		ActorID:    actorID,
		Action:     action,
		TargetType: targetType,
		TargetID:   targetID,
		Reason:     reason,
		Details:    details,
		RequestID:  adminAuditRequestID(r),
		CreatedAt:  time.Now().UTC(),
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Second)
	defer cancel()
	if err := u.store.AppendAdminAudit(ctx, rec); err != nil {
		logsafe.Printf("[ADMIN-AUDIT] failed to persist %s record: %v", action, err)
		u.ship(ctx, "ADMIN_AUDIT_WRITE_FAILED", actorID, "", "action="+action+" target="+targetType+":"+targetID, u.clientIP(r))
	}
}

// parseAdminAuditQuery reads the filter and limit shared by every
// /internal/admin-audit endpoint: actor_id, action, target_id, from, to
// (RFC 3339) and limit (1..1000, default 100).
func parseAdminAuditQuery(r *http.Request) (store.AdminAuditFilter, int64, bool) {
	q := r.URL.Query()
	f := store.AdminAuditFilter{
		ActorID:  strings.TrimSpace(q.Get("actor_id")),
		Action:   strings.TrimSpace(q.Get("action")),
		TargetID: strings.TrimSpace(q.Get("target_id")),
	}
	for key, dst := range map[string]**time.Time{"from": &f.From, "to": &f.To} {
		if v := strings.TrimSpace(q.Get(key)); v != "" {
			t, err := time.Parse(time.RFC3339Nano, v)
			if err != nil {
				return f, 0, false
			}
			t = t.UTC()
			*dst = &t
		}
	}
	limit := int64(100)
	if v := q.Get("limit"); v != "" {
		l, err := strconv.ParseInt(v, 10, 64)
		if err != nil || l < 1 || l > adminAuditMaxLimit {
			return f, 0, false
		}
		limit = l
	}
	return f, limit, true
}

// InternalListAdminAudit serves this service's admin audit records to
// auth-service's merged GET /admin/audit. X-Internal-Token only: the reviewer
// was already authenticated by auth-service.
// GET /users/internal/admin-audit?actor_id=&action=&target_id=&from=&to=&limit=
func (u *UserService) InternalListAdminAudit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpx.WriteJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed, use GET"})
		return
	}
	if !u.isInternal(r) {
		httpx.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	f, limit, ok := parseAdminAuditQuery(r)
	if !ok {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid filter: from/to must be RFC 3339, limit 1-1000"})
		return
	}
	records, total, err := u.store.ListAdminAudit(r.Context(), f, limit)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to query admin audit records", err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"entries": records, "total": total})
}
