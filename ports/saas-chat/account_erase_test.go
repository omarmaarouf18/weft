package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/omarmaarouf18/weft/kit/storage"
)

const (
	keyMine  = "11111111-1111-4111-8111-111111111111"
	keyOther = "22222222-2222-4222-8222-222222222222"
	keyOld   = "tickets/tkt-1/1700000000_receipt.png" // the original chat-service's form
)

// seedErase gives "gone" a ticket with a reply and attachments and a line in a
// job chat, and "stays" a ticket and a line of their own.
func seedErase(t *testing.T, s Store, withOldKey bool) (gone, stays *Ticket) {
	t.Helper()
	ctx := context.Background()
	var err error
	if gone, err = s.CreateTicket(ctx, "gone", "late"); err != nil {
		t.Fatal(err)
	}
	if stays, err = s.CreateTicket(ctx, "stays", "late"); err != nil {
		t.Fatal(err)
	}
	msgs := []Message{
		{Channel: "ticket:" + gone.ID, SenderID: "gone", Content: "help", Type: "attachment", AttachmentKey: keyMine},
		{Channel: "ticket:" + gone.ID, SenderID: "rev-1", Content: "reply", Type: "message"},
		{Channel: "job:1", SenderID: "gone", Content: "hi", Type: "message"},
		{Channel: "job:1", SenderID: "stays", Content: "hello", Type: "message"},
		{Channel: "ticket:" + stays.ID, SenderID: "stays", Content: "mine", Type: "attachment", AttachmentKey: keyOther},
	}
	if withOldKey {
		msgs = append(msgs, Message{Channel: "ticket:" + gone.ID, SenderID: "gone", Content: "old", Type: "attachment", AttachmentKey: keyOld})
	}
	for i := range msgs {
		if err := s.SaveMessage(ctx, &msgs[i]); err != nil {
			t.Fatal(err)
		}
	}
	return gone, stays
}

func checkErased(t *testing.T, s Store, gone, stays *Ticket) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.Ticket(ctx, gone.ID); !errors.Is(err, errNotFound) {
		t.Errorf("erased ticket: %v, want not found", err)
	}
	if _, err := s.Ticket(ctx, stays.ID); err != nil {
		t.Errorf("other user's ticket: %v", err)
	}
	for channel, want := range map[string]int{"ticket:" + gone.ID: 0, "ticket:" + stays.ID: 1, "job:1": 1} {
		if h, err := s.History(ctx, channel, 10); err != nil || len(h) != want {
			t.Errorf("%s: %d messages, want %d (%v)", channel, len(h), want, err)
		}
	}
}

func TestStoreEraseAccount(t *testing.T) {
	for name, mk := range stores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := mk(t)
			gone, stays := seedErase(t, s, true)
			keys, err := s.AccountAttachmentKeys(ctx, []string{"gone"})
			slices.Sort(keys)
			if err != nil || !slices.Equal(keys, []string{keyMine, keyOld}) {
				t.Fatalf("keys: %v %v", keys, err)
			}
			for range 2 { // repeating is safe
				if err := s.EraseAccountData(ctx, []string{"gone", "no-such-user"}); err != nil {
					t.Fatal(err)
				}
				checkErased(t, s, gone, stays)
			}
		})
	}
}

// failingFiles refuses the first delete.
type failingFiles struct {
	storage.Storage
	failures int
	deleted  []string
}

func (f *failingFiles) Delete(_ context.Context, key string) error {
	if f.failures > 0 {
		f.failures--
		return errors.New("disk error")
	}
	f.deleted = append(f.deleted, key)
	return nil
}

func TestEraseAccount(t *testing.T) {
	files := &failingFiles{failures: 1}
	e := newEnvFiles(t, files)
	gone, stays := seedErase(t, e.store, true)
	erase := func(body any) int {
		st, _, _ := e.do("POST", "/chat/internal/account/erase", body)
		return st
	}

	for name, body := range map[string]any{
		"no ids": map[string]any{}, "blank id": map[string]any{"user_ids": []string{"gone", " "}},
		"too many": map[string]any{"user_ids": strings.Split(strings.Repeat("u,", maxEraseUsers)+"u", ",")}, "not an object": "x",
	} {
		if st := erase(body); st != 400 {
			t.Errorf("%s: %d, want 400", name, st)
		}
	}

	// A file that cannot be deleted keeps the messages that point to it.
	body := map[string]any{"user_ids": []string{"gone"}}
	if st := erase(body); st != 500 {
		t.Fatalf("failing storage: %d, want 500", st)
	}
	if h, _ := e.store.History(context.Background(), "ticket:"+gone.ID, 10); len(h) != 3 {
		t.Fatalf("messages after the failure: %d, want 3", len(h))
	}

	// The next try works; the original service's key does not stop it.
	for range 2 {
		if st := erase(body); st != 200 {
			t.Fatalf("erase: %d, want 200", st)
		}
		checkErased(t, e.store, gone, stays)
	}
	if !slices.Equal(files.deleted, []string{keyMine}) {
		t.Errorf("deleted files: %v, want only %s", files.deleted, keyMine)
	}
}
