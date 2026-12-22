package redis

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/omarmaarouf18/weft/kit/pubsub"
	goredis "github.com/redis/go-redis/v9"
)

// PubSub is a pubsub.PubSub on Redis Pub/Sub (PUBLISH, SUBSCRIBE,
// PSUBSCRIBE). Each subscription holds one connection. One PubSub value is
// one instance for SubscribeSkipOwn.
type PubSub struct {
	rdb *goredis.Client
	own *ownSubs // behind a pointer so PubSub stays comparable
}

// ownSubs holds the active SubscribeSkipOwn subscriptions of one PubSub.
type ownSubs struct {
	mu   sync.RWMutex
	skip map[*subscription]struct{}
}

// ownTTL bounds how long a message published here waits for its echo on a
// SubscribeSkipOwn subscription. The echo normally arrives within
// milliseconds; it is lost only when the subscription's connection drops
// and reconnects in between.
const ownTTL = time.Minute

// NewPubSub returns a pubsub.PubSub over rdb.
func NewPubSub(rdb *goredis.Client) *PubSub {
	return &PubSub{rdb: rdb, own: &ownSubs{skip: map[*subscription]struct{}{}}}
}

var _ pubsub.OwnSkipper = (*PubSub)(nil)

// Publish implements pubsub.Publisher. The payload goes to Redis
// unchanged, also when this instance has SubscribeSkipOwn subscriptions.
func (p *PubSub) Publish(ctx context.Context, channel string, msg []byte) error {
	if channel == "" {
		return errors.New("pubsub: empty channel")
	}
	// Expect the echo before sending, so it cannot arrive first.
	key := ownKey(channel, msg)
	var expecting []*subscription
	p.own.mu.RLock()
	for s := range p.own.skip {
		// Redis delivers one copy per matching channel and pattern.
		if n := s.matches(channel); n > 0 {
			s.expect(key, n)
			expecting = append(expecting, s)
		}
	}
	p.own.mu.RUnlock()
	err := p.rdb.Publish(ctx, channel, msg).Err()
	if err != nil {
		// Most likely not sent; if it was, the echo is delivered once.
		for _, s := range expecting {
			s.forget(key, s.matches(channel))
		}
	}
	return err
}

// Subscribe implements pubsub.PubSub. Prefix patterns ("ws:*") become
// PSUBSCRIBE with the prefix's glob characters escaped, so they match
// exactly the channels pubsub.Match would.
func (p *PubSub) Subscribe(ctx context.Context, h pubsub.Handler, channels ...string) (pubsub.Subscription, error) {
	return p.subscribe(ctx, h, channels, false)
}

// SubscribeSkipOwn implements pubsub.OwnSkipper. Redis does not say who
// published a message, and the payload is left untouched so other
// instances and other languages keep reading it, so the subscription
// recognises its own messages by content: each Publish through p tells the
// matching SubscribeSkipOwn subscriptions to expect that channel and
// payload once, and the first copy that arrives is dropped. When another
// instance publishes a byte-identical message on the same channel at the
// same moment, h still receives exactly one copy of those bytes. Pubsub is
// at most once: if the echo is lost to a reconnect, an identical message
// from another instance within a minute may be dropped in its place.
func (p *PubSub) SubscribeSkipOwn(ctx context.Context, h pubsub.Handler, channels ...string) (pubsub.Subscription, error) {
	return p.subscribe(ctx, h, channels, true)
}

func (p *PubSub) subscribe(ctx context.Context, h pubsub.Handler, channels []string, skipOwn bool) (pubsub.Subscription, error) {
	if len(channels) == 0 {
		return nil, pubsub.ErrNoChannels
	}
	s := &subscription{done: make(chan struct{})}
	if skipOwn {
		// Registered before subscribing: a Publish racing with Subscribe
		// is expected rather than echoed back.
		s.owner, s.pending = p.own, map[string][]time.Time{}
		seen := map[string]bool{}
		for _, c := range channels {
			if !seen[c] {
				seen[c] = true
				s.patterns = append(s.patterns, c)
			}
		}
		p.own.mu.Lock()
		p.own.skip[s] = struct{}{}
		p.own.mu.Unlock()
	}
	ps, err := p.open(ctx, channels)
	if err != nil {
		s.detach()
		return nil, err
	}
	// cancel is owned by the subscription: Close calls it.
	sctx, cancel := context.WithCancel(ctx) // #nosec G118 -- released by subscription.Close
	s.ps, s.cancel = ps, cancel
	ch := ps.Channel()
	go func() {
		defer close(s.done)
		defer s.detach()
		for {
			select {
			case <-sctx.Done():
				_ = ps.Close()
				return
			case m, ok := <-ch:
				if !ok {
					return
				}
				data := []byte(m.Payload)
				if s.owner != nil && s.own(ownKey(m.Channel, data)) {
					continue
				}
				h(m.Channel, data)
			}
		}
	}()
	return s, nil
}

