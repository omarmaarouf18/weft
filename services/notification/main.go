// Command notification is the user inbox: notifications are stored, pushed
// live to the user's open connections, and listed later.
//
//	GET  /notifications?limit=20&before=<id>   Bearer   -> {"items":[...],"unread":n}
//	POST /notifications/{id}/read               Bearer   -> 204
//	POST /notifications/read-all                Bearer   -> 204
//	GET  /notifications/ws                      Bearer or ?token=  (WebSocket, live pushes)
//	POST /internal/notifications                service certificate  {user_id,title,body,data}
//
// Other services can also publish {user_id,title,body,data} on the
// "notifications.send" topic instead of calling the internal route.
//
// Environment (in addition to the kit's):
//
//	JWT_PUBLIC_KEYS or JWT_JWKS_URL   to verify user tokens (see jwt.VerifierKeysFromEnv)
//	WS_ORIGINS                        browser origins allowed to open the WebSocket
//	INTERNAL_CALLERS                  certificate names allowed on /internal/notifications (default: no other service)
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/omarmaarouf18/weft/kit/auth"
	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/bus"
	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/service"
	"github.com/omarmaarouf18/weft/kit/ws"
	gomongo "go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/omarmaarouf18/weft/drivers/mongo"
	"github.com/omarmaarouf18/weft/drivers/redis"
)

func main() {
	db := mongo.New(mongo.Required())
	service.Main("notification", func(s *service.Service) error { return setup(s, db.Database()) },
		service.BehindGateway(), service.With(redis.New(redis.Required()), db))
}

// Request is what callers send.
type Request struct {
	UserID string            `json:"user_id"`
	Title  string            `json:"title"`
	Body   string            `json:"body"`
	Data   map[string]string `json:"data,omitempty"`
}

func (r Request) validate() error {
	switch {
	case r.UserID == "":
		return errors.New("user_id is required")
	case strings.TrimSpace(r.Title) == "" || utf8.RuneCountInString(r.Title) > 200:
		return errors.New("title is required (at most 200 characters)")
	case utf8.RuneCountInString(r.Body) > 2000:
		return errors.New("body is at most 2000 characters")
	case len(r.Data) > 20:
		return errors.New("data has at most 20 keys")
	}
	return nil
}

// Notifier holds the handlers.
type Notifier struct {
	st  Store
	hub *ws.Hub
	svc *service.Service
	// callers names the services allowed on /internal/notifications.
	callers []string
}

// setup wires the service. The inbox lives in db (nil: in memory, dev only).
func setup(s *service.Service, db *gomongo.Database) error {
	n, jwtm, err := build(s, db)
	if err != nil {
		return err
	}
	n.routes(s, jwtm)
	return n.consume()
}

// consume delivers what other services publish on "notifications.send".
func (n *Notifier) consume(opts ...bus.SubscribeOption) error {
	return bus.SubscribeJSON(n.svc.Context(), n.svc.Bus, "notifications.send", n.svc.Name,
		func(ctx context.Context, r Request, m bus.Message) error {
			if err := r.validate(); err != nil {
				return bus.Permanent(err)
			}
			_, err := n.deliver(ctx, messageID(m), r)
			return err
		}, opts...)
}

func build(s *service.Service, db *gomongo.Database) (*Notifier, *jwt.Manager, error) {
	origins := s.Env.List("WS_ORIGINS")
	callers := internalCallers(s)
	if err := s.Env.Err(); err != nil {
		return nil, nil, err
	}
	jwtm, err := s.TokenVerifier()
	if err != nil {
		return nil, nil, err
	}
	var st Store = NewMemoryStore()
	if db != nil {
		ms, err := NewMongoStore(s.Context(), db)
		if err != nil {
			return nil, nil, err
		}
		st = ms
	}
	hub := ws.NewHub(ws.Options{PubSub: s.PubSub, AllowedOrigins: origins, Logger: s.Log})
	s.OnShutdown(func(context.Context) error { hub.Close(); return nil })
	return &Notifier{st: st, hub: hub, svc: s, callers: callers}, jwtm, nil
}

