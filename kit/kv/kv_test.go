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

func TestMemoryBatchGetterConformance(t *testing.T) {
	kvtest.RunGetMany(t, func(t *testing.T) kvtest.Harness {
		c := &fakeClock{t: time.Unix(1_700_000_000, 0)}
		return kvtest.Harness{Store: kv.NewMemory(kv.MemoryOptions{Now: c.Now}), Advance: c.Advance}
	})
}

// onlyStore hides every optional interface of the store it wraps.
type onlyStore struct{ kv.Store }

func TestGetManyFallsBackToOneGetPerKey(t *testing.T) {
	m := kv.NewMemory(kv.MemoryOptions{})
	ctx := context.Background()
	_ = m.Set(ctx, "a", []byte("1"), 0)
	got, err := kv.GetMany(ctx, onlyStore{m}, "a", "b")
	if err != nil || len(got) != 2 || !got[0].Found || string(got[0].Data) != "1" || got[1].Found {
		t.Fatalf("GetMany = %+v, %v", got, err)
	}
	if _, err := kv.GetMany(ctx, onlyStore{m}, "a", ""); !errors.Is(err, kv.ErrEmptyKey) {
		t.Fatalf("empty key err = %v, want kv.ErrEmptyKey", err)
	}
}

func TestMemoryConformance(t *testing.T) {
	kvtest.Run(t, func(t *testing.T) kvtest.Harness {
		c := &fakeClock{t: time.Unix(1_700_000_000, 0)}
		return kvtest.Harness{Store: kv.NewMemory(kv.MemoryOptions{Now: c.Now}), Advance: c.Advance}
	})
}

func TestSetNXUnsupported(t *testing.T) {
	s := onlyStore{kv.NewMemory(kv.MemoryOptions{})}
	ok, err := kv.SetNX(context.Background(), s, "k", []byte("v"), 0)
	if ok || !errors.Is(err, kv.ErrNoSetNX) || !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("SetNX = %v, %v; want false, ErrNoSetNX", ok, err)
	}
	if _, found, _ := s.Get(context.Background(), "k"); found {
		t.Fatal("an unsupported SetNX wrote the key")
	}
}

func TestMemorySetNXerConformance(t *testing.T) {
	kvtest.RunSetNX(t, func(t *testing.T) kvtest.Harness {
		c := &fakeClock{t: time.Unix(1_700_000_000, 0)}
		return kvtest.Harness{Store: kv.NewMemory(kv.MemoryOptions{Now: c.Now}), Advance: c.Advance}
	})
}
