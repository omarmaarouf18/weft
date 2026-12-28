package service

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/bus"
)

// Shutdown lets a running bus handler finish, with what is left of its
// context as the bound, although Service.Context (which the subscription was
// made with) is cancelled first.
func TestShutdownWaitsForBusHandlers(t *testing.T) {
	for _, tc := range []struct {
		name         string
		work, bound  time.Duration
		handler, err error
	}{
		{"finishes in time", 300 * time.Millisecond, 10 * time.Second, nil, nil},
		{"cancelled at the bound", 30 * time.Second, 200 * time.Millisecond, context.Canceled, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestService(t, nil)
			started, result := make(chan struct{}), make(chan error, 1)
			if err := s.Subscribe("jobs", func(ctx context.Context, _ bus.Message) error {
				close(started)
				var err error
				select {
				case <-time.After(tc.work):
				case <-ctx.Done():
					err = ctx.Err()
				}
				result <- err
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Publish(context.Background(), "jobs", "x"); err != nil {
				t.Fatal(err)
			}
			<-started
			ctx, cancel := context.WithTimeout(context.Background(), tc.bound)
			defer cancel()
			if err := s.Shutdown(ctx); !errors.Is(err, tc.err) {
				t.Fatalf("Shutdown = %v, want %v", err, tc.err)
			}
			select {
			case err := <-result:
				if !errors.Is(err, tc.handler) {
					t.Fatalf("handler returned %v, want %v", err, tc.handler)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Shutdown returned without the handler")
			}
		})
	}
}

// A response that never ends by itself ends through OnDrain, so it does not
// hold the shutdown until its timeout; OnShutdown runs after it.
func TestOnDrainEndsOpenResponses(t *testing.T) {
	s := newTestService(t, map[string]string{"HTTP_ADDR": "127.0.0.1:0"})
	drain, returned := make(chan struct{}), make(chan struct{})
	s.OnDrain(func() { close(drain) })
	s.OnShutdown(func(context.Context) error {
		select {
		case <-returned:
			return nil
		default:
			return errors.New("closed under a running handler")
		}
	})
	s.HandleFunc("GET /events", func(w http.ResponseWriter, _ *http.Request) {
		defer close(returned)
		_ = http.NewResponseController(w).Flush()
		<-drain
	})
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get("http://" + s.Addr() + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown = %v", err)
	}
}
