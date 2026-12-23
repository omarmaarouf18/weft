package bustest

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/bus"
)

// RunDrain checks a bus that implements bus.Drainer: a handler slower than
// ClaimIdle runs once, and shutting down lets running handlers finish, up to
// the bound given to Drain. It skips when the bus does not implement
// bus.Drainer. newPair is as in Run.
func RunDrain(t *testing.T, newPair func(t *testing.T) (a, b bus.Bus)) {
	t.Helper()
	ctx := context.Background()
	pair := func(t *testing.T) (bus.Bus, bus.Bus) {
		t.Helper()
		a, b := newPair(t)
		t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
		if _, ok := bus.Unwrap(a).(bus.Drainer); !ok {
			t.Skipf("%T does not implement bus.Drainer", bus.Unwrap(a))
		}
		return a, b
	}
	// slow subscribes a handler that takes d unless its context ends first,
	// publishes one message and returns once the handler runs. result gets
	// the handler's return value.
	slow := func(t *testing.T, ctx context.Context, b bus.Bus, d time.Duration) (result chan error) {
		t.Helper()
		started := make(chan struct{}, 10)
		result = make(chan error, 10)
		if err := b.Subscribe(ctx, "t", "g", func(ctx context.Context, _ bus.Message) error {
			started <- struct{}{}
			var err error
			select {
			case <-time.After(d):
			case <-ctx.Done():
				err = ctx.Err()
			}
			result <- err
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Publish(ctx, "t", []byte("x")); err != nil {
			t.Fatal(err)
		}
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("not delivered")
		}
		return result
	}
	finished := func(t *testing.T, result chan error) {
		t.Helper()
		select {
		case err := <-result:
			if err != nil {
				t.Fatalf("running handler was interrupted: %v", err)
			}
		default:
			t.Fatal("the bus closed without waiting for the running handler")
		}
	}

	t.Run("a handler slower than ClaimIdle runs once", func(t *testing.T) {
		a, b := pair(t)
		var calls, done atomic.Int32
		h := func(context.Context, bus.Message) error {
			calls.Add(1)
			time.Sleep(700 * time.Millisecond)
			done.Add(1)
			return nil
		}
		for _, x := range []bus.Bus{a, b} {
			if err := x.Subscribe(ctx, "t", "g", h, bus.ClaimIdle(200*time.Millisecond), bus.HandlerTimeout(5*time.Second)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := a.Publish(ctx, "t", []byte("x")); err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool { return done.Load() >= 1 })
		time.Sleep(500 * time.Millisecond)
		if n := calls.Load(); n != 1 {
			t.Fatalf("handler ran %d times for one successful message, want 1", n)
		}
	})

	t.Run("Close lets a running handler finish", func(t *testing.T) {
		b, _ := pair(t)
		result := slow(t, ctx, b, 300*time.Millisecond)
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}
		finished(t, result)
	})

	t.Run("cancelling the subscription lets a running handler finish", func(t *testing.T) {
		b, _ := pair(t)
		sctx, cancel := context.WithCancel(ctx)
		defer cancel()
		result := slow(t, sctx, b, 300*time.Millisecond)
		cancel()
		if err := bus.Drain(ctx, b); err != nil {
			t.Fatal(err)
		}
		finished(t, result)
	})

	t.Run("Drain cancels handlers when its context ends", func(t *testing.T) {
		b, _ := pair(t)
		result := slow(t, ctx, b, 30*time.Second)
		dctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		start := time.Now()
		if err := bus.Drain(dctx, b); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Drain = %v, want context.DeadlineExceeded", err)
		}
		if took := time.Since(start); took > 10*time.Second {
			t.Fatalf("Drain took %v after a 200ms bound", took)
		}
		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("handler returned %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the handler's context was never cancelled")
		}
	})
}
