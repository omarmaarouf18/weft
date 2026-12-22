package storage

import (
	"bytes"
	"context"
	"encoding/hex"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Golden files pin the encrypted-file format of v1.0 (docs/COMPATIBILITY.md, "Persisted and wire
// formats"): a file written by v1.0 must open in every v1.x, with the same key spec. testdata/v1/
// holds a file in the single-key format, testdata/v2/ one in the keyring format with its key id. The
// keys are public test data. If a test here fails, the on-disk format changed, which v1 does not do;
// if a change is ever intended, regenerate with
//
//	go test ./storage -run TestGolden -update
//
// and read the diff as a breaking change.

var update = flag.Bool("update", false, "rewrite the golden files in testdata/")

const (
	goldenPlain = "weft golden document\n"
	// The file name is part of the authenticated data, so the fixtures keep their names.
	goldenName = "5b0d0a54-3d14-4a1c-a59c-6e1d3f9c7a10"
)

var (
	goldenKeyA = hex.EncodeToString(bytes.Repeat([]byte{0xA1}, 32))
	goldenKeyB = hex.EncodeToString(bytes.Repeat([]byte{0xB2}, 32))
)

// goldenCase is one format: the DOCUMENT_ENCRYPTION_KEY that writes it and the header it starts with.
type goldenCase struct {
	dir    string
	spec   string
	header []byte
}

func goldenCases() []goldenCase {
	return []goldenCase{
		{"v1", goldenKeyA, []byte{formatV1}},
		{"v2", "k2:" + goldenKeyB + "," + goldenKeyA, append([]byte{formatV2, 2}, "k2"...)},
	}
}

func TestGolden(t *testing.T) {
	for _, c := range goldenCases() {
		t.Run(c.dir, func(t *testing.T) {
			fixture := filepath.Join("testdata", c.dir, goldenName)
			if *update {
				dir := t.TempDir()
				s, err := NewLocalStorage(dir, c.spec, "production")
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				if err := s.Upload(context.Background(), goldenName, strings.NewReader(goldenPlain), "text/plain"); err != nil {
					t.Fatal(err)
				}
				b, err := os.ReadFile(filepath.Join(dir, goldenName)) // #nosec G304 -- temp dir
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(fixture), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(fixture, b, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			golden, err := os.ReadFile(fixture) // #nosec G304 -- fixed fixture path
			if err != nil {
				t.Fatalf("%v: run go test -run TestGolden -update to create it", err)
			}

			t.Run("the file written by v1.0 still opens", func(t *testing.T) {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, goldenName), golden, 0o600); err != nil {
					t.Fatal(err)
				}
				s, err := NewLocalStorage(dir, c.spec, "production")
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				rc, err := s.OpenFile(goldenName)
				if err != nil {
					t.Fatalf("v1.0 file refused: %v", err)
				}
				defer rc.Close()
				got, _ := io.ReadAll(rc)
				if string(got) != goldenPlain {
					t.Fatalf("plaintext = %q, want %q", got, goldenPlain)
				}
				if n, err := s.Size(goldenName); err != nil || n != int64(len(goldenPlain)) {
					t.Fatalf("Size = %d, %v; want %d", n, err, len(goldenPlain))
				}
			})

			t.Run("a file written today has the v1.0 layout", func(t *testing.T) {
				dir := t.TempDir()
				s, err := NewLocalStorage(dir, c.spec, "production")
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				if err := s.Upload(context.Background(), goldenName, strings.NewReader(goldenPlain), "text/plain"); err != nil {
					t.Fatal(err)
				}
				now, err := os.ReadFile(filepath.Join(dir, goldenName)) // #nosec G304 -- temp dir
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.HasPrefix(now, c.header) || !bytes.HasPrefix(golden, c.header) {
					t.Fatalf("header changed: now % x, v1.0 % x, want prefix % x", now[:len(c.header)], golden[:len(c.header)], c.header)
				}
				// header, a 12-byte nonce, the ciphertext (as long as the plaintext) and a 16-byte GCM tag
				if len(now) != len(golden) || len(golden) != len(c.header)+12+len(goldenPlain)+16 {
					t.Fatalf("file length: now %d, v1.0 %d, layout says %d", len(now), len(golden), len(c.header)+12+len(goldenPlain)+16)
				}
			})

			t.Run("a changed byte is refused", func(t *testing.T) {
				dir := t.TempDir()
				bad := bytes.Clone(golden)
				bad[len(bad)-1] ^= 1
				if err := os.WriteFile(filepath.Join(dir, goldenName), bad, 0o600); err != nil {
					t.Fatal(err)
				}
				s, err := NewLocalStorage(dir, c.spec, "production")
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				if _, err := s.OpenFile(goldenName); err == nil {
					t.Fatal("a corrupted file opens")
				}
			})
		})
	}

	t.Run("a keyring reads a file in the single-key format when it holds that key", func(t *testing.T) {
		golden, err := os.ReadFile(filepath.Join("testdata", "v1", goldenName)) // #nosec G304 -- fixed fixture path
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, goldenName), golden, 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := NewLocalStorage(dir, "k2:"+goldenKeyB+","+goldenKeyA, "production") // the v2 spec: k2 first, the old key without an id
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		rc, err := s.OpenFile(goldenName)
		if err != nil {
			t.Fatalf("a v1 file is refused by a keyring that holds its key: %v", err)
		}
		defer rc.Close()
		if got, _ := io.ReadAll(rc); string(got) != goldenPlain {
			t.Fatalf("plaintext = %q", got)
		}
	})
}
