package bus_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/bus"
	"go.uber.org/goleak"
)

// TestMain fails the package when any of its tests leaves a goroutine behind.
func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// Close stops every goroutine the memory bus started, whatever it is doing:
// idle, inside a handler, or waiting an hour to redeliver a failed message.
func TestMemoryCloseStopsEveryGoroutine(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	b := bus.NewMemory()
	ctx := context.Background()
	subscribe := func(topic string, h bus.Handler) {
		t.Helper()
		if err := b.Subscribe(ctx, topic, "g", h, bus.Concurrency(4), bus.ClaimIdle(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Publish(ctx, topic, []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	failed, busy := make(chan struct{}), make(chan struct{})
	subscribe("failing", func(context.Context, bus.Message) error {
		close(failed)
		return errors.New("try again")
	})
	subscribe("busy", func(ctx context.Context, _ bus.Message) error {
		close(busy)
		<-ctx.Done()
		return ctx.Err()
	})
	<-failed
	<-busy
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
}

// Cancelling a subscription's context ends its goroutines without Close.
func TestMemorySubscriptionEndsWithItsContext(t *testing.T) {
	before := goleak.IgnoreCurrent()
	b := bus.NewMemory()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	failed := make(chan struct{})
	err := b.Subscribe(ctx, "orders", "g", func(context.Context, bus.Message) error {
		close(failed)
		return errors.New("try again")
	}, bus.Concurrency(4), bus.ClaimIdle(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Publish(ctx, "orders", nil); err != nil {
		t.Fatal(err)
	}
	<-failed
	cancel()
	if err := goleak.Find(before); err != nil {
		t.Fatal(err) // without Close, which would wait for them
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
}
