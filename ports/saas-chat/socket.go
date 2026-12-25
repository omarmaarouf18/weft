package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/kit/ws"
)

// consoleSubprotocol lets the browser reviewer console send its token as the
// second Sec-WebSocket-Protocol value (browsers cannot set headers).
const consoleSubprotocol = "kyc-console-auth"

// Chat serves the WebSocket, history and location routes.
type Chat struct {
	store     Store
	identity  *Identity
	access    *Access
	hub       *ws.Hub
	audit     *httpx.Auditor
	log       *slog.Logger
	limits    Limits
	historyMx int64
}

// Limits are the Redis-backed rate limiters (a nil one denies, like one without a store).
type Limits struct {
	Connect   *ratelimit.RateLimiter // per IP, opening sockets
	Subscribe *ratelimit.RateLimiter // per user, subscribe frames
	Message   *ratelimit.RateLimiter // per user, message frames
	Tickets   *ratelimit.RateLimiter // per user, ticket create/list
}

// denied answers a request a limiter did not allow and reports whether it
// answered: 429 for a real limit hit, 503 when the limiter cannot reach its
// store. Both deny.
func denied(w http.ResponseWriter, r *http.Request, d ratelimit.Decision) bool {
	if d.Outcome == ratelimit.Limited {
		w.Header().Set("Retry-After", strconv.Itoa(int(d.Wait.Seconds())+1))
		writeErr(w, http.StatusTooManyRequests, fmt.Sprintf("too many requests, locked out for %.0f seconds", d.Wait.Seconds()))
		return true
	}
	return httpx.WriteDecision(w, r, d)
}

// frameDenied is denied for a WebSocket frame; what names the limited action.
func (c *Chat) frameDenied(conn *ws.Conn, channel, what string, d ratelimit.Decision) bool {
	switch d.Outcome {
	case ratelimit.Allow:
		return false
	case ratelimit.Limited:
		sendError(conn, channel, "rate_limited", fmt.Sprintf("%s rate limit exceeded; retry in %.0f seconds", what, d.Wait.Seconds()))
	default:
		c.log.Error("rate limiter unavailable, frame denied", "action", what, "error", d.Err)
		sendError(conn, channel, "service_unavailable", "Rate limiter is temporarily unavailable. Please try again later.")
	}
	return true
}

// authFailure answers an identity error the way the old service did:
// 503 when a dependency is down, otherwise 403 "invalid or expired token".
func authFailure(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errUnavailable) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error":   "service_unavailable",
			"message": "Authentication service is temporarily unavailable. Please try again later.",
		})
		return
	}
	httpx.WriteSafeError(w, r, http.StatusForbidden, httpx.ErrCodeInvalidToken, "invalid or expired token", nil)
}

func socketToken(r *http.Request) (token string, viaSubprotocol bool) {
	for _, h := range r.Header.Values("Sec-WebSocket-Protocol") {
		parts := strings.Split(h, ",")
		for i, p := range parts {
			if strings.TrimSpace(p) == consoleSubprotocol && i+1 < len(parts) {
				return strings.TrimSpace(parts[i+1]), true
			}
		}
	}
	return tokenFrom(r), false
}

// Socket upgrades GET /chat/ws.
func (c *Chat) Socket(w http.ResponseWriter, r *http.Request) {
	if denied(w, r, c.limits.Connect.Decide(httpx.GetIP(r))) {
		return
	}
	token, _ := socketToken(r)
	if token == "" {
		writeErr(w, http.StatusUnauthorized, "missing token")
		return
	}
	caller, err := c.identity.Resolve(r.Context(), clientIP(r), token)
	if err != nil {
		authFailure(w, r, err)
		return
	}
	_ = c.hub.Serve(w, r, ws.Identity{UserID: caller.ID}, func(conn *ws.Conn, raw []byte) {
		c.onFrame(conn, caller, raw)
	})
}

type frame struct {
	Action  string `json:"action"`
	Channel string `json:"channel,omitempty"`
	Content string `json:"content,omitempty"`
}

func send(conn *ws.Conn, v any) {
	b, _ := json.Marshal(v)
	conn.Send(b)
}

func sendError(conn *ws.Conn, channel, code, msg string) {
	m := map[string]string{"type": "error", "channel": channel, "error": code}
	if msg != "" {
		m["message"] = msg
	}
	send(conn, m)
}