func (n *Notifier) routes(s *service.Service, jwtm *jwt.Manager) {
	user := auth.RequireUser(jwtm, auth.UserOptions{})
	wsUser := auth.RequireUser(jwtm, auth.UserOptions{AllowQueryToken: true})
	s.Handle("GET /notifications", user(http.HandlerFunc(n.list)))
	s.Handle("POST /notifications/{id}/read", user(http.HandlerFunc(n.markRead)))
	s.Handle("POST /notifications/read-all", user(http.HandlerFunc(n.markAll)))
	s.Handle("GET /notifications/ws", wsUser(http.HandlerFunc(n.socket)))
	s.Handle("POST /internal/notifications", s.ServicesOnly(n.callers...)(http.HandlerFunc(n.internalSend)))
}

// messageID is the notification id for a bus message: the same for every
// delivery of it, so a redelivery finds the notification it already stored.
// The payload is part of it because a broker that lost its data may hand out
// a message id again.
func messageID(m bus.Message) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s\n%s\n", m.Topic, m.ID)
	_, _ = h.Write(m.Data)
	u := h.Sum(nil)[:16]
	u[6] = (u[6] & 0x0f) | 0x80 // UUID version 8: derived by our own rule
	u[8] = (u[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:])
}

// deliver stores the notification under id and pushes it to the user's
// connections. Delivering an id again stores nothing new; it is pushed again,
// because the first attempt may have failed before its push.
func (n *Notifier) deliver(ctx context.Context, id string, r Request) (*Notification, error) {
	item := &Notification{ID: id, UserID: r.UserID, Title: r.Title, Body: r.Body, Data: r.Data, CreatedAt: time.Now().UTC()}
	if err := n.st.Insert(ctx, item); err != nil {
		return nil, err
	}
	b, _ := json.Marshal(map[string]any{"type": "notification", "item": item})
	if err := n.hub.SendToUser(ctx, r.UserID, b); err != nil {
		// Stored already; the user sees it on the next list.
		n.svc.Log.Warn("live push failed", "user_id", r.UserID, "error", err)
	}
	return item, nil
}

func (n *Notifier) internalSend(w http.ResponseWriter, r *http.Request) {
	var in Request
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	if err := in.validate(); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	id, err := jwt.NewUUID()
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal error", err)
		return
	}
	item, err := n.deliver(r.Context(), id, in)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal error", err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, item)
}

func (n *Notifier) list(w http.ResponseWriter, r *http.Request) {
	uid := auth.ClaimsFrom(r.Context()).UserID
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	items, err := n.st.List(r.Context(), uid, r.URL.Query().Get("before"), limit)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal error", err)
		return
	}
	unread, err := n.st.Unread(r.Context(), uid)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal error", err)
		return
	}
	if items == nil {
		items = []*Notification{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items, "unread": unread})
}

func (n *Notifier) markRead(w http.ResponseWriter, r *http.Request) {
	err := n.st.MarkRead(r.Context(), auth.ClaimsFrom(r.Context()).UserID, r.PathValue("id"))
	if errors.Is(err, errNotFound) {
		httpx.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal error", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (n *Notifier) markAll(w http.ResponseWriter, r *http.Request) {
	if err := n.st.MarkAllRead(r.Context(), auth.ClaimsFrom(r.Context()).UserID); err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal error", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (n *Notifier) socket(w http.ResponseWriter, r *http.Request) {
	c := auth.ClaimsFrom(r.Context())
	// Inbound messages are ignored: the socket is push-only.
	_ = n.hub.Serve(w, r, ws.Identity{UserID: c.UserID, TenantID: c.TenantID, SID: c.SID}, nil)
}

// internalCallers names the services INTERNAL_CALLERS allows on /internal/notifications.
// Unset, it is this service's own name, so no other service gets in:
// an empty list would mean any service of the internal CA.
func internalCallers(s *service.Service) []string {
	names := s.Env.List("INTERNAL_CALLERS")
	if len(names) == 0 {
		if !s.Config.Dev {
			s.Log.Warn("INTERNAL_CALLERS unset: /internal/notifications refuses every other service")
		}
		return []string{s.Name}
	}
	if slices.Contains(names, s.Config.GatewayIdentity) {
		s.Env.Check(errors.New("config: INTERNAL_CALLERS must not name the gateway, which carries public traffic"))
	}
	return names
}
