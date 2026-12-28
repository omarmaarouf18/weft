package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/kit/svcclient"
	"github.com/omarmaarouf18/weft/ports/saas-notification/internal/store"
)

// Allowed in-app deep links (orders, jobs, plans, verification, tickets).
var (
	orderDeepLink  = regexp.MustCompile(`^/(orders|jobs)/([a-zA-Z0-9_\-\.:]{1,64})$`)
	ticketDeepLink = regexp.MustCompile(`^/tickets(?:/([a-zA-Z0-9_\-\.:]{1,64}))?$`)
	planDeepLink   = regexp.MustCompile(`^/(plan|plans|subscriptions|subscription)$`)
	verifyDeepLink = regexp.MustCompile(`^/(verification|kyc|kyb|kye)$`)
)

// validDeepLink accepts an empty link and the internal routes above; free
// URLs, scheme injection and dot segments are refused.
func validDeepLink(link string) bool {
	link = strings.TrimSpace(link)
	if link == "" {
		return true
	}
	// Only a path that starts with a single slash is a route: that refuses
	// every URL scheme (javascript:, data:, vbscript:, https:) at once.
	if strings.Contains(link, "://") || strings.HasPrefix(link, "//") || !strings.HasPrefix(link, "/") {
		return false
	}
	dotted := func(id string) bool { return id == "." || id == ".." || strings.Contains(id, "..") }
	if m := orderDeepLink.FindStringSubmatch(link); len(m) == 3 {
		return !dotted(m[2])
	}
	if m := ticketDeepLink.FindStringSubmatch(link); len(m) == 2 {
		return m[1] == "" || !dotted(m[1])
	}
	return planDeepLink.MatchString(link) || verifyDeepLink.MatchString(link)
}

// Admin serves the reviewer console's notification routes. The console's
// certificate is checked by the route guard; the operator is the reviewer
// token in X-Reviewer-Token, verified at auth-service.
type Admin struct {
	*Notify
	auth  *svcclient.Client
	audit *httpx.Auditor
	ctx   context.Context // ends the background fan-out at shutdown
}

type textBilingual struct {
	AR string `json:"ar"`
	EN string `json:"en"`
}

type adminSendRequest struct {
	IdempotencyKey      string              `json:"idempotency_key,omitempty"`
	Reason              string              `json:"reason"`
	Audience            store.AdminAudience `json:"audience"`
	Title               textBilingual       `json:"title"`
	TitleAR             string              `json:"title_ar,omitempty"`
	TitleEN             string              `json:"title_en,omitempty"`
	Body                textBilingual       `json:"body"`
	BodyAR              string              `json:"body_ar,omitempty"`
	BodyEN              string              `json:"body_en,omitempty"`
	DeepLink            string              `json:"deep_link,omitempty"`
	DryRun              bool                `json:"dry_run,omitempty"`
	TestUserID          string              `json:"test_user_id,omitempty"`
	ConfirmAudienceSize int                 `json:"confirm_audience_size,omitempty"`
}

type audienceResult struct {
	UserIDs []string `json:"user_ids"`
	Total   int      `json:"total"`
	Page    int      `json:"page"`
	Limit   int      `json:"limit"`
}

func (a *Admin) lookupAudience(ctx context.Context, aud store.AdminAudience, page, limit int) (*audienceResult, error) {
	var res audienceResult
	err := a.auth.Post(ctx, "/auth/internal/audience-lookup", map[string]any{
		"kind": aud.Kind, "user_id": aud.UserID, "email": aud.Email, "phone": aud.Phone,
		"role": aud.Role, "tenant_id": aud.TenantID, "page": page, "limit": limit,
	}, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// reviewer authenticates the reviewer token of r, answering 401 itself. It
// passes on the browser address the console reports, which the route's
// certificate guard vouches for, and never X-Forwarded-For or X-Real-IP.
func (a *Admin) reviewer(w http.ResponseWriter, r *http.Request) (Reviewer, bool) {
	rv, err := a.identity.reviewer(r.Context(), strings.TrimSpace(r.Header.Get("X-Reviewer-Token")), r.Header.Get(consoleClientIPHeader))
	switch {
	case err == nil:
		return rv, true
	case errors.Is(err, errUnavailable):
		httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "authentication service temporarily unavailable", err)
	default:
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "unauthorized", err)
	}
	return Reviewer{}, false
}