// open subscribes a new connection to channels and waits until every
// subscription is confirmed, so a message published after it returns is
// delivered.
func (p *PubSub) open(ctx context.Context, channels []string) (*goredis.PubSub, error) {
	var exact, patterns []string
	for _, c := range channels {
		if prefix, ok := strings.CutSuffix(c, "*"); ok {
			patterns = append(patterns, escapeGlob(prefix)+"*")
		} else {
			exact = append(exact, c)
		}
	}
	ps := p.rdb.Subscribe(ctx)
	if len(exact) > 0 {
		if err := ps.Subscribe(ctx, exact...); err != nil {
			_ = ps.Close()
			return nil, err
		}
	}
	if len(patterns) > 0 {
		if err := ps.PSubscribe(ctx, patterns...); err != nil {
			_ = ps.Close()
			return nil, err
		}
	}
	for i := 0; i < len(exact)+len(patterns); i++ {
		msg, err := ps.Receive(ctx)
		if err != nil {
			_ = ps.Close()
			return nil, err
		}
		if _, ok := msg.(*goredis.Subscription); !ok {
			_ = ps.Close()
			return nil, errors.New("pubsub: unexpected reply while subscribing")
		}
	}
	return ps, nil
}

type subscription struct {
	ps     *goredis.PubSub
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once

	// SubscribeSkipOwn only (owner != nil).
	owner    *ownSubs
	patterns []string // distinct
	mu       sync.Mutex
	pending  map[string][]time.Time // own copies whose echo has not arrived, by ownKey
	pruned   time.Time
}

// ownKey identifies a message by channel and payload.
func ownKey(channel string, msg []byte) string {
	return channel + "\x00" + string(msg)
}

// matches counts the subscription's channels and patterns that select
// channel: the number of copies Redis delivers on this connection.
func (s *subscription) matches(channel string) int {
	n := 0
	for _, p := range s.patterns {
		if pubsub.Match(p, channel) {
			n++
		}
	}
	return n
}

// expect records that n copies of key are this instance's own.
func (s *subscription) expect(key string, n int) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(now)
	for range n {
		s.pending[key] = append(s.pending[key], now)
	}
}

// forget takes back the newest n expected copies of key (the Publish
// failed).
func (s *subscription) forget(key string, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.pending[key]
	s.drop(key, q[:max(0, len(q)-n)])
}

// own reports whether an arriving message is an expected echo, and if so
// consumes the expectation.
func (s *subscription) own(key string) bool {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(now)
	q := s.pending[key]
	if len(q) == 0 {
		return false
	}
	s.drop(key, q[1:])
	return true
}

func (s *subscription) drop(key string, rest []time.Time) {
	if len(rest) == 0 {
		delete(s.pending, key)
		return
	}
	s.pending[key] = rest
}

// prune forgets echoes older than ownTTL, at most once a second. Callers
// hold s.mu.
func (s *subscription) prune(now time.Time) {
	if now.Sub(s.pruned) < time.Second {
		return
	}
	s.pruned = now
	for k, q := range s.pending {
		i := 0
		for i < len(q) && now.Sub(q[i]) > ownTTL {
			i++
		}
		if i > 0 {
			s.drop(k, q[i:])
		}
	}
}

// detach stops Publish from expecting echoes for s.
func (s *subscription) detach() {
	if s.owner == nil {
		return
	}
	s.owner.mu.Lock()
	delete(s.owner.skip, s)
	s.owner.mu.Unlock()
}

// Close implements pubsub.Subscription.
func (s *subscription) Close() error {
	s.once.Do(s.cancel)
	<-s.done
	return nil
}

// escapeGlob escapes Redis glob metacharacters so a prefix matches
// literally.
func escapeGlob(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '*', '?', '[', ']', '\\':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}
