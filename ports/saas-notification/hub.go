package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/omarmaarouf18/weft/kit/pubsub"
)

// Channels of the original service, kept so that old and new instances can
// run side by side during a rollout.
const (
	channelGlobal  = "notify:global"
	channelTenant  = "notify:tenant:" // + tenant id
	channelAccount = "account:events"
	patternNotify  = "notify:*"
)

// clientBuffer is how many events a client may fall behind before further
// events are dropped for it (a slow client never blocks the others).
const clientBuffer = 64

// client is one open stream.
type client struct {
	userID   string
	tenantID string
	role     Role
	send     chan []byte
}

// envelope is what instances publish: the origin lets the sender skip its
// own message, because it already delivered locally.
type envelope struct {
	OriginInstanceID string        `json:"origin_instance_id"`
	Notification     *Notification `json:"notification"`
}

// Hub keeps the open streams of this instance and fans notifications out to
// the others through pub/sub. Delivery is at most once: a notification is
// also persisted, and a client that reconnects with Last-Event-ID gets what it
// missed from there (Notify.Stream).
type Hub struct {
	mu      sync.RWMutex
	clients map[*client]struct{}
	closed  bool
	id      string
	ps      pubsub.PubSub
	sub     pubsub.Subscription
	push    func(Notification)
	log     *slog.Logger
	once    sync.Once
}

// NewHub subscribes to the notification channels. ps nil keeps the hub on
// this instance (only in dev: outside dev the Redis driver is required).
// push, when set, is called for every broadcast to send mobile push.
func NewHub(ctx context.Context, ps pubsub.PubSub, push func(Notification), log *slog.Logger) (*Hub, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("instance id: %w", err)
	}
	h := &Hub{clients: map[*client]struct{}{}, id: hex.EncodeToString(b), ps: ps, push: push, log: log}
	if ps != nil {
		sub, err := ps.Subscribe(ctx, h.onMessage, patternNotify, channelAccount)
		if err != nil {
			return nil, fmt.Errorf("subscribe to notifications: %w", err)
		}
		h.sub = sub
	}
	return h, nil
}

// Close stops the subscription and ends every stream, the ones that arrive
// afterwards included. Broadcast still reaches the other instances.
func (h *Hub) Close() {
	h.once.Do(func() {
		if h.sub != nil {
			_ = h.sub.Close()
		}
		h.mu.Lock()
		h.closed = true
		for c := range h.clients {
			close(c.send)
			delete(h.clients, c)
		}
		h.mu.Unlock()
	})
}

// Register adds a stream. The returned func removes it; call it once.
func (h *Hub) Register(c *client) (unregister func()) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		close(c.send)
		return func() {}
	}
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		if _, ok := h.clients[c]; ok {
			delete(h.clients, c)
			close(c.send)
		}
		h.mu.Unlock()
	}
}

// DisconnectUser ends every stream of userID (suspended accounts).
func (h *Hub) DisconnectUser(userID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.clients {
		if c.userID == userID {
			delete(h.clients, c)
			close(c.send)
		}
	}
}

// Broadcast delivers n to this instance's matching streams, publishes it for
// the other instances and starts the mobile push. It fills in the id and
// timestamp when empty.
func (h *Hub) Broadcast(n Notification) {
	if n.Timestamp.IsZero() {
		n.Timestamp = time.Now().UTC()
	}
	if n.ID == "" {
		n.ID = "notif-" + randomHex(16)
	}
	h.deliverLocal(n)

	if h.ps != nil {
		channel := channelGlobal
		if !n.Global {
			channel = channelTenant + n.TenantID
		}
		data, err := json.Marshal(envelope{OriginInstanceID: h.id, Notification: &n})
		if err != nil {
			h.log.Error("marshal notification for pub/sub", slog.String("error", err.Error()))
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			if err := h.ps.Publish(ctx, channel, data); err != nil {
				h.log.Warn("publish notification failed; other instances miss it",
					slog.String("channel", clean(channel)), slog.String("error", clean(err.Error())))
			}
			cancel()
		}
	}
	if h.push != nil {
		h.push(n)
	}
}

// onMessage handles one pub/sub message.
func (h *Hub) onMessage(channel string, msg []byte) {
	if channel == channelAccount {
		var ev struct {
			Action string `json:"action"`
			UserID string `json:"user_id"`
		}
		if json.Unmarshal(msg, &ev) == nil && ev.Action == "ACCOUNT_SUSPENDED" && ev.UserID != "" {
			h.DisconnectUser(ev.UserID)
		}
		return
	}
	var env envelope
	if err := json.Unmarshal(msg, &env); err == nil && env.Notification != nil {
		if env.OriginInstanceID == h.id {
			return // already delivered in process
		}
		h.deliverLocal(*env.Notification)
		return
	}
	// A publisher without the envelope: the bare notification.
	var n Notification
	if err := json.Unmarshal(msg, &n); err != nil {
		h.log.Warn("unreadable notification on pub/sub", slog.String("channel", clean(channel)))
		return
	}
	h.deliverLocal(n)
}

func (h *Hub) deliverLocal(n Notification) {
	event, err := formatEvent(n)
	if err != nil {
		h.log.Error("marshal notification", slog.String("error", err.Error()))
		return
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.clients {
		if !n.matches(c) {
			continue
		}
		select {
		case c.send <- event:
		default:
			h.log.Warn("dropped notification for a slow client", slog.String("notification", clean(n.ID)))
		}
	}
}

// Clients is the number of open streams.
func (h *Hub) Clients() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

// ClientsByRole counts the open streams per role.
func (h *Hub) ClientsByRole() map[Role]int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	counts := map[Role]int{}
	for c := range h.clients {
		counts[c.role]++
	}
	return counts
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
