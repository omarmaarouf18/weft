package ws

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/omarmaarouf18/weft/kit/internal/eventfixtures"
	"github.com/omarmaarouf18/weft/kit/pubsub"
)

// withUnknownField adds a field the consumer has never heard of, as a later v1.x
// producer may (docs/events.md: payloads only change additively).
func withUnknownField(t *testing.T, payload []byte) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(payload, &m); err != nil {
		t.Fatal(err)
	}
	m["added_in_a_later_minor"] = map[string]any{"nested": true}
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestAccountEventFixturesDisconnect decodes each committed "account:events"
// payload, and the same payload with an unknown field added, and checks the hub
// acts on it. This is the consumer half of the contract in docs/events.md; the
// producer half is auth/jwt TestRevocationsAreAnnounced.
func TestAccountEventFixturesDisconnect(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload []byte
	}{
		{"ACCOUNT_SUSPENDED", eventfixtures.AccountSuspended()},
		{"SESSION_REVOKED", eventfixtures.SessionRevoked()},
		{"ACCOUNT_SUSPENDED with an unknown field", withUnknownField(t, eventfixtures.AccountSuspended())},
		{"SESSION_REVOKED with an unknown field", withUnknownField(t, eventfixtures.SessionRevoked())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ps := pubsub.NewMemory(pubsub.MemoryOptions{})
			h := NewHub(Options{PubSub: ps})
			defer h.Close()
			srv := serve(t, h)
			alice := dial(t, srv, "alice", nil) // user "alice", SID "sid-alice"
			waitConns(t, h, 1)
			time.Sleep(100 * time.Millisecond) // let the subscription settle

			if err := ps.Publish(context.Background(), "account:events", tc.payload); err != nil {
				t.Fatal(err)
			}
			_ = alice.SetReadDeadline(time.Now().Add(3 * time.Second))
			if _, _, err := alice.ReadMessage(); err == nil {
				t.Fatalf("payload %s did not disconnect alice", tc.payload)
			}
			waitConns(t, h, 0)
		})
	}
}

// TestUnrecognisedAccountEventsAreIgnored: an action this version does not know
// (added by a later minor) and malformed JSON neither disconnect anyone nor
// stop the hub.
func TestUnrecognisedAccountEventsAreIgnored(t *testing.T) {
	ps := pubsub.NewMemory(pubsub.MemoryOptions{})
	h := NewHub(Options{PubSub: ps})
	defer h.Close()
	srv := serve(t, h)
	alice := dial(t, srv, "alice", nil)
	waitConns(t, h, 1)
	time.Sleep(100 * time.Millisecond)

	for _, p := range []string{
		`{"action":"SOMETHING_NEW","user_id":"alice","sid":"sid-alice"}`,
		`{"action":"ACCOUNT_SUSPENDED"}`,
		`not json`,
	} {
		if err := ps.Publish(context.Background(), "account:events", []byte(p)); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(200 * time.Millisecond)
	if h.Count() != 1 {
		t.Fatalf("connections = %d after unrecognised events, want 1", h.Count())
	}
	// Still alive and served.
	if err := alice.WriteMessage(websocket.TextMessage, []byte("join:r")); err != nil {
		t.Fatal(err)
	}
	if got := read(t, alice); got != "joined" {
		t.Fatalf("got %q", got)
	}
}
