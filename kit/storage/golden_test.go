package storage

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The files in testdata/golden-v1 were written by v1.0 and are never
// regenerated (see its README). These tests fail on any change to the
// encrypted file layout or to the DOCUMENT_ENCRYPTION_KEY format.

const (
	goldenV1Key = "11111111-1111-4111-8111-111111111111"
	goldenV2Key = "22222222-2222-4222-8222-222222222222"
)

func goldenFile(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "golden-v1", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func goldenSpec(t *testing.T, name string) string {
	return strings.TrimSpace(string(goldenFile(t, name)))
}

// TestGoldenFilesStillOpen: both file formats v1.0 wrote open with the
// keyring that replaced their keys, and a v1 file still opens with only its
// bare key.
func TestGoldenFilesStillOpen(t *testing.T) {
	want := goldenFile(t, "plaintext.txt")
	cases := []struct {
		spec string
		keys []string
	}{
		{goldenSpec(t, "keyring.txt"), []string{goldenV1Key, goldenV2Key}},
		{goldenSpec(t, "legacy_key.txt"), []string{goldenV1Key}},
	}
	for _, c := range cases {
		dir := t.TempDir()
		for _, k := range c.keys {
			if err := os.WriteFile(filepath.Join(dir, k), goldenFile(t, k), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		s, err := NewLocalStorage(dir, c.spec, "production")
		if err != nil {
			t.Fatalf("DOCUMENT_ENCRYPTION_KEY written for v1.0: %v", err)
		}
		for _, k := range c.keys {
			r, err := s.OpenFile(k)
			if err != nil {
				t.Errorf("v1.0 file %s: %v", k, err)
				continue
			}
			got, _ := io.ReadAll(r)
			_ = r.Close()
			if !bytes.Equal(got, want) {
				t.Errorf("v1.0 file %s reads %q, want %q", k, got, want)
			}
			if n, err := s.Size(k); err != nil || n != int64(len(want)) {
				t.Errorf("Size(%s) = %d, %v; want %d", k, n, err, len(want))
			}
		}
		_ = s.Close()
	}
}

// TestGoldenFileLayoutIsUnchanged: a file stored today with the same keys has
// the same header and length as the one v1.0 wrote (the nonce is random).
func TestGoldenFileLayoutIsUnchanged(t *testing.T) {
	plain := goldenFile(t, "plaintext.txt")
	for spec, key := range map[string]string{goldenSpec(t, "legacy_key.txt"): goldenV1Key, goldenSpec(t, "keyring.txt"): goldenV2Key} {
		dir := t.TempDir()
		s, err := NewLocalStorage(dir, spec, "production")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Upload(context.Background(), key, bytes.NewReader(plain), "text/plain"); err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
		got, err := os.ReadFile(filepath.Join(dir, key))
		if err != nil {
			t.Fatal(err)
		}
		want := goldenFile(t, key)
		header := 1 // the version byte
		if want[0] == formatV2 {
			header += 1 + int(want[1]) // key id length and key id
		}
		if len(got) != len(want) || !bytes.Equal(got[:header], want[:header]) {
			t.Errorf("%s: layout changed: header %x, %d bytes; v1.0 wrote header %x, %d bytes", key, got[:min(header, len(got))], len(got), want[:header], len(want))
		}
	}
}
