// Experimental: the Go API of this package is not covered by the v1
// compatibility promise (docs/COMPATIBILITY.md, section 3) and may change in
// any release. The bytes it writes (format version, nonce, ciphertext) are a
// file format and stay covered (section 2.7).
//
// Package storage provides secure encrypted document and file storage.
package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"time"
)

var (
	// ErrKeyExists indicates an attempt to upload with an existing storage key.
	ErrKeyExists = errors.New("storage: key already exists")
	// ErrLinkUnsupported indicates that the underlying filesystem does not support hard links.
	ErrLinkUnsupported = errors.New("storage: hard links not supported by underlying filesystem")
	// ErrNotFound indicates that no object is stored under the key.
	ErrNotFound = errors.New("storage: object not found")
)

// Storage defines the interface for secure document and attachment storage.
type Storage interface {
	Upload(ctx context.Context, key string, reader io.Reader, contentType string) error
	OpenFile(key string) (io.ReadCloser, error)
	// Size returns the plaintext size of the stored object in bytes, without
	// decrypting it (used for Content-Length). A missing object is ErrNotFound.
	Size(key string) (int64, error)
	// Delete removes the stored object. A missing object is not an error, so
	// Delete is idempotent.
	Delete(ctx context.Context, key string) error
}

// LocalStorage implements Storage using local disk with AES-256-GCM encryption at rest and os.Root containment.
type LocalStorage struct {
	baseDir string
	root    *os.Root
	ring    *keyring
}

// isCanonicalUUID reports whether key is a canonical lowercase UUID
// (8-4-4-4-12 hex digits). Hand-written instead of a regexp: no compiled
// pattern on the heap at program start, and no regexp package linked in.
func isCanonicalUUID(key string) bool {
	if len(key) != 36 {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
				return false
			}
		}
	}
	return true
}

func validateUUIDKey(key string) error {
	if !isCanonicalUUID(key) {
		return fmt.Errorf("storage: invalid key %q: must be a canonical lowercase UUID", key)
	}
	return nil
}

func isEscapeError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "escapes from parent") || strings.Contains(msg, "outside the root")
}

func isLinkUnsupported(err error) bool {
	if errors.Is(err, errors.ErrUnsupported) {
		return true
	}
	var linkErr *os.LinkError
	if errors.As(err, &linkErr) {
		if errors.Is(linkErr.Err, errors.ErrUnsupported) {
			return true
		}
		var errno syscall.Errno
		if errors.As(linkErr.Err, &errno) {
			return errno == syscall.ENOSYS || errno == syscall.EOPNOTSUPP || errno == syscall.EXDEV || errno == syscall.EPERM
		}
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno == syscall.ENOSYS || errno == syscall.EOPNOTSUPP || errno == syscall.EXDEV || errno == syscall.EPERM
	}
	return false
}

func sweepStaleTempFiles(r *os.Root, maxAge time.Duration) {
	entries, err := fs.ReadDir(r.FS(), ".")
	if err != nil {
		return
	}
	now := time.Now()
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() && strings.HasPrefix(name, ".upload-") && strings.HasSuffix(name, ".tmp") {
			info, err := entry.Info()
			if err != nil {
				continue
			}
			if now.Sub(info.ModTime()) > maxAge {
				_ = r.Remove(name)
			}
		}
	}
}

// NewLocalStorage initializes a new LocalStorage with AES-256-GCM encryption
// at rest and os.Root containment. encKey is DOCUMENT_ENCRYPTION_KEY: one
// 64-hex key, or a keyring "kid:hex,kid:hex" whose first key encrypts and
// whose every key decrypts, plus optionally one key without an id for files
// written before the keyring (see parseKeyring). Rotate by putting a new key
// first, then Reencrypt the old files and drop the old key.
func NewLocalStorage(baseDir, encKey, appEnv string) (*LocalStorage, error) {
	ring, err := parseKeyring(encKey, appEnv)
	if err != nil {
		return nil, fmt.Errorf("storage: failed to create encryption cipher: %w", err)
	}

	if err := os.MkdirAll(baseDir, 0700); err != nil {
		return nil, fmt.Errorf("storage: failed to create base directory: %w", err)
	}

	root, err := os.OpenRoot(baseDir)
	if err != nil {
		return nil, fmt.Errorf("storage: failed to open base directory root: %w", err)
	}

	sweepStaleTempFiles(root, 1*time.Hour)

	return &LocalStorage{
		baseDir: baseDir,
		root:    root,
		ring:    ring,
	}, nil
}

