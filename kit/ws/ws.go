// Package ws is a WebSocket hub: connections join rooms, any instance can
// broadcast to a room or a user, and a pubsub.PubSub fans messages out
// across instances. A user whose account is suspended or whose tokens are
// revoked (jwt "account:events") is disconnected everywhere.
//
//	hub := ws.NewHub(ws.Options{PubSub: s.PubSub, AllowedOrigins: []string{"https://app.example.com"}})
//	mux.Handle("GET /ws", auth.RequireUser(jwtm, auth.UserOptions{AllowQueryToken: true})(
//	    http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
//	        c := auth.ClaimsFrom(r.Context())
//	        hub.Serve(w, r, ws.Identity{UserID: c.UserID, SID: c.SID}, func(conn *ws.Conn, msg []byte) {
//	            // handle an inbound message
//	        })
//	    })))
//	hub.Broadcast(ctx, "room:42", payload)
//	s.OnShutdown(hub.Shutdown) // after the dependencies the handler uses
package ws

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/omarmaarouf18/weft/kit/pubsub"
)

// Options configures a Hub.
type Options struct {
	// PubSub enables cross-instance fan-out and account events; nil keeps
	// delivery on this instance (dev, or a single instance).
	PubSub pubsub.PubSub
	// AllowedOrigins lists exact origins (scheme://host[:port]) browsers may
	// connect from. Empty allows requests without an Origin header only
	// (native mobile and server clients).
	AllowedOrigins []string
	// Subprotocols the server accepts, in preference order. When a client
	// offers one or more of them in Sec-WebSocket-Protocol, the handshake
	// selects the first entry of this list that the client offered, whatever
	// order the client listed them in (browsers cannot set headers, so some
	// clients carry credentials that way). Empty means no subprotocol is
	// negotiated.
	Subprotocols []string
	// ChannelPrefix for the hub's pub/sub channels (default "ws:").
	ChannelPrefix string
	// AccountEvents is the jwt revocation channel (default
	// "account:events"; "-" disables).
	AccountEvents   string
	MaxMessageBytes int64         // inbound frame limit (default 64 KiB)
	MaxConnsPerUser int           // open connections per user on this instance (default 10); the oldest is closed beyond it
	SendBuffer      int           // queued outbound messages per connection before it is dropped (default 64)
	PongWait        time.Duration // default 60s
	WriteWait       time.Duration // default 10s
	Logger          *slog.Logger
}

// Identity is who a connection belongs to.
type Identity struct {
	UserID   string
	TenantID string
	SID      string
}

// Handler receives inbound text/binary messages.
type Handler func(c *Conn, msg []byte)

// Hub tracks connections and rooms.
type Hub struct {
	o        Options
	instance string
	upgrader websocket.Upgrader

	// mu guards the fields below. A goroutine that needs both locks takes
	// Conn.mu first, then this one.
	mu     sync.RWMutex
	rooms  map[string]map[*Conn]struct{}
	conns  map[*Conn]struct{}
	closed bool
	// The connections of each user and of each session, so that a connect, a
	// suspension or a sign-out does not look at everybody else's.
	users    map[string]map[*Conn]struct{}
	sessions map[string]map[*Conn]struct{}

	sub  pubsub.Subscription
	once sync.Once
	// wg counts the goroutines of the connections: Serve, which runs the
	// Handler, and the writer. Added to under mu, and never once closed.
	wg sync.WaitGroup
}

// Conn is one WebSocket connection.
type Conn struct {
	Identity
	ID   string
	hub  *Hub
	ws   *websocket.Conn
	send chan []byte

	opened time.Time
	key    Identity // as filed in Hub.users and Hub.sessions

	mu     sync.Mutex
	rooms  map[string]struct{}
	closed bool
}

// NewHub builds a hub and, when PubSub is set, subscribes to the fan-out
// and account-event channels. A failed subscription is logged and the hub
// keeps serving this instance; use NewHubContext to treat it as an error.
func NewHub(o Options) *Hub {
	h, err := NewHubContext(context.Background(), o)
	if err != nil {
		h.o.Logger.Error("ws: cross-instance fan-out unavailable", slog.String("error", err.Error()))
	}
	return h
}

