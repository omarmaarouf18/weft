// Package pubsub broadcasts short-lived notices to every running instance:
// WebSocket fan-out, "this account was suspended", cache invalidation.
//
// Unlike package bus, delivery is at most once and nothing is stored: a
// subscriber that is not listening when a message is published never sees
// it. Use bus for anything that must not be lost.
//
// The core ships an in-process implementation. Drivers provide shared ones
// (drivers/redis). Every implementation passes pubsubtest.Run.
package pubsub

import (
	"context"
	"errors"
	"strings"
	"sync"
)

// Handler receives one message and the channel it was published on. It
// runs on the subscription's own goroutine, one message at a time, and
// must not block for long.
type Handler func(channel string, msg []byte)

// Publisher sends messages. Packages that only announce events (jwt
// revocations) depend on this half alone.
type Publisher interface {
	// Publish sends msg to the subscribers of channel on every instance,
	// including subscribers in this process (except those that asked to
	// skip this instance's messages with SubscribeSkipOwn).
	Publish(ctx context.Context, channel string, msg []byte) error
}

// PubSub publishes and subscribes.
type PubSub interface {
	Publisher
	// Subscribe calls h for every message published on one of channels
	// until ctx is cancelled or the subscription is closed. A channel
	// ending in "*" matches every channel with that prefix. Subscribe
	// returns once the subscription is active: a message published after
	// it returns is delivered.
	Subscribe(ctx context.Context, h Handler, channels ...string) (Subscription, error)
}

// Subscription is an active Subscribe.
type Subscription interface {
	// Close stops delivery and waits until h is no longer running.
	// It is safe to call more than once.
	Close() error
}

// ErrNoChannels is returned by Subscribe without channels.
var ErrNoChannels = errors.New("pubsub: no channels")

// OwnSkipper is implemented by a PubSub that can leave out the messages
// published through itself (this instance). Memory and drivers/redis
// implement it; call it through SubscribeSkipOwn.
type OwnSkipper interface {
	// SubscribeSkipOwn is Subscribe, except that messages published
	// through this same PubSub value are not delivered to h. Messages from
	// every other instance are, unchanged: nothing is added to the payload,
	// so publishers and subscribers that do not use it (older instances,
	// other languages) interoperate as before.
	SubscribeSkipOwn(ctx context.Context, h Handler, channels ...string) (Subscription, error)
}

// ErrSkipOwnUnsupported is returned by SubscribeSkipOwn when ps does not
// implement OwnSkipper.
var ErrSkipOwnUnsupported = errors.New("pubsub: this implementation cannot skip its own messages")

// SubscribeSkipOwn subscribes h to channels on ps, leaving out the messages
// this instance published through ps. It is for a service that delivers a
// message locally first and then publishes it for the other instances, so
// it does not receive its own message back. It returns
// ErrSkipOwnUnsupported, and subscribes nothing, when ps does not implement
// OwnSkipper.
func SubscribeSkipOwn(ctx context.Context, ps PubSub, h Handler, channels ...string) (Subscription, error) {
	o, ok := ps.(OwnSkipper)
	if !ok {
		return nil, ErrSkipOwnUnsupported
	}
	return o.SubscribeSkipOwn(ctx, h, channels...)
}

// Match reports whether channel is selected by pattern (exact, or a prefix
// when pattern ends in "*"). Drivers without native patterns use it.
func Match(pattern, channel string) bool {
	if p, ok := strings.CutSuffix(pattern, "*"); ok {
		return strings.HasPrefix(channel, p)
	}
	return pattern == channel
}

// Memory is an in-process PubSub. Each subscription has its own queue of
// QueueSize messages; when a slow handler lets it fill up, new messages for
// that subscription are dropped (at most once, as with any driver).
//
// One Memory is one instance for SubscribeSkipOwn. NewInstance returns
// another instance on the same broker, for tests that stand for several
// instances of a service in one process.
type Memory struct{ b *memBroker }

type memBroker struct {
	mu   sync.RWMutex
	subs map[*memSub]struct{}
	size int
}

// MemoryOptions configures NewMemory.
type MemoryOptions struct {
	// QueueSize is the per-subscription buffer (default 1024).
	QueueSize int
}

// NewMemory returns an in-process PubSub.
func NewMemory(o MemoryOptions) *Memory {
	if o.QueueSize <= 0 {
		o.QueueSize = 1024
	}
	return &Memory{b: &memBroker{subs: map[*memSub]struct{}{}, size: o.QueueSize}}
}

// NewInstance returns another instance on m's broker: messages published
// through either reach the subscribers of both, and SubscribeSkipOwn on
// one still receives what the other publishes.
func (m *Memory) NewInstance() *Memory { return &Memory{b: m.b} }

var _ OwnSkipper = (*Memory)(nil)

type memMsg struct {
	channel string
	data    []byte
}

type memSub struct {
	patterns []string
	skipFrom *Memory // non-nil: messages published through it are left out
	queue    chan memMsg
	stop     chan struct{}
	done     chan struct{}
	once     sync.Once
	owner    *memBroker
}

// Publish implements Publisher.
func (m *Memory) Publish(_ context.Context, channel string, msg []byte) error {
	if channel == "" {
		return errors.New("pubsub: empty channel")
	}
	m.b.mu.RLock()
	defer m.b.mu.RUnlock()
	for s := range m.b.subs {
		if s.skipFrom == m {
			continue
		}
		for _, p := range s.patterns {
			if Match(p, channel) {
				select {
				case s.queue <- memMsg{channel: channel, data: append([]byte(nil), msg...)}:
				default: // full: drop, at most once
				}
				break
			}
		}
	}
	return nil
}

// Subscribe implements PubSub.
func (m *Memory) Subscribe(ctx context.Context, h Handler, channels ...string) (Subscription, error) {
	return m.subscribe(ctx, nil, h, channels)
}

// SubscribeSkipOwn implements OwnSkipper: messages published through m are
// not delivered to h.
func (m *Memory) SubscribeSkipOwn(ctx context.Context, h Handler, channels ...string) (Subscription, error) {
	return m.subscribe(ctx, m, h, channels)
}

func (m *Memory) subscribe(ctx context.Context, skipFrom *Memory, h Handler, channels []string) (Subscription, error) {
	if len(channels) == 0 {
		return nil, ErrNoChannels
	}
	s := &memSub{
		patterns: append([]string(nil), channels...),
		skipFrom: skipFrom,
		queue:    make(chan memMsg, m.b.size),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
		owner:    m.b,
	}
	m.b.mu.Lock()
	m.b.subs[s] = struct{}{}
	m.b.mu.Unlock()
	go func() {
		defer close(s.done)
		for {
			select {
			case <-ctx.Done():
				s.detach()
				return
			case <-s.stop:
				return
			case msg := <-s.queue:
				h(msg.channel, msg.data)
			}
		}
	}()
	return s, nil
}

func (s *memSub) detach() {
	s.owner.mu.Lock()
	delete(s.owner.subs, s)
	s.owner.mu.Unlock()
}

// Close implements Subscription.
func (s *memSub) Close() error {
	s.once.Do(func() {
		s.detach()
		close(s.stop)
	})
	<-s.done
	return nil
}
