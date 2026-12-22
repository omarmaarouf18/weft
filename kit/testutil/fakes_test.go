package testutil_test

import (
	"context"
	"errors"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/kv/kvtest"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/kit/ratelimit/ratelimittest"
	"github.com/omarmaarouf18/weft/kit/testutil"
	"github.com/omarmaarouf18/weft/kit/tlsx"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Unix(1_700_000_000, 0)} }

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }

func (c *clock) Advance(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

var ctx = context.Background()

func TestFaultKVConformance(t *testing.T) {
	kvtest.Run(t, func(t *testing.T) kvtest.Harness {
		c := newClock()
		return kvtest.Harness{Store: testutil.NewFaultKV(c.Now), Advance: c.Advance}
	})
}

func TestFaultKVFailsPerOperationAndKey(t *testing.T) {
	f := testutil.NewFaultKV(nil)
	down := errors.New("down")
	f.FailOn(testutil.OpSet, "otp:", down)

	if err := f.Set(ctx, "otp:1", []byte("x"), time.Minute); !errors.Is(err, down) {
		t.Fatalf("Set(otp:1) = %v, want the injected fault", err)
	}
	if f.Has("otp:1") {
		t.Fatal("a failed Set stored the value")
	}
	if err := f.Set(ctx, "session:1", []byte("x"), time.Minute); err != nil {
		t.Fatalf("Set on another key failed: %v", err)
	}
	if _, ok, err := f.Get(ctx, "otp:1"); err != nil || ok {
		t.Fatalf("Get(otp:1) = %v, %v; want only Set to fail", ok, err)
	}

	f.FailWhen(func(op, key string) error {
		if op == testutil.OpTake && key == "session:1" {
			return down
		}
		return nil
	})
	if _, _, err := f.Take(ctx, "session:1"); !errors.Is(err, down) {
		t.Fatalf("Take(session:1) = %v, want the injected fault", err)
	}
	if !f.Has("session:1") {
		t.Fatal("a failed Take removed the value")
	}

	f.FailWhen(nil)
	if _, ok, err := f.Take(ctx, "session:1"); err != nil || !ok {
		t.Fatalf("Take after FailWhen(nil) = %v, %v; want the value", ok, err)
	}
}

func TestFaultKVSeesEveryOperation(t *testing.T) {
	f := testutil.NewFaultKV(nil)
	var seen []string
	f.FailWhen(func(op, key string) error {
		seen = append(seen, op+" "+key)
		return nil
	})
	_ = f.Set(ctx, "k", []byte("v"), 0)
	_, _, _ = f.Get(ctx, "k")
	_, _ = f.Replace(ctx, "k", []byte("w"))
	_, _, _ = f.Take(ctx, "k")
	_ = f.Delete(ctx, "k")
	want := "set k,get k,replace k,take k,delete k"
	if got := strings.Join(seen, ","); got != want {
		t.Fatalf("operations seen = %q, want %q", got, want)
	}
}

func TestFaultKVFlushAndTTL(t *testing.T) {
	c := newClock()
	f := testutil.NewFaultKV(c.Now)
	down := errors.New("down")
	_ = f.Set(ctx, "a", []byte("1"), 30*time.Second)
	_ = f.Set(ctx, "b", []byte("2"), 0)

	if ttl, ok := f.TTL("a"); !ok || ttl != 30*time.Second {
		t.Fatalf("TTL(a) = %v, %v; want 30s, true", ttl, ok)
	}
	if ttl, ok := f.TTL("b"); !ok || ttl != 0 {
		t.Fatalf("TTL(b) = %v, %v; want 0, true", ttl, ok)
	}
	c.Advance(31 * time.Second)
	if _, ok := f.TTL("a"); ok {
		t.Fatal("TTL reports an expired key")
	}

	f.FailOn(testutil.OpGet, "", down)
	f.Flush()
	if f.Has("b") {
		t.Fatal("Flush kept a key")
	}
	if _, _, err := f.Get(ctx, "b"); !errors.Is(err, down) {
		t.Fatalf("Flush dropped the fault: Get = %v", err)
	}
	// The clock survives Flush.
	f.FailWhen(nil)
	_ = f.Set(ctx, "c", []byte("3"), time.Second)
	c.Advance(2 * time.Second)
	if f.Has("c") {
		t.Fatal("after Flush the store no longer follows the test clock")
	}
}

func TestLimitsConformance(t *testing.T) {
	ratelimittest.Run(t, func(t *testing.T) ratelimittest.Harness {
		c := newClock()
		return ratelimittest.Harness{Store: testutil.NewLimits(c.Now), Advance: c.Advance}
	})
}

func TestLimitsFlushAndCalls(t *testing.T) {
	l := testutil.NewLimits(nil)
	p := ratelimit.Policy{Limit: 1, Window: time.Minute, Lockout: time.Minute}
	for i := 0; i < 2; i++ {
		_, _ = l.Allow(ctx, "login:ip:1", p)
	}
	_, _ = l.Record(ctx, "login:user:1", p)
	_, _ = l.Allow(ctx, "otp:1", p)

	if d, _ := l.Locked(ctx, "login:ip:1"); d <= 0 {
		t.Fatal("the key is not locked after exceeding the limit")
	}
	if n := l.Calls("login:"); n != 3 {
		t.Fatalf("Calls(login:) = %d, want 3", n)
	}
	if n := l.Calls(""); n != 4 {
		t.Fatalf("Calls() = %d, want 4", n)
	}

	l.Flush()
	if d, _ := l.Locked(ctx, "login:ip:1"); d != 0 {
		t.Fatalf("Flush kept a lockout of %v", d)
	}
	if n := l.Calls(""); n != 0 {
		t.Fatalf("Flush kept %d calls", n)
	}
}

func TestIssueClaimsSignsWhatItIsGiven(t *testing.T) {
	tk := testutil.NewTokens(t)

	c := tk.Claims("u1")
	c.Role = "admin"
	got, err := tk.Verify(ctx, tk.IssueClaims(t, c))
	if err != nil {
		t.Fatalf("Verify(IssueClaims(valid claims)) = %v", err)
	}
	if got.UserID != "u1" || got.Role != "admin" {
		t.Fatalf("claims = %+v, want user u1 with role admin", got)
	}

	expired := tk.Claims("u1")
	expired.ExpiresAt = gojwt.NewNumericDate(time.Now().Add(-time.Minute))
	if _, err := tk.Verify(ctx, tk.IssueClaims(t, expired)); !errors.Is(err, jwt.ErrExpiredToken) {
		t.Fatalf("Verify(expired) = %v, want ErrExpiredToken", err)
	}

	other := testutil.NewTokens(t)
	if _, err := tk.Verify(ctx, other.IssueClaims(t, tk.Claims("u1"))); !errors.Is(err, jwt.ErrInvalidToken) {
		t.Fatalf("Verify(token of another key) = %v, want ErrInvalidToken", err)
	}
}

func TestPeerState(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.TLS = testutil.PeerState("auth-service")
	if got := tlsx.PeerName(r.TLS); got != "auth-service" {
		t.Fatalf("PeerName(PeerState(auth-service)) = %q", got)
	}
}

// TestOnlyTestsImportTestutil keeps IssueClaims and the fakes out of
// production code. Tests may import this package, and so may test-helper
// packages, named like kvtest or storetest with a "test" suffix; production
// code may import neither, so testutil cannot reach it through a helper.
func TestOnlyTestsImportTestutil(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.work")); err != nil {
		t.Skipf("repository root not found at %s", root)
	}
	const (
		module = "github.com/omarmaarouf18/weft/"
		path   = module + "kit/testutil"
	)
	self := filepath.Join(root, "kit", "testutil")
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); p == self || (p != root && (strings.HasPrefix(n, ".") || n == "vendor" || n == "testdata")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		if strings.HasSuffix(f.Name.Name, "test") {
			return nil // a test-helper package
		}
		rel, _ := filepath.Rel(root, p)
		for _, imp := range f.Imports {
			v, _ := strconv.Unquote(imp.Path.Value)
			switch {
			case v == path || strings.HasPrefix(v, path+"/"):
				t.Errorf("%s imports %s; only tests and test-helper packages may", rel, v)
			case strings.HasPrefix(v, module) && strings.HasSuffix(v, "test"):
				t.Errorf("%s imports the test-helper package %s; only tests and test-helper packages may", rel, v)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
