package main

import (
	"context"
	"encoding/json"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/kit/bus"
)

// TestUsersCreatedPayload pins the "users.created" event (docs/events.md): a
// consumer outside this repository decodes these exact fields, so the keys and
// their meaning only change additively.
func TestUsersCreatedPayload(t *testing.T) {
	raw, err := os.ReadFile("testdata/users.created.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]string
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}

	h := newHarness(t)
	got := make(chan bus.Message, 4)
	if err := h.a.svc.Bus.Subscribe(context.Background(), "users.created", "contract-test",
		func(_ context.Context, m bus.Message) error { got <- m; return nil }); err != nil {
		t.Fatal(err)
	}
	_, _, uid := h.login("email", "alice@example.com")

	select {
	case m := <-got:
		var p map[string]string
		if err := json.Unmarshal(m.Data, &p); err != nil {
			t.Fatalf("payload is not a flat JSON object of strings: %s", m.Data)
		}
		if keys(p) != keys(want) {
			t.Fatalf("payload fields = %s, want %s (the fixture is the contract)", keys(p), keys(want))
		}
		if p["user_id"] != uid || p["email"] != want["email"] || p["phone"] != want["phone"] {
			t.Fatalf("payload = %v, want user_id %s, email %q, phone %q", p, uid, want["email"], want["phone"])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("users.created was not published for a new user")
	}

	// A second sign-in of the same user publishes nothing.
	h.login("email", "alice@example.com")
	select {
	case m := <-got:
		t.Fatalf("a returning user published users.created: %s", m.Data)
	case <-time.After(300 * time.Millisecond):
	}
}

func keys(m map[string]string) string {
	k := make([]string, 0, len(m))
	for name := range m {
		k = append(k, name)
	}
	sort.Strings(k)
	return strings.Join(k, ",")
}