// NewHubContext is NewHub returning the subscription error. The hub is
// usable (local delivery) even when err is not nil.
func NewHubContext(ctx context.Context, o Options) (*Hub, error) {
	if o.ChannelPrefix == "" {
		o.ChannelPrefix = "ws:"
	}
	if o.AccountEvents == "" {
		o.AccountEvents = "account:events"
	}
	if o.MaxMessageBytes <= 0 {
		o.MaxMessageBytes = 64 << 10
	}
	if o.SendBuffer <= 0 {
		o.SendBuffer = 64
	}
	if o.MaxConnsPerUser <= 0 {
		o.MaxConnsPerUser = 10
	}
	if o.PongWait <= 0 {
		o.PongWait = 60 * time.Second
	}
	if o.WriteWait <= 0 {
		o.WriteWait = 10 * time.Second
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	h := &Hub{
		o:        o,
		instance: randomID(),
		rooms:    map[string]map[*Conn]struct{}{},
		conns:    map[*Conn]struct{}{},
		users:    map[string]map[*Conn]struct{}{},
		sessions: map[string]map[*Conn]struct{}{},
	}
	h.upgrader = websocket.Upgrader{ReadBufferSize: 4096, WriteBufferSize: 4096, CheckOrigin: h.checkOrigin}
	if o.PubSub != nil {
		channels := []string{o.ChannelPrefix + "*"}
		if o.AccountEvents != "-" {
			channels = append(channels, o.AccountEvents)
		}
		sub, err := o.PubSub.Subscribe(ctx, h.fanIn, channels...)
		if err != nil {
			return h, err
		}
		h.sub = sub
	}
	return h, nil
}

func (h *Hub) checkOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	o := strings.ToLower(u.Scheme + "://" + u.Host)
	for _, a := range h.o.AllowedOrigins {
		if strings.EqualFold(strings.TrimRight(a, "/"), o) {
			return true
		}
	}
	return false
}

// UserRoom is the room every connection of a user joins automatically.
func UserRoom(userID string) string { return "user:" + userID }

// selectSubprotocol returns the first of Options.Subprotocols that the client
// offered, or "". The choice is made here, in the server's order, rather than
// by the WebSocket library, whose own rule (the client's order, in the pinned
// gorilla/websocket) would otherwise leak into the documented behaviour and
// change if the library were swapped.
func (h *Hub) selectSubprotocol(r *http.Request) string {
	offered := websocket.Subprotocols(r)
	for _, want := range h.o.Subprotocols {
		for _, got := range offered {
			if got == want {
				return want
			}
		}
	}
	return ""
}

// Serve upgrades the request and runs the connection until it closes. The
// connection is in UserRoom(id.UserID) from the start. On a closed hub the
// client is told the server is going away (close code 1001) and an error is
// returned.
func (h *Hub) Serve(w http.ResponseWriter, r *http.Request, id Identity, onMessage Handler) error {
	if id.UserID == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return errors.New("ws: identity without user id")
	}
	var respHeader http.Header
	if sp := h.selectSubprotocol(r); sp != "" {
		respHeader = http.Header{"Sec-Websocket-Protocol": {sp}}
	}
	wsc, err := h.upgrader.Upgrade(w, r, respHeader)
	if err != nil {
		return err // the upgrader already replied
	}
	c := &Conn{Identity: id, ID: randomID(), hub: h, ws: wsc, send: make(chan []byte, h.o.SendBuffer), rooms: map[string]struct{}{}, opened: time.Now(), key: id}
	h.mu.Lock()
	if h.closed {
		// Close has already disconnected everyone it knew about: nothing
		// would ever end this connection.
		h.mu.Unlock()
		_ = wsc.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseGoingAway, ""), time.Now().Add(h.o.WriteWait))
		_ = wsc.Close()
		return errors.New("ws: hub closed")
	}
	h.wg.Add(2)
	defer h.wg.Done()
	h.conns[c] = struct{}{}
	file(h.users, id.UserID, c)
	if id.SID != "" {
		file(h.sessions, id.SID, c)
	}
	// Bound connections per user: a client stuck in a reconnect loop (or a
	// hostile one) cannot exhaust the instance. The oldest goes first.
	var mine []*Conn
	if len(h.users[id.UserID]) > h.o.MaxConnsPerUser {
		mine = list(h.users[id.UserID])
	}
	h.mu.Unlock()
	if len(mine) > h.o.MaxConnsPerUser {
		sort.Slice(mine, func(i, j int) bool { return mine[i].opened.Before(mine[j].opened) })
		for _, old := range mine[:len(mine)-h.o.MaxConnsPerUser] {
			old.Close()
		}
	}
	c.Join(UserRoom(id.UserID))

	go c.writePump()
	c.readPump(onMessage)
	return nil
}

