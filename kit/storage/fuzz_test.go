package storage

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// FuzzStoredFile puts arbitrary bytes where an encrypted object is expected
// (a truncated write, disk corruption, someone else's file) and reads it both
// ways: OpenFile parses the header of the whole file, Size only its first
// bytes, and the two must agree. Only what this keyring sealed may open.
func FuzzStoredFile(f *testing.F) {
	const spec = "k2:2222222222222222222222222222222222222222222222222222222222222222," +
		"k1:1111111111111111111111111111111111111111111111111111111111111111," +
		"3333333333333333333333333333333333333333333333333333333333333333"
	dir := f.TempDir()
	s, err := NewLocalStorage(dir, spec, "production")
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { _ = s.Close() })

	// Real files, one per format and key.
	plaintexts := map[string]bool{}
	for text, one := range map[string]string{
		"v2 with the active key": spec,
		"":                       spec,
		"v2 with the old key":    "k1:1111111111111111111111111111111111111111111111111111111111111111",
		"v1 without a key id":    "3333333333333333333333333333333333333333333333333333333333333333",
	} {
		ring, err := parseKeyring(one, "production")
		if err != nil {
			f.Fatal(err)
		}
		sealed, err := (&LocalStorage{ring: ring}).seal(keyA, bytes.NewReader([]byte(text)))
		if err != nil {
			f.Fatal(err)
		}
		plaintexts[text] = true
		f.Add(sealed)
		f.Add(sealed[:len(sealed)-1])
		f.Add(sealed[:14])
	}
	for _, b := range [][]byte{
		nil, {0}, {formatV1}, {formatV2}, {formatV2, 255},
		bytes.Repeat([]byte{formatV1}, 13), bytes.Repeat([]byte{formatV2}, 13), bytes.Repeat([]byte{255}, 300),
		append([]byte{formatV2, 0}, make([]byte, 40)...),
		append([]byte{formatV2, 2, 'k', '2'}, make([]byte, 12)...),
	} {
		f.Add(b)
	}

	path := filepath.Join(dir, keyA)
	f.Fuzz(func(t *testing.T, data []byte) {
		// Clipped, so a read past the end panics instead of finding the spare
		// capacity os.ReadFile leaves.
		data = slices.Clip(data)
		if prefix, _, n, err := s.ring.readHeader(data); err == nil && (len(prefix) == 0 || n <= len(prefix) || n > len(data)) {
			t.Fatalf("a %d-byte header with a %d-byte prefix in a %d-byte file", n, len(prefix), len(data))
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		size, sizeErr := s.Size(keyA)
		if sizeErr == nil && (size < 0 || size > int64(len(data))) {
			t.Fatalf("Size = %d for a %d-byte file", size, len(data))
		}
		rc, err := s.OpenFile(keyA)
		if err != nil {
			return
		}
		defer rc.Close()
		plain, err := io.ReadAll(rc)
		if err != nil {
			t.Fatal(err)
		}
		if !plaintexts[string(plain)] {
			t.Fatalf("opened a file nobody sealed: %q", plain)
		}
		if sizeErr != nil || size != int64(len(plain)) {
			t.Fatalf("Size = %d, %v for %d bytes of plaintext", size, sizeErr, len(plain))
		}
	})
}
