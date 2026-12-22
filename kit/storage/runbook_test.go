package storage

import (
	"context"
	"strings"
	"testing"
)

// TestRunbookFileEncryptionKeys follows docs/OPERATIONS.md "Rotating keys",
// file encryption, with two instances sharing one storage directory and
// rolled one at a time, the way a deployment changes
// DOCUMENT_ENCRYPTION_KEY. Every file stays readable by every instance at
// every step; a file the runbook would leave behind is refused, never
// returned as garbage.
func TestRunbookFileEncryptionKeys(t *testing.T) {
	dir := t.TempDir()
	k1, k2 := "k1:"+hexKey(0x11), "k2:"+hexKey(0x22)
	open := func(spec string) *LocalStorage {
		t.Helper()
		s, err := NewLocalStorage(dir, spec, "production")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	files := map[string]string{}
	write := func(s *LocalStorage, key, content string) {
		t.Helper()
		put(t, s, key, content)
		files[key] = content
	}
	readsAll := func(step, who string, s *LocalStorage) {
		t.Helper()
		for key, want := range files {
			if got, err := read(t, s, key); err != nil || got != want {
				t.Fatalf("%s: %s cannot read %s: %q, %v", step, who, key, got, err)
			}
		}
	}
	const (
		f1 = "11111111-1111-4111-8111-111111111111"
		f2 = "22222222-2222-4222-8222-222222222222"
		f3 = "33333333-3333-4333-8333-333333333333"
	)

	// Before: both instances use k1.
	a, b := open(k1), open(k1)
	write(a, f1, "written with k1")

	// Step 1: add the new key second on every instance. k1 still encrypts,
	// so an instance not rolled yet reads everything written meanwhile.
	a = open(k1 + "," + k2)
	write(a, f2, "written during step 1")
	readsAll("step 1, mid-rollout", "the instance not rolled yet", b)
	b = open(k1 + "," + k2)

	// Step 2, once step 1 is everywhere: the new key moves first and
	// encrypts new files; an instance not rolled yet reads them with the
	// copy of k2 it got in step 1.
	a = open(k2 + "," + k1)
	write(a, f3, "written with k2")
	readsAll("step 2, mid-rollout", "the instance not rolled yet", b)
	b = open(k2 + "," + k1)

	// In a single step (k2 first straight away) an instance still on k1
	// alone cannot read the files the rolled one writes.
	if _, err := read(t, open(k1), f3); err == nil || !strings.Contains(err.Error(), `key "k2"`) {
		t.Fatalf("single-step rollout: an instance with only k1 read a k2 file: %v", err)
	}

	// Removing k1 before every file is re-encrypted makes the rest
	// unreadable: the file is refused, not returned as garbage.
	if _, err := read(t, open(k2), f1); err == nil || !strings.Contains(err.Error(), `key "k1"`) {
		t.Fatalf("k1 removed before re-encryption: %v", err)
	}

	// Step 3: re-encrypt every stored object, from either instance, while
	// the other keeps serving.
	for key := range files {
		if err := a.Reencrypt(context.Background(), key); err != nil {
			t.Fatal(err)
		}
		readsAll("step 3, re-encrypting", "the other instance", b)
	}

	// Step 4: remove k1 everywhere; everything reads with k2 alone.
	a, b = open(k2), open(k2)
	readsAll("step 4", "instance a", a)
	readsAll("step 4", "instance b", b)
}

// A deployment still on one key without an id (the original format) can
// switch to a keyring only all at once: any keyring writes the keyring
// format, which an instance on the bare key cannot read. The runbook says
// to switch every instance at once to "k2:<new>,<old bare key>", then
// re-encrypt and drop the bare key.
func TestRunbookFileEncryptionFromASingleKey(t *testing.T) {
	dir := t.TempDir()
	bare, k2 := hexKey(0x11), "k2:"+hexKey(0x22)
	old, err := NewLocalStorage(dir, bare, "production")
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	put(t, old, keyA, "written with the bare key")

	// No keyring keeps the bare key encrypting while adding a new one.
	if _, err := NewLocalStorage(dir, bare+","+k2, "production"); err == nil {
		t.Fatal("a keyring whose first key has no id was accepted")
	}
	ring, err := NewLocalStorage(dir, k2+","+bare, "production")
	if err != nil {
		t.Fatal(err)
	}
	defer ring.Close()
	put(t, ring, keyB, "written by the keyring")
	if got, err := read(t, ring, keyA); err != nil || got != "written with the bare key" {
		t.Fatalf("the keyring reads the old file: %q, %v", got, err)
	}
	// An instance left on the bare key cannot read what the keyring
	// writes: this is why the switch is not rolled.
	if _, err := read(t, old, keyB); err == nil {
		t.Fatal("an instance on the bare key read a keyring file")
	}
	// Re-encrypt, then drop the bare key.
	if err := ring.Reencrypt(context.Background(), keyA); err != nil {
		t.Fatal(err)
	}
	only, err := NewLocalStorage(dir, k2, "production")
	if err != nil {
		t.Fatal(err)
	}
	defer only.Close()
	for k, want := range map[string]string{keyA: "written with the bare key", keyB: "written by the keyring"} {
		if got, err := read(t, only, k); err != nil || got != want {
			t.Fatalf("%s with k2 alone: %q, %v", k, got, err)
		}
	}
}