func adminError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": code, "code": code, "message": msg})
}

// Send queues an admin announcement.
// POST /admin/notifications/send (also /notifications/admin/send)
func (a *Admin) Send(w http.ResponseWriter, r *http.Request) {
	reviewer, ok := a.reviewer(w, r)
	if !ok {
		return
	}
	var req adminSendRequest
	if err := decodeJSON(r.Body, &req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid JSON body", err)
		return
	}

	// 1. Mandatory reason (1-1000 chars).
	reason := strings.TrimSpace(req.Reason)
	if len(reason) < 1 || len(reason) > 1000 {
		adminError(w, http.StatusBadRequest, "invalid_reason", "reason is required and must be between 1 and 1000 characters")
		return
	}
	// 2. Titles and bodies in Arabic and English.
	first := func(vs ...string) string {
		for _, v := range vs {
			if v = strings.TrimSpace(v); v != "" {
				return v
			}
		}
		return ""
	}
	titleAR, titleEN := first(req.Title.AR, req.TitleAR), first(req.Title.EN, req.TitleEN)
	if titleAR == "" || titleEN == "" || len(titleAR) > 120 || len(titleEN) > 120 {
		adminError(w, http.StatusBadRequest, "invalid_title", "both Arabic and English titles are required (max 120 chars)")
		return
	}
	bodyAR, bodyEN := first(req.Body.AR, req.BodyAR), first(req.Body.EN, req.BodyEN)
	if bodyAR == "" || bodyEN == "" || len(bodyAR) > 1000 || len(bodyEN) > 1000 {
		adminError(w, http.StatusBadRequest, "invalid_body", "both Arabic and English bodies are required (max 1000 chars)")
		return
	}
	// 3. Deep link.
	deepLink := strings.TrimSpace(req.DeepLink)
	if deepLink != "" && !validDeepLink(deepLink) {
		adminError(w, http.StatusBadRequest, "invalid_deep_link", "deep link must be an allowed internal route (e.g. /orders/{id}, /plan, /verification)")
		return
	}
	// 4. Audience kind.
	kind := strings.ToLower(strings.TrimSpace(req.Audience.Kind))
	if kind != "user" && kind != "role" && kind != "tenant" && kind != "everyone" {
		adminError(w, http.StatusBadRequest, "invalid_audience", "audience kind must be one of: user, role, tenant, everyone")
		return
	}
	req.Audience.Kind = kind

	// 5. Idempotent replay.
	if req.IdempotencyKey != "" {
		if existing, err := a.store.GetAdminNotificationSendByIdempotencyKey(r.Context(), req.IdempotencyKey); err == nil && existing != nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"job_id": existing.ID, "status": existing.Status, "audience_size": existing.AudienceSize,
				"message": "idempotent replay of existing send job", "send": existing,
			})
			return
		}
	}

	// 6. Audience size, resolved by auth-service.
	ctx := r.Context()
	lookup, err := a.lookupAudience(ctx, req.Audience, 1, 1)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to resolve audience", err)
		return
	}
	size := lookup.Total
	isTest := req.TestUserID != ""
	if isTest {
		size = 1
	}

	// 7. Dry run.
	if req.DryRun {
		writeJSON(w, http.StatusOK, map[string]any{"dry_run": true, "audience_size": size, "audience": req.Audience})
		return
	}
	// 8. Confirmation for "everyone" or an audience of 1000 or more.
	if !isTest && (kind == "everyone" || size >= 1000) && (req.ConfirmAudienceSize <= 0 || req.ConfirmAudienceSize != size) {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "confirmation_required", "code": "confirmation_required",
			"message": fmt.Sprintf("confirmation required: confirm_audience_size (%d) must match resolved audience size (%d)",
				req.ConfirmAudienceSize, size),
			"resolved_audience_size": size,
		})
		return
	}
	// 9. Per reviewer: 5 sends per hour.
	d := a.limits.AdminSend.Decide("admin_notif_send:" + reviewer.ID)
	if d.Outcome == ratelimit.Limited {
		adminError(w, http.StatusTooManyRequests, "rate_limit_exceeded",
			"rate limit exceeded: max 5 sends per hour, retry in "+retry(d.Wait)+" seconds")
		return
	}
	if httpx.WriteDecision(w, r, d) {
		return
	}

	// 10. Audit trail.
	a.audit.Emit(ctx, "ADMIN_NOTIFICATION_SENT", reviewer.ID, "",
		fmt.Sprintf("sent admin notification to audience kind=%s size=%d test=%v reason=%q", kind, size, isTest, reason),
		httpx.GetIP(r))

	// 11. The send record.
	jobID := fmt.Sprintf("send-%d", time.Now().UnixNano())
	now := time.Now().UTC()
	job := &store.AdminNotificationSend{
		ID: jobID, IdempotencyKey: req.IdempotencyKey, ReviewerID: reviewer.ID, ReviewerName: reviewer.Name,
		Reason: reason, Audience: req.Audience, TitleAR: titleAR, TitleEN: titleEN, BodyAR: bodyAR, BodyEN: bodyEN,
		DeepLink: deepLink, Status: store.SendStatusQueued, AudienceSize: size, CreatedAt: now, UpdatedAt: now,
	}
	if err := a.store.CreateAdminNotificationSend(ctx, job); err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to record send job", err)
		return
	}
	a.recordAudit(r, reviewer.ID, "notification.send", "notification_send", jobID, reason,
		fmt.Sprintf("audience=%s size=%d test=%t", kind, size, isTest))

	// 12. Fan-out in the background; it outlives the request.
	go a.fanOut(job, isTest, req.TestUserID)

	writeJSON(w, http.StatusAccepted, map[string]any{
		"job_id": jobID, "status": string(store.SendStatusQueued), "audience_size": size,
		"message": "admin notification queued for delivery",
	})
}

