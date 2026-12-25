package docstorage

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
)

// On-disk format of an encrypted document.
//
// Version 1 (every file written since DOC-ENCRYPT-MARKER):
//
//	magic (7 bytes) | version (1 byte) | key id (8 bytes) | nonce (12 bytes) | ciphertext and tag
//
// The 16-byte header is authenticated as GCM additional data. The key id names
// the key that encrypted the file, so a tool can tell "encrypted with another
// key" from "not encrypted".
//
// Legacy (files written before that): nonce | ciphertext and tag. Nothing in
// such a file says that it is encrypted. Reading them stays supported.
const (
	docMagic      = "\x00QDENC\x00"
	docVersion1   = 0x01
	docKeyIDSize  = 8
	docHeaderSize = len(docMagic) + 1 + docKeyIDSize
	docKeySize    = 32
)

var (
	// ErrDocKeyMismatch means the file's header names a different key.
	ErrDocKeyMismatch = errors.New("storage: document is encrypted with a different key")
	// ErrDocVersion means the file's header has a format version this build
	// does not know.
	ErrDocVersion = errors.New("storage: unsupported document format version")
	// ErrDocDecrypt means the file is not a valid document under this key:
	// damaged, not encrypted, or a legacy file encrypted with another key.
	ErrDocDecrypt = errors.New("storage: document does not decrypt with this key")
)

// DocCipher encrypts and decrypts documents with one key.
type DocCipher struct {
	aead  cipher.AEAD
	keyID [docKeyIDSize]byte
}

// NewDocCipher returns the cipher for a key of 64 hex characters (32 bytes).
// Its errors never contain the key.
func NewDocCipher(hexKey string) (*DocCipher, error) {
	key, err := hex.DecodeString(hexKey)
	if err != nil {
		return nil, errors.New("storage: document key must be a valid hex string")
	}
	return newDocCipher(key)
}

func newDocCipher(key []byte) (*DocCipher, error) {
	if len(key) != docKeySize {
		return nil, fmt.Errorf("storage: document key must be exactly %d bytes, got %d bytes", docKeySize, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("storage: new cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("storage: new GCM: %w", err)
	}
	c := &DocCipher{aead: aead}
	// The id is stored in clear. A truncated hash of a random 256-bit key
	// does not help to find the key.
	sum := sha256.Sum256(append([]byte("qd-document-key-id\x00"), key...))
	copy(c.keyID[:], sum[:])
	return c, nil
}

// HasDocMarker reports whether data starts with the encrypted-document magic,
// whatever its version and key.
func HasDocMarker(data []byte) bool {
	return bytes.HasPrefix(data, []byte(docMagic))
}

// Seal encrypts plaintext in the current format.
func (c *DocCipher) Seal(plaintext []byte) ([]byte, error) {
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("storage: failed to generate nonce: %w", err)
	}
	out := make([]byte, 0, docHeaderSize+len(nonce)+len(plaintext)+c.aead.Overhead())
	out = append(out, docMagic...)
	out = append(out, docVersion1)
	out = append(out, c.keyID[:]...)
	out = append(out, nonce...)
	return c.aead.Seal(out, nonce, plaintext, out[:docHeaderSize]), nil
}

// Open decrypts a document in the current or the legacy format. It returns
// ErrDocKeyMismatch, ErrDocVersion or ErrDocDecrypt when it cannot.
func (c *DocCipher) Open(data []byte) ([]byte, error) {
	if !HasDocMarker(data) {
		return c.openSealed(data, nil)
	}
	if len(data) < docHeaderSize {
		return nil, ErrDocDecrypt
	}
	if data[len(docMagic)] != docVersion1 {
		return nil, ErrDocVersion
	}
	header := data[:docHeaderSize]
	if !bytes.Equal(header[len(docMagic)+1:], c.keyID[:]) {
		return nil, ErrDocKeyMismatch
	}
	return c.openSealed(data[docHeaderSize:], header)
}

func (c *DocCipher) openSealed(data, additional []byte) ([]byte, error) {
	nonceSize := c.aead.NonceSize()
	if len(data) < nonceSize {
		return nil, ErrDocDecrypt
	}
	plaintext, err := c.aead.Open(nil, data[:nonceSize], data[nonceSize:], additional)
	if err != nil {
		return nil, ErrDocDecrypt
	}
	return plaintext, nil
}