// Join adds c to room. It does nothing once c is closed.
func (c *Conn) Join(room string) {
	// Held to the end: a close in between would clean up the rooms before c
	// is in this one, and leave it there for good.
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.rooms[room] = struct{}{}
	h := c.hub
	h.mu.Lock()
	m := h.rooms[room]
	if m == nil {
		m = map[*Conn]struct{}{}
		h.rooms[room] = m
	}
	m[c] = struct{}{}
	h.mu.Unlock()
}

// Leave removes c from room.
func (c *Conn) Leave(room string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.rooms, room)
	c.hub.removeFromRoom(c, room)
}

// Send queues msg for this connection. A connection whose buffer is full is
// too slow to keep up and is closed (false is returned).
func (c *Conn) Send(msg []byte) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	select {
	case c.send <- msg:
		return true
	default:
		c.hub.o.Logger.Warn("ws: slow connection dropped", slog.String("conn", c.ID), slog.String("user_id", c.UserID))
		c.closeLocked()
		return false
	}
}

// Close ends the connection.
func (c *Conn) Close() {
	c.mu.Lock()
	c.closeLocked()
	c.mu.Unlock()
}

func (c *Conn) closeLocked() {
	if c.closed {
		return
	}
	c.closed = true
	close(c.send)
	rooms := make([]string, 0, len(c.rooms))
	for r := range c.rooms {
		rooms = append(rooms, r)
	}
	go func() {
		for _, r := range rooms {
			c.hub.removeFromRoom(c, r)
		}
		c.hub.mu.Lock()
		delete(c.hub.conns, c)
		unfile(c.hub.users, c.key.UserID, c)
		unfile(c.hub.sessions, c.key.SID, c)
		c.hub.mu.Unlock()
	}()
}

func (h *Hub) removeFromRoom(c *Conn, room string) {
	h.mu.Lock()
	unfile(h.rooms, room, c)
	h.mu.Unlock()
}

// file adds c to the set at key.
func file(sets map[string]map[*Conn]struct{}, key string, c *Conn) {
	m := sets[key]
	if m == nil {
		m = map[*Conn]struct{}{}
		sets[key] = m
	}
	m[c] = struct{}{}
}

// unfile removes c from the set at key, and the set once it is empty.
func unfile(sets map[string]map[*Conn]struct{}, key string, c *Conn) {
	if m := sets[key]; m != nil {
		delete(m, c)
		if len(m) == 0 {
			delete(sets, key)
		}
	}
}

func list(set map[*Conn]struct{}) []*Conn {
	out := make([]*Conn, 0, len(set))
	for c := range set {
		out = append(out, c)
	}
	return out
}

func (c *Conn) readPump(onMessage Handler) {
	defer func() {
		c.Close()
		_ = c.ws.Close()
	}()
	c.ws.SetReadLimit(c.hub.o.MaxMessageBytes)
	_ = c.ws.SetReadDeadline(time.Now().Add(c.hub.o.PongWait))
	c.ws.SetPongHandler(func(string) error {
		return c.ws.SetReadDeadline(time.Now().Add(c.hub.o.PongWait))
	})
	for {
		_, msg, err := c.ws.ReadMessage()
		if err != nil {
			return
		}
		if onMessage != nil {
			onMessage(c, msg)
		}
	}
}

func (c *Conn) writePump() {
	defer c.hub.wg.Done()
	ping := time.NewTicker(c.hub.o.PongWait * 9 / 10)
	defer func() {
		ping.Stop()
		_ = c.ws.Close()
	}()
	for {
		select {
		case msg, ok := <-c.send:
			_ = c.ws.SetWriteDeadline(time.Now().Add(c.hub.o.WriteWait))
			if !ok {
				_ = c.ws.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
				return
			}
			if err := c.ws.WriteMessage(websocket.TextMessage, msg); err != nil {
				c.Close()
				return
			}
		case <-ping.C:
			_ = c.ws.SetWriteDeadline(time.Now().Add(c.hub.o.WriteWait))
			if err := c.ws.WriteMessage(websocket.PingMessage, nil); err != nil {
				c.Close()
				return
			}
		}
	}
}

