package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/pubsub"
	"github.com/omarmaarouf18/weft/kit/svcclient"
)

// Tickets serves the customer and reviewer ticket routes.
type Tickets struct {
	chat   *Chat
	notify *svcclient.Client
	// events carries account events to every instance (nil: this one only).
	events pubsub.Publisher
}

// maxContextRunes caps a ticket's context_id. The app sends the ticket's
// subject and description there as free text ("Job #<id> - <subject>:
// <description>"), with no length limit of its own.
const maxContextRunes = 1000

// cleanContext validates a ticket's context_id: trimmed free text up to
// maxContextRunes, with line breaks and tabs turned into spaces so a value
// stays on one line in logs and audit records. Any other control character,
// or invalid UTF-8, makes it invalid (ok is false). Empty is valid.
//
// The original accepted only ^[a-zA-Z0-9_\-.:]{1,64}$, which refused every
// ticket the saas-core app creates (#77). Its purpose, keeping newlines and
// control characters out, is kept.
func cleanContext(raw string) (string, bool) {
	if !utf8.ValidString(raw) {
		return "", false
	}
	s := strings.Map(func(r rune) rune {
		switch r {
		case '\r', '\n', '\t', '\u2028', '\u2029':
			return ' '
		}
		return r
	}, raw)
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > maxContextRunes {
		return "", false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return "", false
		}
	}
	return s, true
}

// listResponse is the shared shape of every ticket list.
type listResponse struct {
	Tickets []Ticket `json:"tickets"`
	Total   int64    `json:"total"`
	Page    int64    `json:"page"`
	Limit   int64    `json:"limit"`
}

func pageFrom(r *http.Request) Page {
	q := r.URL.Query()
	p, _ := strconv.ParseInt(q.Get("page"), 10, 64)
	l, _ := strconv.ParseInt(q.Get("limit"), 10, 64)
	return Page{Page: p, Limit: l}.normalize()
}

// user authenticates an end user's JWT (ticket routes are customer-only).
// rejectStatus is the status for a bad credential: the saas-core contract
// answers 403 on POST /chat/tickets but 401 on GET /chat/tickets/mine
// (tests/e2e/contract_chat_test.go, security_regression_test.go).
func (t *Tickets) user(w http.ResponseWriter, r *http.Request, rejectStatus int) (Caller, bool) {
	token := tokenFrom(r)
	if token == "" {
		writeErr(w, http.StatusUnauthorized, "missing token")
		return Caller{}, false
	}
	caller, err := Caller{}, error(errUnauthenticated)
	if looksLikeJWT(token) {
		caller, err = t.chat.identity.Resolve(r.Context(), clientIP(r), token)
	}
	if errors.Is(err, errUnavailable) {
		authFailure(w, r, err)
		return Caller{}, false
	}
	if err != nil {
		httpx.WriteSafeError(w, r, rejectStatus, httpx.ErrCodeInvalidToken, "invalid or expired token", nil)
		return Caller{}, false
	}
	return caller, true
}