// fanOut delivers job to its audience, 500 users per page, and records the
// outcome. It stops when the service shuts down.
func (a *Admin) fanOut(job *store.AdminNotificationSend, isTest bool, testUserID string) {
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Minute)
	defer cancel()
	progress := func(st store.AdminNotificationSendStatus, sent, failed int) {
		if err := a.store.UpdateAdminNotificationSendProgress(ctx, job.ID, st, sent, failed, ""); err != nil {
			a.log.Warn("updating send progress failed", slog.String("send", job.ID), slog.String("error", err.Error()))
		}
	}
	progress(store.SendStatusSending, 0, 0)

	sent, failed := 0, 0
	dispatch := func(uid string) {
		if uid == "" {
			return
		}
		notif := Notification{
			ID: fmt.Sprintf("notif-%d-%s", time.Now().UnixNano(), uid), Type: "admin_announcement", UserID: uid,
			Title: job.TitleEN, Body: job.BodyEN, Timestamp: time.Now().UTC(),
			Params: map[string]string{
				"title_ar": job.TitleAR, "body_ar": job.BodyAR, "title_en": job.TitleEN, "body_en": job.BodyEN,
				"deep_link": job.DeepLink,
			},
		}
		doc := &store.Notification{
			ID: notif.ID, Type: notif.Type, UserID: uid, Title: notif.Title, Body: notif.Body,
			Params: notif.Params, Timestamp: notif.Timestamp, CreatedAt: notif.Timestamp,
		}
		if err := a.store.InsertNotification(ctx, doc); err != nil {
			a.log.Warn("persisting announcement failed", slog.String("user_id", clean(uid)), slog.String("error", clean(err.Error())))
		}
		a.hub.Broadcast(notif)
		sent++
	}

	if isTest {
		dispatch(testUserID)
	} else {
		const limit = 500
		for page := 1; ; page++ {
			res, err := a.lookupAudience(ctx, job.Audience, page, limit)
			if err != nil {
				a.log.Warn("audience lookup failed", slog.Int("page", page), slog.String("error", err.Error()))
				failed += limit
				break
			}
			if len(res.UserIDs) == 0 {
				break
			}
			for _, uid := range res.UserIDs {
				dispatch(uid)
			}
			if len(res.UserIDs) < limit || sent >= res.Total {
				break
			}
		}
	}
	status := store.SendStatusDone
	if sent == 0 && failed > 0 {
		status = store.SendStatusFailed
	}
	progress(status, sent, failed)
}