// Close closes the underlying base directory root handle.
func (l *LocalStorage) Close() error {
	if l.root != nil {
		return l.root.Close()
	}
	return nil
}

func (l *LocalStorage) createTemp() (*os.File, string, error) {
	for i := 0; i < 100; i++ {
		var b [16]byte
		if _, err := rand.Read(b[:]); err != nil {
			return nil, "", fmt.Errorf("storage: failed to generate temp file name: %w", err)
		}
		name := fmt.Sprintf(".upload-%x.tmp", b)
		f, err := l.root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
		if err == nil {
			return f, name, nil
		}
		if !errors.Is(err, os.ErrExist) && !os.IsExist(err) {
			return nil, "", fmt.Errorf("storage: failed to create temporary file: %w", err)
		}
	}
	return nil, "", errors.New("storage: failed to create temporary file: too many collisions")
}

// Upload writes an encrypted document file to the local disk within os.Root.
func (l *LocalStorage) Upload(ctx context.Context, key string, reader io.Reader, contentType string) error {
	if err := validateUUIDKey(key); err != nil {
		return err
	}

	// Check containment and existence within root
	if _, err := l.root.Stat(key); err == nil {
		return ErrKeyExists
	} else if isEscapeError(err) {
		return fmt.Errorf("storage: directory traversal detected: %w", err)
	}

	if _, err := l.root.Lstat(key); err == nil {
		return ErrKeyExists
	} else if isEscapeError(err) {
		return fmt.Errorf("storage: directory traversal detected: %w", err)
	}

	ciphertext, err := l.seal(key, reader)
	if err != nil {
		return err
	}
	tmpName, err := l.writeTemp(ciphertext)
	if err != nil {
		return err
	}
	defer func() {
		_ = l.root.Remove(tmpName)
	}()

	if err := l.root.Link(tmpName, key); err != nil {
		if errors.Is(err, os.ErrExist) || os.IsExist(err) {
			return ErrKeyExists
		}
		if isLinkUnsupported(err) {
			return fmt.Errorf("%w: %v", ErrLinkUnsupported, err)
		}
		if isEscapeError(err) {
			return fmt.Errorf("storage: directory traversal detected: %w", err)
		}
		return fmt.Errorf("storage: failed to publish destination file: %w", err)
	}

	return nil
}

// seal reads the plaintext into one buffer right after room for the header
// and seals it in place, so an upload holds about one copy in memory.
func (l *LocalStorage) seal(key string, reader io.Reader) ([]byte, error) {
	prefix, aead := l.ring.writeHeader()
	hdr := len(prefix) + aead.NonceSize()
	buf := bytes.NewBuffer(make([]byte, hdr, hdr+bytes.MinRead))
	if _, err := buf.ReadFrom(reader); err != nil {
		return nil, fmt.Errorf("storage: failed to read file content: %w", err)
	}
	data := buf.Bytes()
	copy(data, prefix)
	nonce := data[len(prefix):hdr]
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("storage: failed to generate nonce: %w", err)
	}
	aad := append(append([]byte(nil), prefix...), key...)
	return aead.Seal(data[:hdr], nonce, data[hdr:], aad), nil
}

