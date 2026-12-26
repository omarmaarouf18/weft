package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/omarmaarouf18/weft/ports/saas-notification/internal/store"
)

// failingErase fails the first erase.
type failingErase struct {
	*store.Memory
	failures int
}

func (s *failingErase) EraseAccountData(ctx context.Context, userIDs, contacts []string) error {
	if s.failures > 0 {
		s.failures--
		return errors.New("mongo is down")
	}
	return s.Memory.EraseAccountData(ctx, userIDs, contacts)
}

func TestEraseAccount(t *testing.T) {
	st := &failingErase{Memory: store.NewMemory(), failures: 1}
	e := newEnvStore(t, nil, nil, st)
	ctx := context.Background()
	for id, user := range map[string]string{"mine": "gone", "theirs": "stays"} {
		if err := st.InsertNotification(ctx, &store.Notification{ID: id, TenantID: "t1", UserID: user}); err != nil {
			t.Fatal(err)
		}
	}
	erase := func(body any) (int, map[string]any) {
		return e.do("POST", "/notifications/internal/account/erase", body)
	}
	for name, body := range map[string]any{
		"no ids":        map[string]any{},
		"blank id":      map[string]any{"user_ids": []string{"gone", " "}},
		"blank contact": map[string]any{"user_ids": []string{"gone"}, "contacts": []string{""}},
		"too many":      map[string]any{"user_ids": strings.Split(strings.Repeat("u,", maxEraseUsers)+"u", ",")},
		"not an object": "x",
	} {
		if code, _ := erase(body); code != 400 {
			t.Errorf("%s: %d, want 400", name, code)
		}
	}
	body := map[string]any{"user_ids": []string{"gone"}, "contacts": []string{"gone@example.com"}}
	if code, out := erase(body); code != 500 || strings.Contains(out["error"].(string), "mongo") {
		t.Fatalf("failing store: %d %v, want 500 without the cause", code, out)
	}
	for range 2 {
		if code, out := erase(body); code != 200 {
			t.Fatalf("erase: %d %v", code, out)
		}
	}
	for user, want := range map[string]int{"gone": 0, "stays": 1} {
		if got, err := st.ListForUser(ctx, "t1", user, nil, 30, nil); err != nil || len(got) != want {
			t.Errorf("%s has %d notifications (%v), want %d", user, len(got), err, want)
		}
	}
}