// List returns the send jobs, newest first.
// GET /admin/notifications/sends (also /notifications/admin/sends)
func (a *Admin) List(w http.ResponseWriter, r *http.Request) {
	reviewer, ok := a.reviewer(w, r)
	if !ok {
		return
	}
	// A limit above 100 means 100 here, not the default: the console relies on it.
	p := httpx.PageFrom(r, 20, 0)
	page, limit := p.Page, min(p.Limit, 100)
	sends, total, err := a.store.ListAdminNotificationSends(r.Context(), page, limit)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to list send jobs", err)
		return
	}
	a.audit.Emit(r.Context(), "ADMIN_NOTIFICATION_SENDS_LISTED", reviewer.ID, "",
		fmt.Sprintf("listed admin notification sends page=%d limit=%d total=%d", page, limit, total), httpx.GetIP(r))
	writeJSON(w, http.StatusOK, map[string]any{"sends": sends, "total": total, "page": page, "limit": limit})
}

// Get returns one send job.
// GET /admin/notifications/sends/{id} (also /notifications/admin/sends/{id})
func (a *Admin) Get(w http.ResponseWriter, r *http.Request) {
	reviewer, ok := a.reviewer(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeErr(w, http.StatusBadRequest, "send job id is required")
		return
	}
	send, err := a.store.GetAdminNotificationSendByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "send job not found")
			return
		}
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to fetch send job", err)
		return
	}
	a.audit.Emit(r.Context(), "ADMIN_NOTIFICATION_SEND_VIEWED", reviewer.ID, "",
		"viewed admin notification send job "+id, httpx.GetIP(r))
	writeJSON(w, http.StatusOK, send)
}

// ---------------------------------------------------------------------------
// Admin audit trail
// ---------------------------------------------------------------------------

// adminAuditMaxLimit caps how many records one audit call returns;
// auth-service pages over the merged result.
const adminAuditMaxLimit = 1000

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// requestID is the caller's X-Request-ID when it is a safe token, else a
// fresh random id, so every audit record carries one.
func requestID(r *http.Request) string {
	if rid := strings.TrimSpace(r.Header.Get("X-Request-ID")); requestIDPattern.MatchString(rid) {
		return rid
	}
	return newAuditID()
}

func newAuditID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// recordAudit stores one record in this service's admin_audit collection.
// It runs after the action succeeded: a failed write is logged and shipped as
// ADMIN_AUDIT_WRITE_FAILED but does not undo the action.
func (a *Admin) recordAudit(r *http.Request, actorID, action, targetType, targetID, reason, details string) {
	rec := &store.AdminAuditRecord{
		ID: newAuditID(), Source: "notification-service", ActorID: actorID, Action: action,
		TargetType: targetType, TargetID: targetID, Reason: reason, Details: details,
		RequestID: requestID(r), CreatedAt: time.Now().UTC(),
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Second)
	defer cancel()
	if err := a.store.AppendAdminAudit(ctx, rec); err != nil {
		a.log.Error("persisting admin audit record failed", slog.String("action", action), slog.String("error", err.Error()))
		a.audit.Emit(ctx, "ADMIN_AUDIT_WRITE_FAILED", actorID, "", "action="+action+" target="+targetType+":"+targetID, httpx.GetIP(r))
	}
}

// parseAuditQuery reads the filter and limit of the audit endpoint: actor_id,
// action, target_id, from, to (RFC 3339) and limit (1..1000, default 100).
func parseAuditQuery(r *http.Request) (store.AdminAuditFilter, int64, bool) {
	q := r.URL.Query()
	f := store.AdminAuditFilter{
		ActorID: strings.TrimSpace(q.Get("actor_id")), Action: strings.TrimSpace(q.Get("action")),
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

// AuditList serves this service's admin audit records to auth-service's
// merged GET /admin/audit. The reviewer was already authenticated there; the
// route guard admits auth-service only.
// GET /notifications/internal/admin-audit?actor_id=&action=&target_id=&from=&to=&limit=
func (n *Notify) AuditList(w http.ResponseWriter, r *http.Request) {
	f, limit, ok := parseAuditQuery(r)
	if !ok {
		writeErr(w, http.StatusBadRequest, "invalid filter: from/to must be RFC 3339, limit 1-1000")
		return
	}
	records, total, err := n.store.ListAdminAudit(r.Context(), f, limit)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to query admin audit records", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": records, "total": total})
}