// writeTemp writes data to a synced temporary file and returns its name.
func (l *LocalStorage) writeTemp(data []byte) (string, error) {
	tmpFile, tmpName, err := l.createTemp()
	if err != nil {
		return "", err
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		_ = l.root.Remove(tmpName)
		return "", fmt.Errorf("storage: failed to write encrypted file: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		_ = l.root.Remove(tmpName)
		return "", fmt.Errorf("storage: failed to sync temporary file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		_ = l.root.Remove(tmpName)
		return "", fmt.Errorf("storage: failed to close temporary file: %w", err)
	}
	return tmpName, nil
}

// Reencrypt rewrites the stored object with the active key (after a key
// rotation), atomically: readers see the old or the new file, never a
// partial one. Once every object written with an old key is re-encrypted,
// that key can leave DOCUMENT_ENCRYPTION_KEY.
func (l *LocalStorage) Reencrypt(ctx context.Context, key string) error {
	rc, err := l.OpenFile(key)
	if err != nil {
		return err
	}
	defer rc.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	ciphertext, err := l.seal(key, rc)
	if err != nil {
		return err
	}
	tmpName, err := l.writeTemp(ciphertext)
	if err != nil {
		return err
	}
	if err := l.root.Rename(tmpName, key); err != nil {
		_ = l.root.Remove(tmpName)
		return fmt.Errorf("storage: failed to replace %s: %w", key, err)
	}
	return nil
}

// OpenFile opens and decrypts the local file for reading using os.Root.
func (l *LocalStorage) OpenFile(key string) (io.ReadCloser, error) {
	if err := validateUUIDKey(key); err != nil {
		return nil, err
	}

	// #nosec G304 //nolint:gosec -- canonical UUID key validation and os.Root containment ensure file path stays within base directory
	data, err := l.root.ReadFile(key)
	if err != nil {
		if isEscapeError(err) {
			return nil, fmt.Errorf("storage: directory traversal detected: %w", err)
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, key)
		}
		return nil, fmt.Errorf("storage: failed to open file %s: %w", key, err)
	}

	prefix, aead, hdr, err := l.ring.readHeader(data)
	if err != nil {
		return nil, fmt.Errorf("storage: file %s: %w", key, err)
	}
	nonce, ciphertext := data[len(prefix):hdr], data[hdr:]
	aad := append(append([]byte(nil), prefix...), key...)
	// Decrypt in place (ciphertext[:0]): the format is one AES-GCM seal over
	// the whole file, so the plaintext is authenticated only after all of it
	// is read; holding one buffer instead of two halves the peak memory.
	plaintext, err := aead.Open(ciphertext[:0], nonce, ciphertext, aad)
	if err != nil {
		return nil, fmt.Errorf("storage: failed to decrypt file %s: %w", key, err)
	}

	return io.NopCloser(bytes.NewReader(plaintext)), nil
}

// Size returns the plaintext size of the object stored under key, computed
// from the on-disk size minus the fixed header and GCM tag (no decryption).
// Only a regular file inside the root counts; a missing key is ErrNotFound.
func (l *LocalStorage) Size(key string) (int64, error) {
	if err := validateUUIDKey(key); err != nil {
		return 0, err
	}
	info, err := l.root.Stat(key)
	if err != nil {
		if isEscapeError(err) {
			return 0, fmt.Errorf("storage: directory traversal detected: %w", err)
		}
		if errors.Is(err, fs.ErrNotExist) {
			return 0, fmt.Errorf("%w: %s", ErrNotFound, key)
		}
		return 0, fmt.Errorf("storage: failed to stat file %s: %w", key, err)
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("storage: %s is not a regular file", key)
	}
	hdr, overhead, err := l.headerOf(key)
	if err != nil {
		return 0, err
	}
	size := info.Size() - int64(hdr+overhead)
	if size < 0 {
		return 0, fmt.Errorf("storage: file %s is too short to contain valid header", key)
	}
	return size, nil
}

// Delete removes the object stored under key inside the root. It is
// idempotent: a missing key returns nil. The key must be a canonical UUID,
// and only a regular file or a symlink entry (the link itself, never its
// target) is removed; a directory is refused.
func (l *LocalStorage) Delete(ctx context.Context, key string) error {
	if err := validateUUIDKey(key); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := l.root.Lstat(key)
	if err != nil {
		if isEscapeError(err) {
			return fmt.Errorf("storage: directory traversal detected: %w", err)
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("storage: failed to stat file %s: %w", key, err)
	}
	if info.IsDir() {
		return fmt.Errorf("storage: %s is a directory, refusing to delete", key)
	}
	if err := l.root.Remove(key); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if isEscapeError(err) {
			return fmt.Errorf("storage: directory traversal detected: %w", err)
		}
		return fmt.Errorf("storage: failed to delete file %s: %w", key, err)
	}
	return nil
}

// headerOf reads only the header of key's file: its length and the cipher
// overhead, so Size needs no decryption.
func (l *LocalStorage) headerOf(key string) (int, int, error) {
	f, err := l.root.Open(key)
	if err != nil {
		return 0, 0, fmt.Errorf("storage: failed to open file %s: %w", key, err)
	}
	defer f.Close()
	head := make([]byte, 2+255+32)
	n, _ := io.ReadFull(f, head)
	_, aead, hdr, err := l.ring.readHeader(head[:n])
	if err != nil {
		return 0, 0, fmt.Errorf("storage: file %s: %w", key, err)
	}
	return hdr, aead.Overhead(), nil
}
