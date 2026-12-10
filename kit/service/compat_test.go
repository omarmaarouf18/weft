package service_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/bus"
	"github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
)

// legacyDriver models a third-party driver that implements only the stable
// service.Driver contract and provides a bus.
type legacyDriver struct {
	provided bus.Bus
}

func (*legacyDriver) Name() string { return "legacy" }

func (*legacyDriver) Configure(_ *config.Env, _ service.Config) {}

func (d *legacyDriver) Open(_ context.Context, s *service.Service) error {
	return s.Provide(d.Name(), service.Capabilities{Bus: d.provided})
}

// legacyBus models a third-party implementation written against the stable
// bus.Bus contract only. It delivers every publish synchronously to the
// handlers subscribed to its topic and records what the service did with it.
type legacyBus struct {
	mu        sync.Mutex
	handlers  map[string][]bus.Handler
	published []string
	groups    []string
	closed    int
}

func (b *legacyBus) Publish(ctx context.Context, topic string, data []byte, _ ...bus.PublishOption) (string, error) {
	b.mu.Lock()
	b.published = append(b.published, topic)
	hs := append([]bus.Handler(nil), b.handlers[topic]...)
	b.mu.Unlock()
	for _, h := range hs {
		if err := h(ctx, bus.Message{ID: "id", Topic: topic, Data: data, Attempt: 1}); err != nil {
			return "", err
		}
	}
	return "id", nil
}

func (b *legacyBus) Subscribe(_ context.Context, topic, group string, h bus.Handler, _ ...bus.SubscribeOption) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.handlers == nil {
		b.handlers = map[string][]bus.Handler{}
	}
	b.handlers[topic] = append(b.handlers[topic], h)
	b.groups = append(b.groups, group)
	return nil
}

func (*legacyBus) DeadLetters(context.Context, string, int) ([]bus.DeadLetter, error) {
	return nil, nil
}

func (b *legacyBus) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed++
	return nil
}

// snapshot returns copies of what the bus recorded.
func (b *legacyBus) snapshot() (published, groups []string, closed int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.published...), append([]string(nil), b.groups...), b.closed
}

// deadLetterReplay is a representative optional interface added alongside
// the stable bus.Bus interface rather than a new method on bus.Bus.
type deadLetterReplay interface {
	ReplayDeadLetters(context.Context, string) error
}

// replayBus is a newer driver's bus: the stable contract plus the optional
// interface.
type replayBus struct {
	legacyBus
	replayed []string
}

func (b *replayBus) ReplayDeadLetters(_ context.Context, topic string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.replayed = append(b.replayed, topic)
	return nil
}

var (
	_ service.Driver   = (*legacyDriver)(nil)
	_ bus.Bus          = (*legacyBus)(nil)
	_ bus.Bus          = (*replayBus)(nil)
	_ deadLetterReplay = (*replayBus)(nil)

	// Config and Capabilities stay comparable: a new field that is a slice,
	// map or func would break callers that compare them or use them as map
	// keys (ADR 0009, COMPATIBILITY.md section 2.1). This fails to compile
	// if either struct stops being comparable.
	_ map[service.Config]struct{}
	_ map[service.Capabilities]struct{}
)

// TestExternalDriverContractsAndOptionalBusInterface shows that a driver
// written against the stable contracts keeps working unchanged next to one
// that adds an optional interface, and that callers find the optional
// interface through bus.Unwrap(s.Bus) and handle its absence.
func TestExternalDriverContractsAndOptionalBusInterface(t *testing.T) {
	plain := &legacyBus{}
	replay := &replayBus{}
	cases := []struct {
		name     string
		impl     bus.Bus    // what the driver provides
		rec      *legacyBus // where impl records calls
		optional bool       // whether impl has deadLetterReplay
	}{
		{"without optional interface", plain, plain, false},
		{"with optional interface", replay, &replay.legacyBus, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := service.New("compat", service.WithGetenv(func(key string) string {
				if key == "APP_ENV" {
					return "test"
				}
				return ""
			}), service.WithRegistry(obs.NewRegistry()), service.With(&legacyDriver{provided: tc.impl}))
			if err != nil {
				t.Fatal(err)
			}
			if got := s.ProvidedBy("bus"); got != "legacy" {
				t.Fatalf("ProvidedBy(bus) = %q, want legacy", got)
			}
			if got := bus.Unwrap(s.Bus); got != tc.impl {
				t.Fatalf("bus.Unwrap(s.Bus) = %T(%p), want the driver's bus %T(%p)", got, got, tc.impl, tc.impl)
			}

			// The stable contract works through the service's bus.
			var received []string
			if err := s.Subscribe("orders", func(_ context.Context, m bus.Message) error {
				received = append(received, string(m.Data))
				return nil
			}); err != nil {
				t.Fatalf("Subscribe: %v", err)
			}
			if _, err := s.Publish(context.Background(), "orders", map[string]string{"id": "42"}); err != nil {
				t.Fatalf("Publish: %v", err)
			}
			published, groups, _ := tc.rec.snapshot()
			if len(published) != 1 || published[0] != "orders" {
				t.Fatalf("driver saw publishes %v, want [orders]", published)
			}
			if len(groups) != 1 || groups[0] != "compat" {
				t.Fatalf("driver saw groups %v, want [compat]", groups)
			}
			if len(received) != 1 || received[0] != `{"id":"42"}` {
				t.Fatalf("handler received %q, want one JSON message", received)
			}

			// Callers discover the optional interface on the unwrapped bus
			// and must cope with its absence.
			replayer, ok := bus.Unwrap(s.Bus).(deadLetterReplay)
			if ok != tc.optional {
				t.Fatalf("optional interface found = %v, want %v", ok, tc.optional)
			}
			if ok {
				if err := replayer.ReplayDeadLetters(context.Background(), "orders"); err != nil {
					t.Fatalf("ReplayDeadLetters: %v", err)
				}
				if got := replay.replayed; len(got) != 1 || got[0] != "orders" {
					t.Fatalf("replayed %v, want [orders]", got)
				}
			}

			// Shutdown closes the driver's bus exactly once.
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := s.Shutdown(ctx); err != nil {
				t.Fatalf("Shutdown: %v", err)
			}
			if _, _, closed := tc.rec.snapshot(); closed != 1 {
				t.Fatalf("driver bus closed %d times on shutdown, want 1", closed)
			}
		})
	}
}
