// Command orders is a complete example service built on the kit: public
// routes behind the gateway with end-user JWT auth, an internal route for
// other services, MongoDB persistence (in-memory in dev), tenant-scoped
// storage (see tenantID), and events on the
// bus in both directions.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth"
	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/bus"
	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/service"
	"go.mongodb.org/mongo-driver/v2/bson"
	gomongo "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/omarmaarouf18/weft/drivers/mongo"
	"github.com/omarmaarouf18/weft/drivers/redis"
)

func main() {
	// Drivers are the only infrastructure-specific lines: MongoDB holds the
	// orders, Redis provides the event bus, revocation store, pub/sub and
	// rate-limit store. Swap them without touching the handlers.
	db := mongo.New(mongo.Required())
	service.Main("orders", func(s *service.Service) error { return setup(s, db.Database()) },
		service.BehindGateway(), service.With(redis.New(redis.Required()), db))
}

// Order is the stored document. TenantID is set from the caller's token by the
// store and is never taken from a request body.
type Order struct {
	ID        string    `json:"id" bson:"_id"`
	TenantID  string    `json:"tenant_id" bson:"tenant_id"`
	UserID    string    `json:"user_id" bson:"user_id"`
	Item      string    `json:"item" bson:"item"`
	CreatedAt time.Time `json:"created_at" bson:"created_at"`
}

// OrderCreated is published on "orders.created".
type OrderCreated struct {
	OrderID string `json:"order_id"`
	UserID  string `json:"user_id"`
}

// UserDeleted is consumed from "users.deleted".
type UserDeleted struct {
	UserID string `json:"user_id"`
}

// setup wires the routes and the consumer. Orders live in db (nil: in
// memory, dev only).
func setup(s *service.Service, db *gomongo.Database) error {
	jwtm, err := s.TokenVerifier() // JWT_PUBLIC_KEYS or JWT_JWKS_URL
	if err != nil {
		return err
	}
	if err := s.Env.Err(); err != nil {
		return err
	}

	var st store = newMemStore()
	if db != nil {
		st = &mongoStore{c: db.Collection("orders")}
	}
	h := &handlers{s: s, st: st}

	user := auth.RequireUser(jwtm, auth.UserOptions{})
	s.Handle("POST /orders", user(http.HandlerFunc(h.create)))
	s.Handle("GET /orders", user(http.HandlerFunc(h.list)))
	s.Handle("GET /orders/{id}", user(http.HandlerFunc(h.get)))
	// Name the services that may call: with no name, any service of the CA may.
	s.Handle("GET /internal/orders/{id}", s.ServicesOnly(s.Env.List("INTERNAL_CALLERS", "billing")...)(http.HandlerFunc(h.internalGet)))

	return bus.SubscribeJSON(s.Context(), s.Bus, "users.deleted", s.Name,
		func(ctx context.Context, ev UserDeleted, _ bus.Message) error {
			return st.deleteByUser(ctx, ev.UserID)
		})
}

type handlers struct {
	s  *service.Service
	st store
}

// tenantID is the tenant a query is confined to. It is the first argument of
// every store method that reads or writes orders, so a query without a tenant
// cannot be written, and a reviewer can check the pattern by reading the
// store interface. See docs/SECURITY.md, "Tenant isolation".
type tenantID string

// tenantOf returns the tenant of the verified token. It comes only from the
// token, never from the path, query or body of a public route. A single-tenant
// deployment (like the compose stack, whose auth issues no tenant_id) has the
// empty tenant for everyone; the scoping then changes nothing, and in a
// multi-tenant deployment a token without a tenant sees only orders stored
// without one, never another tenant's. A service that must refuse tokens
// without a tenant says so here (return false after a 403).
func tenantOf(w http.ResponseWriter, r *http.Request) (tenantID, bool) {
	c := auth.ClaimsFrom(r.Context())
	if c == nil { // RequireUser guarantees claims; this only guards a wiring mistake
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "unauthorized", nil)
		return "", false
	}
	return tenantID(c.TenantID), true
}

