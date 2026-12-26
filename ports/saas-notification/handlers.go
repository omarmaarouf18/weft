package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/ports/saas-notification/internal/store"
	"github.com/omarmaarouf18/weft/ports/saas-notification/internal/templates"
)

// maxStreamsPerTenant caps the streams one tenant holds open on this
// instance, so one identity cannot exhaust file descriptors or memory.
const maxStreamsPerTenant = 5

// maxNotificationParams bounds the params map of one notification.
const maxNotificationParams = 16

const (
	// maxReplayed caps one Last-Event-ID replay. A client that missed more
	// gets the newest ones and finds the rest in the history.
	maxReplayed = 100
	// replayTimeout bounds how long a slow store can hold back the live
	// events of a resuming stream.
	replayTimeout = 3 * time.Second
)

// heartbeatInterval is how often an open stream re-checks that its token is still
// valid (revoked or suspended users are disconnected).
var heartbeatInterval = 15 * time.Second

// Limits are the rate limiters; all deny when the limit store is missing.
type Limits struct {
	Send      *ratelimit.RateLimiter // internal dispatch, per caller IP
	Stream    *ratelimit.RateLimiter // new streams, per tenant
	AdminSend *ratelimit.RateLimiter // reviewer sends, per reviewer
}

// Notify serves the user-facing and internal notification routes.
type Notify struct {
	store    store.Store
	hub      *Hub
	identity *Identity
	limits   Limits
	origins  []string
	log      *slog.Logger

	capMu sync.Mutex
	caps  map[string]int
}

// retry formats a wait the way the original service did: whole seconds.
func retry(d time.Duration) string { return fmt.Sprintf("%.0f", d.Seconds()) }

func writeJSON(w http.ResponseWriter, status int, v any) { httpx.WriteJSON(w, status, v) }

func writeErr(w http.ResponseWriter, status int, msg string) {
	httpx.WriteJSON(w, status, map[string]string{"error": msg})
}

// authenticate resolves the Bearer token of a user route, with the messages
// clients already handle.
func (n *Notify) authenticate(r *http.Request) (Principal, int, string) {
	h := r.Header.Get("Authorization")
	if h == "" {
		return Principal{}, http.StatusUnauthorized, "authorization header required"
	}
	parts := strings.SplitN(h, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "bearer") {
		return Principal{}, http.StatusUnauthorized, "invalid authorization format, expected Bearer <token>"
	}
	token := strings.TrimSpace(parts[1])
	if token == "" {
		return Principal{}, http.StatusUnauthorized, "bearer token cannot be empty"
	}
	p, err := n.identity.Resolve(r.Context(), token)
	switch {
	case err == nil:
		return p, http.StatusOK, ""
	case errors.Is(err, errUnavailable):
		return Principal{}, http.StatusServiceUnavailable, "authentication service temporarily unavailable"
	default:
		return Principal{}, http.StatusUnauthorized, "invalid or expired token"
	}
}

// ---------------------------------------------------------------------------
// GET /notifications/stream?token=
// ---------------------------------------------------------------------------