// onFrame handles one client frame. It runs on the connection's read loop,
// with a bound on how long the access checks and the store may take.
func (c *Chat) onFrame(conn *ws.Conn, caller Caller, raw []byte) {
	var f frame
	if json.Unmarshal(raw, &f) != nil || f.Channel == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	switch f.Action {
	case "subscribe":
		if c.frameDenied(conn, f.Channel, "subscribe", c.limits.Subscribe.Decide(caller.ID)) {
			return
		}
		if !c.allowed(ctx, conn, caller, f.Channel) {
			return
		}
		conn.Join(f.Channel)
		send(conn, map[string]string{"type": "subscribed", "channel": f.Channel})

	case "unsubscribe":
		conn.Leave(f.Channel)
		send(conn, map[string]string{"type": "unsubscribed", "channel": f.Channel})

	case "message":
		if f.Content == "" {
			return
		}
		if c.frameDenied(conn, f.Channel, "message", c.limits.Message.Decide(caller.ID)) {
			return
		}
		if !c.allowed(ctx, conn, caller, f.Channel) {
			c.audit.Emit(ctx, "CHAT_BLOCKED", caller.ID, "", "attempted to send message to channel "+f.Channel, "")
			return
		}
		m := &Message{Channel: f.Channel, SenderID: caller.ID, SenderUsername: c.displayName(ctx, caller, f.Channel), Content: f.Content, Type: "message"}
		if err := c.store.SaveMessage(ctx, m); err != nil {
			c.log.Error("persist message failed", slog.String("channel", f.Channel), slog.String("error", err.Error()))
			sendError(conn, f.Channel, "failed to persist message", "")
			return
		}
		c.publish(ctx, m)
	}
}

// allowed checks access and tells the client why not.
func (c *Chat) allowed(ctx context.Context, conn *ws.Conn, caller Caller, channel string) bool {
	ok, err := c.access.Can(ctx, caller.ID, channel)
	if err != nil {
		sendError(conn, channel, "service_unavailable", "User service is temporarily unavailable. Please try again later.")
		return false
	}
	if !ok {
		sendError(conn, channel, "not authorized for this channel", "")
	}
	return ok
}

// displayName is the name stored with a message: staff writing in a ticket
// channel appear as "Support Team" so reviewers stay anonymous.
func (c *Chat) displayName(ctx context.Context, caller Caller, channel string) string {
	if id, ok := strings.CutPrefix(channel, "ticket:"); ok {
		if t, err := c.store.Ticket(ctx, id); err == nil && caller.ID != t.CustomerID {
			return "Support Team"
		}
	}
	return caller.Name
}

// publish delivers m to every subscriber of its channel on every instance.
func (c *Chat) publish(ctx context.Context, m *Message) {
	b, _ := json.Marshal(m)
	if err := c.hub.Broadcast(ctx, m.Channel, b); err != nil {
		c.log.Warn("fan-out failed; local subscribers were served", slog.String("channel", m.Channel), slog.String("error", err.Error()))
	}
}

// History serves GET /chat/history?channel=&limit= (oldest first).
func (c *Chat) History(w http.ResponseWriter, r *http.Request) {
	channel := r.URL.Query().Get("channel")
	if channel == "" {
		writeErr(w, http.StatusBadRequest, "channel parameter is required")
		return
	}
	token := tokenFrom(r)
	if token == "" {
		token = r.URL.Query().Get("requester_id")
	}
	if token == "" {
		writeErr(w, http.StatusBadRequest, "requester_id parameter is required")
		return
	}
	caller, err := c.identity.Resolve(r.Context(), clientIP(r), token)
	if err != nil {
		authFailure(w, r, err)
		return
	}
	ok, err := c.access.Can(r.Context(), caller.ID, channel)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "service_unavailable", "message": "User service is temporarily unavailable. Please try again later."})
		return
	}
	if !ok {
		writeErr(w, http.StatusForbidden, "not authorized for this channel")
		return
	}
	limit := int64(50)
	if l, err := strconv.ParseInt(r.URL.Query().Get("limit"), 10, 64); err == nil && l > 0 {
		limit = min(l, c.historyMx)
	}
	msgs, err := c.store.History(r.Context(), channel, limit)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to retrieve chat history", err)
		return
	}
	if msgs == nil {
		msgs = []Message{}
	}
	writeJSON(w, http.StatusOK, msgs)
}

var broadcastChannel = regexp.MustCompile(`^(job|fleet):[a-zA-Z0-9_\-]{1,128}$`)

// BroadcastLocation serves POST /chat/internal/broadcast-location (called by
// user-service, identified by its certificate): a live courier position,
// fanned out and not stored.
func (c *Chat) BroadcastLocation(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Channel    string  `json:"channel"`
		Latitude   float64 `json:"latitude"`
		Longitude  float64 `json:"longitude"`
		EmployeeID string  `json:"employee_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}
	switch {
	case in.Channel == "" || in.EmployeeID == "":
		httpx.WriteSafeError(w, r, http.StatusBadRequest, "invalid_request", "channel and employee_id are required", nil)
	case !broadcastChannel.MatchString(in.Channel):
		httpx.WriteSafeError(w, r, http.StatusBadRequest, "invalid_channel", "channel must be job:<id> or fleet:<id>", nil)
	case !validCoordinate(in.Latitude, in.Longitude):
		httpx.WriteSafeError(w, r, http.StatusBadRequest, "invalid_coordinates", "latitude must be between -90 and 90, longitude between -180 and 180", nil)
	default:
		c.publish(r.Context(), &Message{Channel: in.Channel, Type: "location_update", Latitude: &in.Latitude, Longitude: &in.Longitude, EmployeeID: in.EmployeeID})
		writeJSON(w, http.StatusOK, map[string]string{"status": "success", "message": "location broadcasted"})
	}
}

func validCoordinate(lat, lon float64) bool {
	ok := func(v, limit float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= -limit && v <= limit }
	return ok(lat, 90) && ok(lon, 180)
}