// Create serves POST /chat/tickets {"context_id"}.
func (t *Tickets) Create(w http.ResponseWriter, r *http.Request) {
	caller, ok := t.user(w, r, http.StatusForbidden)
	if !ok {
		return
	}
	if denied(w, r, t.chat.limits.Tickets.Decide("ticket_create:"+caller.ID)) {
		return
	}
	var in struct {
		ContextID string `json:"context_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	ctxID, valid := cleanContext(in.ContextID)
	if !valid {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "invalid_context_id", "code": "invalid_context_id",
			"message": "context_id must be text of at most 1000 characters without control characters",
		})
		return
	}
	tk, err := t.chat.store.CreateTicket(r.Context(), caller.ID, ctxID)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to create ticket", err)
		return
	}
	t.chat.audit.Emit(r.Context(), "TICKET_CREATED", caller.ID, "", "created ticket "+tk.ID, httpx.GetIP(r))
	writeJSON(w, http.StatusCreated, tk)
}

// Mine serves GET /chat/tickets/mine.
func (t *Tickets) Mine(w http.ResponseWriter, r *http.Request) {
	caller, ok := t.user(w, r, http.StatusUnauthorized)
	if !ok {
		return
	}
	if denied(w, r, t.chat.limits.Tickets.Decide("tickets_mine:"+caller.ID)) {
		return
	}
	p := pageFrom(r)
	list, total, err := t.chat.store.CustomerTickets(r.Context(), caller.ID, p)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to list customer tickets", err)
		return
	}
	writeJSON(w, http.StatusOK, listResponse{Tickets: list, Total: total, Page: p.Page, Limit: p.Limit})
}

// reviewer authenticates the console's reviewer token (the console's
// certificate is checked by middleware first) and refuses someone without
// permission.
func (t *Tickets) reviewer(w http.ResponseWriter, r *http.Request, permission string) (Caller, bool) {
	c, err := t.chat.identity.Reviewer(r.Context(), clientIP(r), tokenFrom(r))
	if errors.Is(err, errUnavailable) {
		httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "Authentication service is temporarily unavailable. Please try again later.", nil)
		return Caller{}, false
	}
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "unauthorized", nil)
		return Caller{}, false
	}
	if !c.can(permission) {
		t.deny(w, r, c, permission, r.Method+" "+r.URL.Path)
		return Caller{}, false
	}
	return c, true
}

// AdminList serves GET /chat/admin/tickets?status=&search=&page=&limit=.
func (t *Tickets) AdminList(w http.ResponseWriter, r *http.Request) {
	rev, ok := t.reviewer(w, r, ticketsView)
	if !ok {
		return
	}
	p := pageFrom(r)
	status, search := strings.TrimSpace(r.URL.Query().Get("status")), strings.TrimSpace(r.URL.Query().Get("search"))
	list, total, err := t.chat.store.ListTickets(r.Context(), status, search, p)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to list tickets", err)
		return
	}
	t.chat.audit.Emit(r.Context(), "ADMIN_TICKETS_LISTED", rev.ID, "", fmt.Sprintf("listed %d tickets (status=%s)", len(list), status), httpx.GetIP(r))
	writeJSON(w, http.StatusOK, listResponse{Tickets: list, Total: total, Page: p.Page, Limit: p.Limit})
}

func readTicketBody(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
}

// transitionError maps store outcomes to the old status codes.
func transitionError(w http.ResponseWriter, r *http.Request, err error, conflictMsg string) {
	switch {
	case errors.Is(err, errNotFound):
		httpx.WriteSafeError(w, r, http.StatusNotFound, "not_found", "ticket not found", nil)
	case errors.Is(err, errNotPending), errors.Is(err, errAlreadyDone):
		httpx.WriteSafeError(w, r, http.StatusConflict, httpx.ErrCodeConflict, conflictMsg, nil)
	default:
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal server error", err)
	}
}

// Accept serves POST /chat/admin/tickets/accept {"ticket_id"}.
func (t *Tickets) Accept(w http.ResponseWriter, r *http.Request) {
	rev, ok := t.reviewer(w, r, ticketsReply)
	if !ok {
		return
	}
	var in struct {
		TicketID string `json:"ticket_id"`
	}
	_ = readTicketBody(r, &in)
	if id := strings.TrimSpace(in.TicketID); id == "" {
		writeErr(w, http.StatusBadRequest, "ticket_id is required")
		return
	}
	tk, err := t.chat.store.AcceptTicket(r.Context(), strings.TrimSpace(in.TicketID), rev.ID)
	if err != nil {
		transitionError(w, r, err, "ticket is already assigned, resolved, or not in pending status")
		return
	}
	t.systemMessage(r.Context(), tk.ID, "system", "A support agent has joined your ticket")
	params := map[string]string{"ticket_id": tk.ID, "agent_name": rev.Name}
	notified, notifyErr := t.notifyCustomer(r.Context(), tk, "ticket_assigned", "Support Agent Assigned",
		fmt.Sprintf("%s has joined your ticket (%s)", rev.Name, tk.ID), params)
	t.record(r, rev.ID, "ticket.accept", tk.ID, "", fmt.Sprintf("customer=%s notified=%t", tk.CustomerID, notified))
	t.respond(w, "ticket accepted successfully", tk, notified, notifyErr)
}

// Resolve serves POST /chat/admin/tickets/resolve {"ticket_id","resolution_note"}.
// Support can resolve only a ticket assigned to them (saas-core ADR-0033).
func (t *Tickets) Resolve(w http.ResponseWriter, r *http.Request) {
	rev, ok := t.reviewer(w, r, ticketsReply)
	if !ok {
		return
	}
	var in struct {
		TicketID       string `json:"ticket_id"`
		ResolutionNote string `json:"resolution_note"`
	}
	if err := readTicketBody(r, &in); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}
	id, note := strings.TrimSpace(in.TicketID), strings.TrimSpace(in.ResolutionNote)
	if id == "" {
		writeErr(w, http.StatusBadRequest, "ticket_id is required")
		return
	}
	if n := utf8.RuneCountInString(note); n < 1 || n > 1000 {
		writeErr(w, http.StatusBadRequest, "resolution_note is required (1-1000 characters)")
		return
	}
	tk, err := t.chat.store.ResolveTicket(r.Context(), id, note, rev.ID, !rev.can(ticketsManage))
	if errors.Is(err, errNotOwn) {
		t.deny(w, r, rev, ticketsManage, "resolve ticket "+id)
		return
	}
	if err != nil {
		transitionError(w, r, err, "ticket is already resolved or concurrently modified")
		return
	}
	t.systemMessage(r.Context(), tk.ID, "ticket_resolution", "Ticket resolved: "+note)
	notified, notifyErr := t.notifyCustomer(r.Context(), tk, "ticket_resolved", "Support Ticket Resolved",
		fmt.Sprintf("Your ticket (%s) has been resolved: %s", tk.ID, note), map[string]string{"ticket_id": tk.ID, "note": note})
	t.record(r, rev.ID, "ticket.resolve", tk.ID, note, fmt.Sprintf("customer=%s notified=%t", tk.CustomerID, notified))
	t.respond(w, "ticket resolved successfully", tk, notified, notifyErr)
}

// deny refuses a reviewer who lacks permission, with the answer saas-core
// gives.
func (t *Tickets) deny(w http.ResponseWriter, r *http.Request, rev Caller, permission, detail string) {
	t.chat.audit.Emit(r.Context(), "REVIEWER_ACTION_DENIED", rev.ID, "", detail+" needs "+permission+", reviewer is "+rev.Role, httpx.GetIP(r))
	level := levelSupport
	if permission == ticketsManage {
		level = levelManager
	}
	message := "this action needs the " + level + " level"
	if rev.Role == levelCustom {
		message = "your role does not include this"
	}
	writeJSON(w, http.StatusForbidden, map[string]string{
		"error": "insufficient_role", "code": "insufficient_role", "required_role": level, "required_permission": permission,
		"message": message,
	})
}

// Transfer serves POST /chat/admin/tickets/transfer
// {"ticket_id","assignee_id","reason"}: a manager gives an open ticket to a
// staff member, themselves included (saas-core ADR-0033). The customer is
// told that someone joined; the reason is only in the audit trail.
func (t *Tickets) Transfer(w http.ResponseWriter, r *http.Request) {
	rev, ok := t.reviewer(w, r, ticketsManage)
	if !ok {
		return
	}
	var in struct {
		TicketID   string `json:"ticket_id"`
		AssigneeID string `json:"assignee_id"`
		Reason     string `json:"reason"`
	}
	if err := readTicketBody(r, &in); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}
	id, reason := strings.TrimSpace(in.TicketID), strings.TrimSpace(in.Reason)
	if id == "" {
		writeTransferErr(w, http.StatusBadRequest, "invalid_ticket", "ticket_id is required")
		return
	}
	if n := utf8.RuneCountInString(reason); n < 1 || n > 1000 {
		writeTransferErr(w, http.StatusBadRequest, "invalid_reason", "reason is required (1-1000 characters)")
		return
	}
	to, err := t.chat.identity.Staff(r.Context(), clientIP(r), tokenFrom(r), strings.TrimSpace(in.AssigneeID))
	if errors.Is(err, errNoSuchStaff) {
		writeTransferErr(w, http.StatusBadRequest, "invalid_assignee", "assignee_id must be a staff member who can sign in")
		return
	}
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "Authentication service is temporarily unavailable. Please try again later.", nil)
		return
	}
	tk, previous, err := t.chat.store.TransferTicket(r.Context(), id, to.ID)
	switch {
	case errors.Is(err, errAlreadyDone):
		writeTransferErr(w, http.StatusConflict, "already_resolved", "the ticket is already resolved")
		return
	case errors.Is(err, errSameOwner):
		writeTransferErr(w, http.StatusConflict, "same_assignee", "the ticket is already assigned to this staff member")
		return
	case err != nil:
		transitionError(w, r, err, "")
		return
	}
	joined := "A support agent has joined your ticket"
	if previous != "" {
		t.disconnect(r.Context(), previous)
		joined = "Another support agent is now handling your ticket"
	}
	t.systemMessage(r.Context(), tk.ID, "system", joined)
	notified, notifyErr := t.notifyCustomer(r.Context(), tk, "ticket_assigned", "Support Agent Assigned",
		fmt.Sprintf("%s has joined your ticket (%s)", to.Name, tk.ID), map[string]string{"ticket_id": tk.ID, "agent_name": to.Name})
	t.record(r, rev.ID, "ticket.transfer", tk.ID, reason,
		fmt.Sprintf("to=%s from=%s customer=%s notified=%t", to.ID, previous, tk.CustomerID, notified))
	out := map[string]any{"message": "ticket transferred successfully", "ticket": tk, "customer_notified": notified,
		"assignee": staffRecord{ID: to.ID, Name: to.Name, Role: to.Role}}
	if !notified && notifyErr != "" {
		out["notify_error"] = notifyErr
	}
	writeJSON(w, http.StatusOK, out)
}

func writeTransferErr(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{"error": code, "code": code, "message": message})
}

// disconnect closes the open sockets of someone who lost a ticket: a socket
// keeps receiving a channel it once joined. The console reconnects, and is
// then refused that ticket. The event is the one saas-core publishes.
func (t *Tickets) disconnect(ctx context.Context, userID string) {
	t.chat.hub.DisconnectUser(userID, "")
	if t.events == nil {
		return
	}
	payload, err := json.Marshal(map[string]string{"action": "ACCOUNT_SUSPENDED", "user_id": userID})
	if err == nil {
		err = t.events.Publish(ctx, "account:events", payload)
	}
	if err != nil {
		t.chat.log.Error("closing the previous assignee's sockets on other instances failed", slog.String("error", err.Error()))
	}
}

func (t *Tickets) respond(w http.ResponseWriter, msg string, tk *Ticket, notified bool, notifyErr string) {
	out := map[string]any{"message": msg, "ticket": tk, "customer_notified": notified}
	if !notified && notifyErr != "" {
		out["notify_error"] = notifyErr
	}
	writeJSON(w, http.StatusOK, out)
}

// systemMessage stores and fans out a staff message in the ticket channel.
// A failure is logged: the ticket transition already happened.
func (t *Tickets) systemMessage(ctx context.Context, ticketID, typ, content string) {
	m := &Message{Channel: "ticket:" + ticketID, SenderID: "system:support", SenderUsername: "Support Team", Content: content, Type: typ}
	if err := t.chat.store.SaveMessage(ctx, m); err != nil {
		t.chat.log.Error("persist system message failed", slog.String("ticket_id", ticketID), slog.String("error", err.Error()))
		return
	}
	t.chat.publish(ctx, m)
}

// notifyCustomer asks notification-service to push to the customer. The
// returned error text is safe for the console: a status code at most.
func (t *Tickets) notifyCustomer(ctx context.Context, tk *Ticket, typ, title, body string, params map[string]string) (bool, string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := t.notify.Post(ctx, "/notifications/send", map[string]any{
		"type": typ, "global": true, "user_id": tk.CustomerID, "title": title, "body": body, "params": params,
	}, nil)
	if err == nil {
		return true, ""
	}
	t.chat.log.Warn("customer notification failed", slog.String("ticket_id", tk.ID), slog.String("error", err.Error()))
	if st := svcclient.StatusOf(err); st != 0 {
		return false, fmt.Sprintf("notification-service returned status %d", st)
	}
	return false, "failed to notify customer"
}

// record writes the admin audit trail after a successful action. A failed
// write is logged and reported as a security event but does not undo it.
func (t *Tickets) record(r *http.Request, actor, action, target, reason, details string) {
	rid := httpx.RequestIDFrom(r.Context())
	if rid == "" {
		rid = newID("")
	}
	rec := &AuditRecord{ID: newID(""), Source: "chat-service", ActorID: actor, Action: action, TargetType: "ticket",
		TargetID: target, Reason: reason, Details: details, RequestID: rid, CreatedAt: time.Now().UTC()}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Second)
	defer cancel()
	if err := t.chat.store.AppendAudit(ctx, rec); err != nil {
		t.chat.log.Error("admin audit write failed", slog.String("action", action), slog.String("error", err.Error()))
		t.chat.audit.Emit(ctx, "ADMIN_AUDIT_WRITE_FAILED", actor, "", "action="+action+" target=ticket:"+target, httpx.GetIP(r))
	}
}

// Overview serves GET /chat/internal/overview-stats. The trends are extra: a
// failure there is logged and the counts are still served.
func (t *Tickets) Overview(w http.ResponseWriter, r *http.Request) {
	open, assigned, err := t.chat.store.TicketCounts(r.Context())
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to get ticket overview stats", err)
		return
	}
	stats, err := t.chat.store.TicketTrends(r.Context(), time.Now().UTC())
	if err != nil {
		t.chat.log.Error("ticket trends failed", slog.String("error", err.Error()))
		stats = map[string]int64{}
	}
	stats["open_tickets"], stats["assigned_tickets"] = open, assigned
	writeJSON(w, http.StatusOK, stats)
}

// AuditList serves GET /chat/internal/admin-audit?actor_id=&action=&target_id=&from=&to=&limit=.
// actor_id may repeat: records of any of those reviewers match.
func (t *Tickets) AuditList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := AuditFilter{Action: strings.TrimSpace(q.Get("action")), TargetID: strings.TrimSpace(q.Get("target_id"))}
	for _, id := range q["actor_id"] {
		if id = strings.TrimSpace(id); id != "" {
			f.ActorIDs = append(f.ActorIDs, id)
		}
	}
	bad := false
	for key, dst := range map[string]**time.Time{"from": &f.From, "to": &f.To} {
		if v := strings.TrimSpace(q.Get(key)); v != "" {
			ts, err := time.Parse(time.RFC3339Nano, v)
			if err != nil {
				bad = true
				continue
			}
			ts = ts.UTC()
			*dst = &ts
		}
	}
	limit := int64(100)
	if v := q.Get("limit"); v != "" {
		l, err := strconv.ParseInt(v, 10, 64)
		if err != nil || l < 1 || l > 1000 {
			bad = true
		}
		limit = l
	}
	if bad {
		writeErr(w, http.StatusBadRequest, "invalid filter: from/to must be RFC 3339, limit 1-1000")
		return
	}
	recs, total, err := t.chat.store.ListAudit(r.Context(), f, limit)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to query admin audit records", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": recs, "total": total})
}
