package jwt

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"go.uber.org/goleak"
)

// TestMain fails the package when any of its tests leaves a goroutine behind.
func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// A JWKS refresh runs on the request that needs it, never in the background,
// so an issuer that accepts the connection and then says nothing holds a
// verifier only for as long as the requests waiting on it.
func TestRemoteKeysLeaveNoGoroutineWhenTheIssuerHangs(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	asked := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		asked <- struct{}{}
		<-r.Context().Done()
	}))
	defer srv.Close()
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	rk, err := NewRemoteKeys(RemoteOptions{URL: srv.URL, Client: &http.Client{Transport: tr}})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := manager(t, testKeys(t)).Issue(Subject{UserID: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	m := manager(t, rk)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := m.Verify(ctx, tok); !errors.Is(err, ErrKeysUnavailable) {
				t.Errorf("err = %v, want ErrKeysUnavailable", err)
			}
		})
	}
	<-asked
	cancel()
	wg.Wait()
}

// Refreshing over and over (rotation, an issuer that fails, one that answers
// nonsense) reuses connections and leaves none half read.
func TestRemoteKeysRefreshLeavesNoGoroutine(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	sk := testKeys(t)
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n++
		switch n % 3 {
		case 0:
			_, _ = w.Write(sk.JWKS())
		case 1:
			http.Error(w, "down", http.StatusServiceUnavailable)
		default:
			_, _ = w.Write(make([]byte, 256<<10)) // more than a verifier reads
		}
	}))
	defer srv.Close()
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	rk, err := NewRemoteKeys(RemoteOptions{URL: srv.URL, Client: &http.Client{Transport: tr}, MaxAge: 1, MinInterval: 1})
	if err != nil {
		t.Fatal(err)
	}
	for range 30 {
		_, _ = rk.verifyKey(context.Background(), "EdDSA", testKey.ID)
	}
	if _, err := rk.verifyKey(context.Background(), "EdDSA", testKey.ID); err != nil {
		t.Fatalf("after %d fetches: %v", n, err)
	}
}
