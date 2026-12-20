package kv_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/kv"
	"github.com/omarmaarouf18/weft/kit/kv/kvtest"
)

// fakeClock is a manually advanced clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func TestMemoryConformance(t *testing.T) {
	kvtest.Run(t, func(t *testing.T) kvtest.Harness {
		c := &fakeClock{t: time.Unix(1_700_000_000, 0)}
		return kvtest.Harness{Store: kv.NewMemory(kv.MemoryOptions{Now: c.Now}), Advance: c.Advance}
	})
}

// plainStore is a kv.Store without SetNX.
type plainStore struct{ kv.Store }

func TestSetNXUnsupported(t *testing.T) {
	s := plainStore{kv.NewMemory(kv.MemoryOptions{})}
	ok, err := kv.SetNX(context.Background(), s, "k", []byte("v"), 0)
	if ok || !errors.Is(err, kv.ErrNoSetNX) || !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("SetNX = %v, %v; want false, ErrNoSetNX", ok, err)
	}
	if _, found, _ := s.Get(context.Background(), "k"); found {
		t.Fatal("an unsupported SetNX wrote the key")
	}
}