type envelope struct {
	Origin string `json:"o"`
	Room   string `json:"r"`
	Data   []byte `json:"d"`
}

// Broadcast delivers msg to every connection in room on every instance.
func (h *Hub) Broadcast(ctx context.Context, room string, msg []byte) error {
	h.deliver(room, msg)
	if h.o.PubSub == nil {
		return nil
	}
	b, err := json.Marshal(envelope{Origin: h.instance, Room: room, Data: msg})
	if err != nil {
		return err
	}
	return h.o.PubSub.Publish(ctx, h.o.ChannelPrefix+room, b)
}

// SendToUser delivers msg to every connection of userID on every instance.
func (h *Hub) SendToUser(ctx context.Context, userID string, msg []byte) error {
	return h.Broadcast(ctx, UserRoom(userID), msg)
}

// DisconnectUser closes every local connection of userID (optionally only
// those of one session).
func (h *Hub) DisconnectUser(userID, sid string) {
	h.mu.RLock()
	var victims []*Conn
	for c := range h.users[userID] {
		if sid == "" || c.key.SID == sid {
			victims = append(victims, c)
		}
	}
	h.mu.RUnlock()
	for _, c := range victims {
		c.Close()
	}
}

// Count returns the number of local connections.
func (h *Hub) Count() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.conns)
}

func (h *Hub) deliver(room string, msg []byte) {
	h.mu.RLock()
	targets := make([]*Conn, 0, len(h.rooms[room]))
	for c := range h.rooms[room] {
		targets = append(targets, c)
	}
	h.mu.RUnlock()
	for _, c := range targets {
		c.Send(msg)
	}
}

// fanIn handles one pub/sub message: an account event, or a broadcast from
// another instance (this instance's own broadcasts were delivered locally).
func (h *Hub) fanIn(channel string, payload []byte) {
	if channel == h.o.AccountEvents {
		h.onAccountEvent(payload)
		return
	}
	var e envelope
	if err := json.Unmarshal(payload, &e); err != nil || e.Origin == h.instance {
		return
	}
	h.deliver(e.Room, e.Data)
}

func (h *Hub) onAccountEvent(payload []byte) {
	var ev struct {
		Action string `json:"action"`
		UserID string `json:"user_id"`
		SID    string `json:"sid"`
	}
	if json.Unmarshal(payload, &ev) != nil {
		return
	}
	switch {
	case ev.Action == "ACCOUNT_SUSPENDED" && ev.UserID != "":
		h.DisconnectUser(ev.UserID, "")
	case ev.Action == "SESSION_REVOKED" && ev.SID != "":
		h.mu.RLock()
		victims := list(h.sessions[ev.SID])
		h.mu.RUnlock()
		for _, c := range victims {
			c.Close()
		}
	}
}

// Close stops the fan-out subscription and disconnects everyone. Connections
// that arrive afterwards are refused (see Serve). It does not wait for the
// messages still being handled; Shutdown does.
func (h *Hub) Close() {
	h.once.Do(func() {
		if h.sub != nil {
			_ = h.sub.Close()
		}
		h.mu.Lock()
		h.closed = true
		all := make([]*Conn, 0, len(h.conns))
		for c := range h.conns {
			all = append(all, c)
		}
		h.mu.Unlock()
		for _, c := range all {
			c.Close()
		}
	})
}

// Shutdown closes the hub and waits until every connection has sent what was
// queued for it and every running Handler has returned. An HTTP server's own
// shutdown does not wait for upgraded connections, so without this a Handler
// may still use a dependency (the database) that is already closed. When ctx
// ends first, Shutdown returns its error and the connections go on closing.
//
// Do not call it from a Handler, which would wait for itself.
func (h *Hub) Shutdown(ctx context.Context) error {
	h.Close()
	done := make(chan struct{})
	go func() {
		h.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("ws: connections still open: %w", ctx.Err())
	}
}

func randomID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