// Stream opens a Server-Sent Events stream of the caller's notifications.
// The token is a query parameter because EventSource cannot set headers; it
// is never logged (the kit's request log omits the query string).
//
// Every notification event carries an SSE id. A client that reconnects with
// the last one in the Last-Event-ID header first receives what it missed (see
// replay), then the live events.
func (n *Notify) Stream(w http.ResponseWriter, r *http.Request) {
	if origin := r.Header.Get("Origin"); origin != "" && slices.Contains(n.origins, origin) {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Add("Vary", "Origin")
	}
	token := r.URL.Query().Get("token")
	if token == "" {
		writeErr(w, http.StatusBadRequest, "token required")
		return
	}
	p, err := n.identity.Resolve(r.Context(), token)
	switch {
	case errors.Is(err, errUnavailable):
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "service_unavailable", "message": "Authentication service is temporarily unavailable. Please try again later."})
		return
	case err != nil:
		writeErr(w, http.StatusForbidden, "invalid or inactive token")
		return
	}

	// A limiter that cannot reach its store denies with 503; a real limit hit
	// keeps the 429 body clients know. The same goes for the limiters below.
	d := n.limits.Stream.Decide("sse:" + p.TenantID)
	if d.Outcome == ratelimit.Limited {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{
			"error": "too many requests", "message": "stream registration limit exceeded; retry in " + retry(d.Wait) + " seconds"})
		return
	}
	if httpx.WriteDecision(w, r, d) {
		return
	}
	if !n.acquire(p.TenantID) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{
			"error": "too many requests", "message": "concurrent stream limit exceeded for this account"})
		return
	}
	defer n.release(p.TenantID)

	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no") // reverse proxies must not buffer the stream

	c := &client{userID: p.UserID, tenantID: p.TenantID, role: p.Role, send: make(chan []byte, clientBuffer)}
	// A stream that does not resume gets its starting cursor with the
	// connected event, so a client that drops before its first notification
	// can still resume. A resuming client keeps the cursor it sent until the
	// replay moves it forward: a connection lost in the middle of the replay
	// must not skip the rest of the gap.
	cursor, resuming := parseEventCursor(r.Header.Get("Last-Event-ID"))
	idLine := ""
	if !resuming {
		idLine = "id: " + eventCursor{at: time.Now()}.String() + "\n"
	}
	// Registered before the replay reads the store. Senders persist first and
	// broadcast second, so a notification sent around now is in the store, in
	// c.send, or in both (the loop below skips the second copy).
	unregister := n.hub.Register(c)
	defer unregister()

	// The hub is already subscribed (NewHub returns once the subscription is
	// active), so nothing published after this point is missed.
	if _, err := fmt.Fprintf(w, "event: connected\n%sdata: {\"client_id\":%q,\"role\":%q}\n\n", idLine, p.UserID, p.Role); err != nil {
		return
	}
	if err := rc.Flush(); err != nil {
		return
	}

	var replayed map[string]bool
	if resuming {
		if replayed, err = n.replay(r.Context(), w, p, cursor); err != nil {
			return
		}
		if err := rc.Flush(); err != nil {
			return
		}
	}

	tick := time.NewTicker(heartbeatInterval)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
			if n.identity.Revoked(r.Context(), p) {
				n.log.Info("stream ended: token revoked", slog.String("user_id", clean(p.UserID)))
				return
			}
		case msg, ok := <-c.send:
			if !ok {
				return
			}
			if len(replayed) > 0 && replayed[eventNotificationID(msg)] {
				continue
			}
			if _, err := w.Write(msg); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
		}
	}
}

// replay writes the notifications p missed since cursor, oldest first, and
// returns the ids it wrote. They come from the history under the same
// recipient-first scoping, without the ones the user has already read or
// dismissed (for example on another device).
//
// Replay is best effort: when the query fails the stream goes on live and the
// notifications stay available in the history. The error is only for a failed
// write, which means the client is gone.
func (n *Notify) replay(ctx context.Context, w io.Writer, p Principal, cursor eventCursor) (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, replayTimeout)
	defer cancel()
	items, err := n.store.ListUnreadSince(ctx, p.TenantID, p.UserID, []string{string(p.Role)}, cursor.at, maxReplayed)
	if err != nil {
		n.log.Warn("stream resumed without replay", slog.String("error", clean(err.Error())))
		return nil, nil
	}
	replayed := make(map[string]bool, len(items))
	for _, it := range items {
		if it.ID == cursor.id {
			continue
		}
		event, err := formatEvent(Notification{
			ID: it.ID, Type: it.Type, TenantID: it.TenantID, UserID: it.UserID, JobID: it.JobID,
			Title: it.Title, Body: it.Body, Timestamp: it.Timestamp, Params: it.Params,
		})
		if err != nil {
			n.log.Error("marshal notification", slog.String("error", err.Error()))
			continue
		}
		if _, err := w.Write(event); err != nil {
			return replayed, err
		}
		replayed[it.ID] = true
	}
	return replayed, nil
}

func (n *Notify) acquire(tenant string) bool {
	n.capMu.Lock()
	defer n.capMu.Unlock()
	if n.caps[tenant] >= maxStreamsPerTenant {
		return false
	}
	n.caps[tenant]++
	return true
}

func (n *Notify) release(tenant string) {
	n.capMu.Lock()
	defer n.capMu.Unlock()
	if n.caps[tenant] > 0 {
		n.caps[tenant]--
	}
}

// ---------------------------------------------------------------------------
// POST /notifications/send  (auth-service, user-service, chat-service)
// ---------------------------------------------------------------------------

type sendRequest struct {
	Type     string   `json:"type"`
	TenantID string   `json:"tenant_id"`
	UserID   string   `json:"user_id,omitempty"`
	UserIDs  []string `json:"user_ids,omitempty"`
	JobID    string   `json:"job_id,omitempty"`
	Global   bool     `json:"global,omitempty"`
	Title    string   `json:"title"`
	Body     string   `json:"body"`
	Roles    []Role   `json:"roles,omitempty"` // empty = every role
	// Params are named values for the AR/EN push templates. Optional:
	// without them a device with a locale gets the template only when it
	// needs no parameter, else this title and body.
	Params map[string]string `json:"params,omitempty"`
}

