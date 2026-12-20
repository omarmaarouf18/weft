// Package kvtest is the conformance suite every kv.Store implementation
// must pass. A driver runs it from its own tests:
//
//	func TestConformance(t *testing.T) {
//	    kvtest.Run(t, func(t *testing.T) kvtest.Harness {
//	        mr := miniredis.RunT(t)
//	        return kvtest.Harness{Store: newStore(mr), Advance: mr.FastForward}
//	    })
//	}
package kvtest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/kv"
)

// Harness is one fresh, empty store under test.
type Harness struct {
	Store kv.Store
	// Advance moves the store's clock forward by d (a fake clock, or
	// time.Sleep for a real server). Required: expiry is part of the contract.
	Advance func(d time.Duration)
}

// Run executes the suite; newHarness is called once per subtest.
func Run(t *testing.T, newHarness func(t *testing.T) Harness) {
	t.Helper()
	ctx := context.Background()

	t.Run("missing key is not an error", func(t *testing.T) {
		h := newHarness(t)
		v, ok, err := h.Store.Get(ctx, "nope")
		if err != nil || ok || v != nil {
			t.Fatalf("Get(missing) = %q, %v, %v; want nil, false, nil", v, ok, err)
		}
		if err := h.Store.Delete(ctx, "nope"); err != nil {
			t.Fatalf("Delete(missing) = %v", err)
		}
	})

	t.Run("set get delete", func(t *testing.T) {
		h := newHarness(t)
		if err := h.Store.Set(ctx, "a", []byte("1"), 0); err != nil {
			t.Fatal(err)
		}
		if err := h.Store.Set(ctx, "a", []byte("2"), 0); err != nil {
			t.Fatal(err)
		}
		v, ok, err := h.Store.Get(ctx, "a")
		if err != nil || !ok || string(v) != "2" {
			t.Fatalf("Get = %q, %v, %v; want 2, true, nil", v, ok, err)
		}
		if err := h.Store.Delete(ctx, "a"); err != nil {
			t.Fatal(err)
		}
		if _, ok, _ := h.Store.Get(ctx, "a"); ok {
			t.Fatal("key still present after Delete")
		}
	})

	t.Run("binary values round-trip", func(t *testing.T) {
		h := newHarness(t)
		want := []byte{0, 1, 2, 0xff, '\n', 0}
		if err := h.Store.Set(ctx, "bin", want, 0); err != nil {
			t.Fatal(err)
		}
		v, _, err := h.Store.Get(ctx, "bin")
		if err != nil || !bytes.Equal(v, want) {
			t.Fatalf("Get = %v, %v; want %v", v, err, want)
		}
	})

	t.Run("entries expire after ttl", func(t *testing.T) {
		h := newHarness(t)
		if err := h.Store.Set(ctx, "short", []byte("x"), 2*time.Second); err != nil {
			t.Fatal(err)
		}
		if err := h.Store.Set(ctx, "forever", []byte("y"), 0); err != nil {
			t.Fatal(err)
		}
		h.Advance(time.Second)
		if _, ok, _ := h.Store.Get(ctx, "short"); !ok {
			t.Fatal("expired before its ttl")
		}
		h.Advance(1500 * time.Millisecond)
		if _, ok, err := h.Store.Get(ctx, "short"); ok || err != nil {
			t.Fatalf("still present after ttl (err %v)", err)
		}
		if _, ok, _ := h.Store.Get(ctx, "forever"); !ok {
			t.Fatal("a ttl of 0 must not expire")
		}
	})

	t.Run("set replaces the lifetime", func(t *testing.T) {
		h := newHarness(t)
		_ = h.Store.Set(ctx, "k", []byte("old"), 2*time.Second)
		_ = h.Store.Set(ctx, "k", []byte("new"), 0)
		h.Advance(3 * time.Second)
		if v, ok, _ := h.Store.Get(ctx, "k"); !ok || string(v) != "new" {
			t.Fatalf("Get = %q, %v; the second Set must clear the first ttl", v, ok)
		}
	})

	t.Run("take returns and deletes", func(t *testing.T) {
		h := newHarness(t)
		_ = h.Store.Set(ctx, "code", []byte("123"), time.Minute)
		v, ok, err := h.Store.Take(ctx, "code")
		if err != nil || !ok || string(v) != "123" {
			t.Fatalf("Take = %q, %v, %v", v, ok, err)
		}
		if _, ok, err := h.Store.Take(ctx, "code"); ok || err != nil {
			t.Fatalf("second Take found = %v, err %v", ok, err)
		}
		if _, ok, _ := h.Store.Get(ctx, "code"); ok {
			t.Fatal("key still present after Take")
		}
	})

	t.Run("exactly one concurrent take wins", func(t *testing.T) {
		h := newHarness(t)
		_ = h.Store.Set(ctx, "once", []byte("x"), time.Minute)
		var wg sync.WaitGroup
		var mu sync.Mutex
		wins := 0
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, ok, err := h.Store.Take(ctx, "once")
				if err != nil {
					t.Error(err)
				}
				if ok {
					mu.Lock()
					wins++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if wins != 1 {
			t.Fatalf("%d callers took the key, want exactly 1", wins)
		}
	})

	t.Run("take ignores expired entries", func(t *testing.T) {
		h := newHarness(t)
		_ = h.Store.Set(ctx, "old", []byte("x"), time.Second)
		h.Advance(2 * time.Second)
		if _, ok, err := h.Store.Take(ctx, "old"); ok || err != nil {
			t.Fatalf("Take(expired) found = %v, err %v", ok, err)
		}
	})

	t.Run("replace keeps the lifetime", func(t *testing.T) {
		h := newHarness(t)
		_ = h.Store.Set(ctx, "otp", []byte("attempts=0"), 3*time.Second)
		h.Advance(2 * time.Second)
		ok, err := h.Store.Replace(ctx, "otp", []byte("attempts=1"))
		if err != nil || !ok {
			t.Fatalf("Replace = %v, %v", ok, err)
		}
		if v, _, _ := h.Store.Get(ctx, "otp"); string(v) != "attempts=1" {
			t.Fatalf("value = %q", v)
		}
		h.Advance(1500 * time.Millisecond)
		if _, ok, _ := h.Store.Get(ctx, "otp"); ok {
			t.Fatal("Replace extended the lifetime; it must keep the original expiry")
		}
	})

	t.Run("replace does not create", func(t *testing.T) {
		h := newHarness(t)
		ok, err := h.Store.Replace(ctx, "absent", []byte("x"))
		if err != nil || ok {
			t.Fatalf("Replace(absent) = %v, %v; want false, nil", ok, err)
		}
		if _, found, _ := h.Store.Get(ctx, "absent"); found {
			t.Fatal("Replace created a missing key")
		}
	})

	// setNX returns the store's kv.SetNXer, skipping the subtest when the
	// store does not implement it (it is optional).
	setNX := func(t *testing.T, h Harness) kv.SetNXer {
		t.Helper()
		n, ok := h.Store.(kv.SetNXer)
		if !ok {
			t.Skip("store does not implement kv.SetNXer")
		}
		return n
	}

	t.Run("setnx claims an absent key once", func(t *testing.T) {
		h := newHarness(t)
		n := setNX(t, h)
		ok, err := n.SetNX(ctx, "idem", []byte("first"), time.Minute)
		if err != nil || !ok {
			t.Fatalf("SetNX(absent) = %v, %v; want true, nil", ok, err)
		}
		ok, err = n.SetNX(ctx, "idem", []byte("second"), time.Minute)
		if err != nil || ok {
			t.Fatalf("SetNX(present) = %v, %v; want false, nil", ok, err)
		}
		if v, _, _ := h.Store.Get(ctx, "idem"); string(v) != "first" {
			t.Fatalf("value = %q; a refused SetNX must not overwrite", v)
		}
		if ok, _ := kv.SetNX(ctx, h.Store, "idem", []byte("third"), 0); ok {
			t.Fatal("kv.SetNX claimed a present key")
		}
	})

	t.Run("setnx keeps the lifetime of an existing key", func(t *testing.T) {
		h := newHarness(t)
		n := setNX(t, h)
		_ = h.Store.Set(ctx, "lock", []byte("a"), 2*time.Second)
		if ok, _ := n.SetNX(ctx, "lock", []byte("b"), time.Hour); ok {
			t.Fatal("SetNX claimed a present key")
		}
		h.Advance(2500 * time.Millisecond)
		if _, ok, _ := h.Store.Get(ctx, "lock"); ok {
			t.Fatal("a refused SetNX extended the lifetime")
		}
	})

	t.Run("setnx claims an expired key and sets its ttl", func(t *testing.T) {
		h := newHarness(t)
		n := setNX(t, h)
		if ok, err := n.SetNX(ctx, "inflight", []byte("1"), 2*time.Second); err != nil || !ok {
			t.Fatalf("SetNX = %v, %v", ok, err)
		}
		h.Advance(1 * time.Second)
		if _, ok, _ := h.Store.Get(ctx, "inflight"); !ok {
			t.Fatal("expired before its ttl")
		}
		h.Advance(1500 * time.Millisecond)
		if ok, err := n.SetNX(ctx, "inflight", []byte("2"), 0); err != nil || !ok {
			t.Fatalf("SetNX(expired) = %v, %v; want true, nil", ok, err)
		}
		h.Advance(time.Hour)
		if v, ok, _ := h.Store.Get(ctx, "inflight"); !ok || string(v) != "2" {
			t.Fatalf("Get = %q, %v; a ttl of 0 must not expire", v, ok)
		}
	})

	t.Run("setnx after delete claims again", func(t *testing.T) {
		h := newHarness(t)
		n := setNX(t, h)
		_, _ = n.SetNX(ctx, "job", []byte("x"), time.Minute)
		_ = h.Store.Delete(ctx, "job")
		if ok, err := n.SetNX(ctx, "job", []byte("y"), time.Minute); err != nil || !ok {
			t.Fatalf("SetNX after Delete = %v, %v; want true, nil", ok, err)
		}
	})

	t.Run("exactly one concurrent setnx wins", func(t *testing.T) {
		h := newHarness(t)
		n := setNX(t, h)
		var wg sync.WaitGroup
		var mu sync.Mutex
		wins := 0
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				ok, err := n.SetNX(ctx, "race", []byte(fmt.Sprint(i)), time.Minute)
				if err != nil {
					t.Error(err)
				}
				if ok {
					mu.Lock()
					wins++
					mu.Unlock()
				}
			}(i)
		}
		wg.Wait()
		if wins != 1 {
			t.Fatalf("%d callers claimed the key, want exactly 1", wins)
		}
	})

	t.Run("setnx rejects an empty key", func(t *testing.T) {
		h := newHarness(t)
		n := setNX(t, h)
		if _, err := n.SetNX(ctx, "", []byte("x"), 0); !errors.Is(err, kv.ErrEmptyKey) {
			t.Fatalf("SetNX(\"\") = %v, want kv.ErrEmptyKey", err)
		}
	})

	t.Run("empty key is rejected", func(t *testing.T) {
		h := newHarness(t)
		if err := h.Store.Set(ctx, "", []byte("x"), 0); !errors.Is(err, kv.ErrEmptyKey) {
			t.Fatalf("Set(\"\") = %v, want kv.ErrEmptyKey", err)
		}
		if _, _, err := h.Store.Get(ctx, ""); !errors.Is(err, kv.ErrEmptyKey) {
			t.Fatalf("Get(\"\") = %v, want kv.ErrEmptyKey", err)
		}
	})

	t.Run("concurrent writers", func(t *testing.T) {
		h := newHarness(t)
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				k := fmt.Sprintf("c%d", i)
				if err := h.Store.Set(ctx, k, []byte(k), time.Minute); err != nil {
					t.Error(err)
				}
				if v, ok, err := h.Store.Get(ctx, k); err != nil || !ok || string(v) != k {
					t.Errorf("Get(%s) = %q, %v, %v", k, v, ok, err)
				}
			}(i)
		}
		wg.Wait()
	})
}
