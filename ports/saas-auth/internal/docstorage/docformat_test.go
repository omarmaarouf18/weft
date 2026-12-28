package docstorage

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	docKeyA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	docKeyB = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
)

// sealLegacy writes the format used before DOC-ENCRYPT-MARKER, with the
// standard library only, so the test does not depend on the code under test.
func sealLegacy(t *testing.T, hexKey string, plaintext []byte) []byte {
	t.Helper()
	key, err := hex.DecodeString(hexKey)
	if err != nil {
		t.Fatal(err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	return gcm.Seal(nonce, nonce, plaintext, nil)
}

func mustDocCipher(t *testing.T, hexKey string) *DocCipher {
	t.Helper()
	c, err := NewDocCipher(hexKey)
	if err != nil {
		t.Fatalf("NewDocCipher: %v", err)
	}
	return c
}

func TestDocCipher_Open(t *testing.T) {
	a, b := mustDocCipher(t, docKeyA), mustDocCipher(t, docKeyB)
	plaintext := []byte("%PDF-1.7 passport")
	sealed, err := a.Seal(plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if !HasDocMarker(sealed) {
		t.Fatal("sealed document has no marker")
	}
	empty, err := a.Seal(nil)
	if err != nil {
		t.Fatal(err)
	}
	flip := func(i int) []byte {
		d := bytes.Clone(sealed)
		d[i] ^= 0xFF
		return d
	}

	cases := []struct {
		name    string
		cipher  *DocCipher
		data    []byte
		want    []byte
		wantErr error
	}{
		{name: "current format", cipher: a, data: sealed, want: plaintext},
		{name: "empty document", cipher: a, data: empty},
		{name: "legacy format", cipher: a, data: sealLegacy(t, docKeyA, plaintext), want: plaintext},
		{name: "current format, other key", cipher: b, data: sealed, wantErr: ErrDocKeyMismatch},
		{name: "legacy format, other key", cipher: b, data: sealLegacy(t, docKeyA, plaintext), wantErr: ErrDocDecrypt},
		{name: "unknown version", cipher: a, data: flip(len(docMagic)), wantErr: ErrDocVersion},
		{name: "damaged body", cipher: a, data: flip(len(sealed) - 1), wantErr: ErrDocDecrypt},
		{name: "only the magic", cipher: a, data: []byte(docMagic), wantErr: ErrDocDecrypt},
		{name: "header without a body", cipher: a, data: sealed[:docHeaderSize], wantErr: ErrDocDecrypt},
		{name: "plaintext", cipher: a, data: plaintext, wantErr: ErrDocDecrypt},
		{name: "empty file", cipher: a, wantErr: ErrDocDecrypt},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.cipher.Open(tc.data)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Open error = %v, want %v", err, tc.wantErr)
			}
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("Open = %q, want %q", got, tc.want)
			}
		})
	}
}

// The header is authenticated: relabelling a file with another key id must not
// make it pass as a document of that key.
func TestDocCipher_HeaderIsAuthenticated(t *testing.T) {
	a := mustDocCipher(t, docKeyA)
	sealed, err := a.Seal([]byte("payload"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.openSealed(sealed[docHeaderSize:], nil); !errors.Is(err, ErrDocDecrypt) {
		t.Fatalf("body opened without its header: err = %v", err)
	}
}

func TestNewDocCipher_RefusesBadKeyWithoutPrintingIt(t *testing.T) {
	for _, key := range []string{"", "not-hex-secret", "abcd1234", docKeyA + "ff"} {
		_, err := NewDocCipher(key)
		if err == nil {
			t.Fatalf("NewDocCipher(%q) = nil error, want an error", key)
		}
		if key != "" && strings.Contains(err.Error(), key) {
			t.Fatalf("error contains the key: %v", err)
		}
	}
}

// Production holds files in the legacy format: they must stay readable, and
// new uploads must carry the marker.
func TestLocalStorage_ReadsLegacyAndWritesMarker(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalStorage(dir, "http://localhost", "secret", docKeyA, "production")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "old.pdf"), sealLegacy(t, docKeyA, []byte("old")), 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.Upload(context.Background(), "new.pdf", strings.NewReader("new"), "application/pdf"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "new.pdf"))
	if err != nil {
		t.Fatal(err)
	}
	if !HasDocMarker(raw) {
		t.Fatal("uploaded file has no marker")
	}
	for name, want := range map[string]string{"old.pdf": "old", "new.pdf": "new"} {
		rc, err := store.OpenFile(name)
		if err != nil {
			t.Fatalf("OpenFile(%s): %v", name, err)
		}
		got, err := io.ReadAll(rc)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Fatalf("OpenFile(%s) = %q, want %q", name, got, want)
		}
	}
}

// A document sealed by saas-core's shared/infra/storage: the services of both
// repositories read the same volume, so the format must not drift.
func TestDocCipher_OpensDocumentOfSaasCore(t *testing.T) {
	sealed, err := hex.DecodeString("005144454e43000171bc2c112bd7f332313cd4fb20ada44e4a0eca70eb605c1c46dbda6f7ff7795af7f3b38c0c5114d706f2e110ab639a2c0dd6c5599a")
	if err != nil {
		t.Fatal(err)
	}
	got, err := mustDocCipher(t, docKeyA).Open(sealed)
	if err != nil || string(got) != "%PDF-1.7 passport" {
		t.Fatalf("Open = %q, %v", got, err)
	}
}