// Send persists a notification and delivers it to the matching streams,
// the other instances and the recipients' phones.
func (n *Notify) Send(w http.ResponseWriter, r *http.Request) {
	d := n.limits.Send.Decide(httpx.GetIP(r))
	if d.Outcome == ratelimit.Limited {
		writeErr(w, http.StatusTooManyRequests, "too many requests, locked out for "+retry(d.Wait)+" seconds")
		return
	}
	if httpx.WriteDecision(w, r, d) {
		return
	}
	var req sendRequest
	if err := decodeJSON(r.Body, &req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}
	switch {
	case req.Title == "" || req.Body == "":
		writeErr(w, http.StatusBadRequest, "title and body required")
		return
	case req.TenantID == "" && !req.Global:
		writeErr(w, http.StatusBadRequest, "tenant_id is required unless global is true")
		return
	case len(req.Params) > maxNotificationParams:
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("at most %d params", maxNotificationParams))
		return
	}
	notif := Notification{
		ID: fmt.Sprintf("notif-%d", time.Now().UnixNano()), Type: req.Type, TenantID: req.TenantID,
		UserID: req.UserID, UserIDs: req.UserIDs, JobID: req.JobID, Global: req.Global,
		Title: req.Title, Body: req.Body, Roles: req.Roles, Timestamp: time.Now().UTC(), Params: req.Params,
	}
	if notif.Type == "" {
		notif.Type = "popup"
	}
	n.persist(r, notif, notif.Roles, notif.UserID)
	n.hub.Broadcast(notif)
	writeJSON(w, http.StatusOK, map[string]any{
		"message": "notification dispatched", "notification": notif, "active_clients": n.hub.Clients(),
	})
}

// persist stores notif. A failed write is logged and the notification is
// still delivered live and over push, as before.
func (n *Notify) persist(r *http.Request, notif Notification, roles []Role, userID string) {
	rs := make([]string, len(roles))
	for i, role := range roles {
		rs[i] = string(role)
	}
	doc := &store.Notification{
		ID: notif.ID, Type: notif.Type, TenantID: notif.TenantID, UserID: userID, UserIDs: notif.UserIDs,
		JobID: notif.JobID, Global: notif.Global, Title: notif.Title, Body: notif.Body,
		Roles: rs, Timestamp: notif.Timestamp, Params: notif.Params,
	}
	if err := n.store.InsertNotification(r.Context(), doc); err != nil {
		n.log.Error("persisting notification failed", slog.String("notification", clean(notif.ID)), slog.String("error", err.Error()))
	}
}

// ---------------------------------------------------------------------------
// POST /notifications/broadcast/job-alert  (user-service)
// ---------------------------------------------------------------------------

type jobAlertRequest struct {
	TenantID    string `json:"tenant_id"`
	JobID       string `json:"job_id"`
	EmployeeID  string `json:"employee_id,omitempty"`
	ServiceName string `json:"service_name"`
	Description string `json:"description"`
}

// BroadcastJobAlert sends a New Job Alert to every role pool of a tenant.
func (n *Notify) BroadcastJobAlert(w http.ResponseWriter, r *http.Request) {
	var req jobAlertRequest
	if err := decodeJSON(r.Body, &req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}
	if req.TenantID == "" || req.JobID == "" {
		writeErr(w, http.StatusBadRequest, "tenant_id and job_id required")
		return
	}
	notif := Notification{
		ID: fmt.Sprintf("job-alert-%d", time.Now().UnixNano()), Type: "job_alert", TenantID: req.TenantID,
		UserID: req.EmployeeID, JobID: req.JobID, Title: "🆕 New Job Alert",
		Body:  fmt.Sprintf("New job %s for service %s: %s", req.JobID, req.ServiceName, req.Description),
		Roles: []Role{RoleOwner, RoleEmployee, RoleClient}, Timestamp: time.Now().UTC(),
		Params: map[string]string{"service_name": req.ServiceName},
	}
	// The stored copy has no user_id, so the alert is scoped by roles and
	// not exclusive to one employee.
	n.persist(r, notif, notif.Roles, "")
	n.hub.Broadcast(notif)
	writeJSON(w, http.StatusOK, map[string]any{
		"message": "job alert broadcast sent", "notification": notif,
		"active_clients": n.hub.Clients(), "clients_by_role": n.hub.ClientsByRole(),
	})
}

// ---------------------------------------------------------------------------
// GET /notifications/history?limit=&before=
// ---------------------------------------------------------------------------

// historyItem is the client-safe history projection: routing metadata (other
// recipients, role or global targeting) never leaves the server.
type historyItem struct {
	ID        string                    `json:"id"`
	Type      string                    `json:"type"`
	TenantID  string                    `json:"tenant_id"`
	UserID    string                    `json:"user_id,omitempty"`
	JobID     string                    `json:"job_id,omitempty"`
	EventType string                    `json:"event_type,omitempty"`
	Title     string                    `json:"title"`
	Body      string                    `json:"body"`
	Timestamp time.Time                 `json:"timestamp"`
	IsRead    bool                      `json:"is_read"`
	Params    map[string]string         `json:"params,omitempty"`
	Texts     map[string]templates.Text `json:"texts,omitempty"`
}