func (h *handlers) create(w http.ResponseWriter, r *http.Request) {
	t, ok := tenantOf(w, r)
	if !ok {
		return
	}
	c := auth.ClaimsFrom(r.Context())
	var in struct {
		Item string `json:"item"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Item == "" {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "item is required", err)
		return
	}
	id, _ := jwt.NewUUID()
	o := Order{ID: id, UserID: c.UserID, Item: in.Item, CreatedAt: time.Now().UTC()}
	if err := h.st.insert(r.Context(), t, &o); err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "could not save order", err)
		return
	}
	if _, err := h.s.Publish(r.Context(), "orders.created", OrderCreated{OrderID: o.ID, UserID: o.UserID}, bus.WithKey(o.ID)); err != nil {
		// The order is saved; a missed event is logged, not surfaced. For
		// guaranteed delivery use an outbox collection drained by a worker.
		h.s.Log.Error("publish orders.created failed", "order_id", o.ID, "error", err)
	}
	httpx.WriteJSON(w, http.StatusCreated, o)
}

func (h *handlers) list(w http.ResponseWriter, r *http.Request) {
	t, ok := tenantOf(w, r)
	if !ok {
		return
	}
	p := httpx.PageFrom(r, 20, 100)
	orders, total, err := h.st.list(r.Context(), t, auth.ClaimsFrom(r.Context()).UserID, p)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal error", err)
		return
	}
	httpx.WritePage(w, orders, total, p)
}

func (h *handlers) get(w http.ResponseWriter, r *http.Request) {
	t, ok := tenantOf(w, r)
	if !ok {
		return
	}
	o, err := h.st.get(r.Context(), t, r.PathValue("id"))
	// Another tenant's order does not exist for this caller (the store never
	// returns it). Another user's order in the same tenant is reported as
	// missing too, never as forbidden.
	if errors.Is(err, errNotFound) || (err == nil && o.UserID != auth.ClaimsFrom(r.Context()).UserID) {
		httpx.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal error", err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, o)
}

// internalGet serves other services. There is no end-user token on this route,
// so the calling service says which tenant it acts for (tenant_id, empty for a
// single-tenant deployment); it is still part of every query.
func (h *handlers) internalGet(w http.ResponseWriter, r *http.Request) {
	t := tenantID(r.URL.Query().Get("tenant_id"))
	o, err := h.st.get(r.Context(), t, r.PathValue("id"))
	if errors.Is(err, errNotFound) {
		httpx.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal error", err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, o)
}

var errNotFound = errors.New("not found")

// store is the only way to reach orders. Every method that reads or writes
// orders takes the tenant first; there is no unscoped read. deleteByUser
// serves the users.deleted event, whose user ids are unique across tenants.
type store interface {
	insert(ctx context.Context, t tenantID, o *Order) error
	get(ctx context.Context, t tenantID, id string) (Order, error)
	list(ctx context.Context, t tenantID, userID string, p httpx.Page) ([]Order, int64, error)
	deleteByUser(ctx context.Context, userID string) error
}

type mongoStore struct{ c *gomongo.Collection }

func (m *mongoStore) insert(ctx context.Context, t tenantID, o *Order) error {
	o.TenantID = string(t)
	_, err := m.c.InsertOne(ctx, o)
	return err
}

func (m *mongoStore) get(ctx context.Context, t tenantID, id string) (Order, error) {
	var o Order
	// $eq makes both values literals to compare with, never query operators,
	// whatever a caller put in the path or the tenant_id query parameter.
	filter := bson.M{"_id": bson.M{"$eq": id}, "tenant_id": bson.M{"$eq": string(t)}}
	err := m.c.FindOne(ctx, filter).Decode(&o)
	if errors.Is(err, gomongo.ErrNoDocuments) {
		return o, errNotFound
	}
	return o, err
}

func (m *mongoStore) list(ctx context.Context, t tenantID, userID string, p httpx.Page) ([]Order, int64, error) {
	// $eq keeps both values literal, never query operators. A real deployment
	// needs a compound index on {tenant_id: 1, user_id: 1, created_at: -1, _id: -1}
	// so this query filters and sorts without scanning or sorting in memory.
	filter := bson.M{"tenant_id": bson.M{"$eq": string(t)}, "user_id": bson.M{"$eq": userID}}
	total, err := m.c.CountDocuments(ctx, filter)
	if err != nil {
		return nil, 0, err
	}
	if p.Limit < 1 {
		return []Order{}, total, nil
	}
	opts := options.Find().
		SetSort(bson.D{{Key: "created_at", Value: -1}, {Key: "_id", Value: -1}}).
		SetSkip(int64(p.Offset())).
		SetLimit(int64(p.Limit))
	cur, err := m.c.Find(ctx, filter, opts)
	if err != nil {
		return nil, 0, err
	}
	orders, err := mongo.All[Order](ctx, cur)
	if err != nil {
		return nil, 0, err
	}
	return orders, total, nil
}

func (m *mongoStore) deleteByUser(ctx context.Context, userID string) error {
	_, err := m.c.DeleteMany(ctx, bson.M{"user_id": userID})
	return err
}

type memStore struct {
	mu sync.Mutex
	m  map[string]Order
}

func newMemStore() *memStore { return &memStore{m: map[string]Order{}} }

func (s *memStore) insert(_ context.Context, t tenantID, o *Order) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	o.TenantID = string(t)
	s.m[o.ID] = *o
	return nil
}

func (s *memStore) get(_ context.Context, t tenantID, id string) (Order, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.m[id]
	if !ok || o.TenantID != string(t) {
		return o, errNotFound
	}
	return o, nil
}

func (s *memStore) list(_ context.Context, t tenantID, userID string, p httpx.Page) ([]Order, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var mine []Order
	for _, o := range s.m {
		if o.TenantID == string(t) && o.UserID == userID {
			mine = append(mine, o)
		}
	}
	sort.Slice(mine, func(i, j int) bool {
		if !mine[i].CreatedAt.Equal(mine[j].CreatedAt) {
			return mine[i].CreatedAt.After(mine[j].CreatedAt)
		}
		return mine[i].ID > mine[j].ID
	})
	total := int64(len(mine))
	off := p.Offset()
	if p.Limit < 1 || off >= len(mine) {
		return []Order{}, total, nil
	}
	end := len(mine)
	if p.Limit < len(mine)-off {
		end = off + p.Limit
	}
	return mine[off:end], total, nil
}

func (s *memStore) deleteByUser(_ context.Context, userID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, o := range s.m {
		if o.UserID == userID {
			delete(s.m, id)
		}
	}
	return nil
}