// History returns the caller's persisted notifications, newest first.
func (n *Notify) History(w http.ResponseWriter, r *http.Request) {
	p, status, msg := n.authenticate(r)
	if status != http.StatusOK {
		writeErr(w, status, msg)
		return
	}
	limit := 30
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 {
		limit = min(v, 100)
	}
	var before *time.Time
	if b := r.URL.Query().Get("before"); b != "" {
		if t, err := time.Parse(time.RFC3339Nano, b); err == nil {
			before = &t
		}
	}
	items, err := n.store.ListForUser(r.Context(), p.TenantID, p.UserID, []string{string(p.Role)}, limit, before)
	if err != nil {
		n.log.Error("listing notifications failed", slog.String("error", err.Error()))
		writeErr(w, http.StatusInternalServerError, "failed to list notifications")
		return
	}
	out := make([]historyItem, 0, len(items))
	for _, it := range items {
		out = append(out, historyItem{
			ID: it.ID, Type: it.Type, TenantID: it.TenantID, UserID: it.UserID, JobID: it.JobID,
			EventType: JobEventType(it.Type, it.JobID), Title: it.Title, Body: it.Body,
			Timestamp: it.Timestamp, IsRead: it.IsRead, Params: it.Params,
			Texts: templates.RenderAll(it.Type, it.Params),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"notifications": out, "has_more": len(items) == limit})
}

// userScope authenticates and returns the arguments of the store's per-user
// operations.
func (n *Notify) userScope(w http.ResponseWriter, r *http.Request) (p Principal, roles []string, ok bool) {
	p, status, msg := n.authenticate(r)
	if status != http.StatusOK {
		writeErr(w, status, msg)
		return p, nil, false
	}
	return p, []string{string(p.Role)}, true
}

// MarkRead marks one notification read for the caller.
func (n *Notify) MarkRead(w http.ResponseWriter, r *http.Request) {
	p, roles, ok := n.userScope(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeErr(w, http.StatusBadRequest, "notification id required")
		return
	}
	if err := n.store.MarkRead(r.Context(), p.TenantID, p.UserID, roles, id); err != nil {
		n.storeFailure(w, err, "failed to mark notification as read")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "notification marked as read"})
}

// ReadAll marks every notification read for the caller.
func (n *Notify) ReadAll(w http.ResponseWriter, r *http.Request) {
	p, roles, ok := n.userScope(w, r)
	if !ok {
		return
	}
	if err := n.store.MarkAllRead(r.Context(), p.TenantID, p.UserID, roles); err != nil {
		n.storeFailure(w, err, "failed to mark all notifications as read")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "all notifications marked as read"})
}

// Delete dismisses one notification for the caller.
func (n *Notify) Delete(w http.ResponseWriter, r *http.Request) {
	p, roles, ok := n.userScope(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeErr(w, http.StatusBadRequest, "notification id required")
		return
	}
	if err := n.store.Delete(r.Context(), p.TenantID, p.UserID, roles, id); err != nil {
		n.storeFailure(w, err, "failed to delete notification")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "notification deleted"})
}

// DeleteAll dismisses every notification of the caller.
func (n *Notify) DeleteAll(w http.ResponseWriter, r *http.Request) {
	p, roles, ok := n.userScope(w, r)
	if !ok {
		return
	}
	if err := n.store.DeleteAll(r.Context(), p.TenantID, p.UserID, roles); err != nil {
		n.storeFailure(w, err, "failed to delete all notifications")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "all notifications deleted"})
}

// storeFailure answers a failed store call: 404 for a notification the
// caller does not have (other users' ones look the same), else 500 with a
// fixed message.
func (n *Notify) storeFailure(w http.ResponseWriter, err error, msg string) {
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "notification not found")
		return
	}
	n.log.Error(msg, slog.String("error", err.Error()))
	writeErr(w, http.StatusInternalServerError, msg)
}

// ByJob returns the notifications sent for one job (user-service).
// GET /notifications/internal/by-job?job_id=
func (n *Notify) ByJob(w http.ResponseWriter, r *http.Request) {
	jobID := strings.TrimSpace(r.URL.Query().Get("job_id"))
	if jobID == "" {
		writeErr(w, http.StatusBadRequest, "missing job_id parameter")
		return
	}
	items, err := n.store.ListByJobID(r.Context(), jobID, 50)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to query notifications", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job_id": jobID, "notifications": items})
}
