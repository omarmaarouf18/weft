package docstorage

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLocalStorage(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "storage-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tempDir)

	secret := "super-secret-jwt-key-32-bytes-long!!"
	encKey := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" // 64 hex chars
	store, err := NewLocalStorage(tempDir, "http://localhost:8080", secret, encKey, "test")
	if err != nil {
		t.Fatalf("failed to create LocalStorage: %v", err)
	}

	ctx := context.Background()

	// 1. Test Upload success
	fileContent := "test document binary content"
	key := "tenant-1/docs/id_front.jpg"
	err = store.Upload(ctx, key, strings.NewReader(fileContent), "image/jpeg")
	if err != nil {
		t.Fatalf("Upload failed: %v", err)
	}

	// 2. Test Upload directory traversal protection
	err = store.Upload(ctx, "../../../etc/passwd", strings.NewReader("bad content"), "text/plain")
	if err == nil {
		t.Fatalf("expected upload directory traversal to be rejected, got nil")
	}

	// 3. Test OpenFile success
	rc, err := store.OpenFile(key)
	if err != nil {
		t.Fatalf("OpenFile failed: %v", err)
	}
	defer rc.Close()

	readBytes, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("failed to read file content: %v", err)
	}
	if string(readBytes) != fileContent {
		t.Errorf("Expected content %q, got %q", fileContent, string(readBytes))
	}

	// 4. Test OpenFile non-existent file
	_, err = store.OpenFile("tenant-1/docs/non-existent.png")
	if err == nil {
		t.Errorf("Expected error for non-existent file, got nil")
	}

	// 5. Test OpenFile directory traversal protection
	_, err = store.OpenFile("../../etc/passwd")
	if err == nil {
		t.Errorf("Expected error for directory traversal open, got nil")
	}

	// 6. Test Signed URL Generation & Validation
	signedURL, err := store.GetSignedURL(ctx, key, 5*time.Minute)
	if err != nil {
		t.Fatalf("GetSignedURL failed: %v", err)
	}
	if !strings.Contains(signedURL, "http://localhost:8080/auth/documents/view?token=") {
		t.Errorf("Unexpected signed URL format: %s", signedURL)
	}

	tokenStr := strings.TrimPrefix(signedURL, "http://localhost:8080/auth/documents/view?token=")
	valKey, err := store.ValidateSignedURLToken(tokenStr)
	if err != nil {
		t.Fatalf("ValidateSignedURLToken failed: %v", err)
	}
	if valKey != key {
		t.Errorf("Expected key %q, got %q", key, valKey)
	}

	// 7. Test Expired Signed URL Token
	expiredSignedURL, err := store.GetSignedURL(ctx, key, -1*time.Minute)
	if err != nil {
		t.Fatalf("GetSignedURL failed for expired token test: %v", err)
	}
	expiredTokenStr := strings.TrimPrefix(expiredSignedURL, "http://localhost:8080/auth/documents/view?token=")
	_, err = store.ValidateSignedURLToken(expiredTokenStr)
	if err == nil {
		t.Errorf("Expected error validating expired token, got nil")
	}

	// 8. Test Invalid Signature Token
	otherStore, err := NewLocalStorage(tempDir, "http://localhost:8080", "completely-different-secret-key-32b!", encKey, "test")
	if err != nil {
		t.Fatalf("failed to create otherStore: %v", err)
	}
	otherSignedURL, err := otherStore.GetSignedURL(ctx, key, 5*time.Minute)
	if err != nil {
		t.Fatalf("otherStore.GetSignedURL failed: %v", err)
	}
	otherTokenStr := strings.TrimPrefix(otherSignedURL, "http://localhost:8080/auth/documents/view?token=")
	_, err = store.ValidateSignedURLToken(otherTokenStr)
	if err == nil {
		t.Errorf("Expected validation failure for token signed by different secret, got nil")
	}

	// 9. Test Custom View Path & Claims (e.g. Chat Attachments)
	chatStore, err := NewLocalStorageWithPath(tempDir, "http://localhost:8080", "/chat/attachments/view", secret, encKey, "test")
	if err != nil {
		t.Fatalf("failed to create chatStore: %v", err)
	}
	claims := DocClaims{
		Key:      "tickets/t-1/att.pdf",
		TicketID: "t-1",
		UserID:   "user-123",
	}
	chatURL, err := chatStore.GetSignedURLWithClaims(ctx, "/chat/attachments/view", claims, 10*time.Minute)
	if err != nil {
		t.Fatalf("GetSignedURLWithClaims failed: %v", err)
	}
	if !strings.Contains(chatURL, "http://localhost:8080/chat/attachments/view?token=") {
		t.Errorf("Unexpected chat signed URL format: %s", chatURL)
	}
	chatTokenStr := strings.TrimPrefix(chatURL, "http://localhost:8080/chat/attachments/view?token=")
	valClaims, err := chatStore.ValidateSignedURLTokenWithClaims(chatTokenStr)
	if err != nil {
		t.Fatalf("ValidateSignedURLTokenWithClaims failed: %v", err)
	}
	if valClaims.Key != "tickets/t-1/att.pdf" || valClaims.TicketID != "t-1" || valClaims.UserID != "user-123" {
		t.Errorf("Unexpected claims: %+v", valClaims)
	}
}

// TestLocalStorage_RejectsSiblingPrefixEscape covers issue #27: the traversal
// guard must compare against the base directory plus a separator, so a key
// that resolves to a sibling such as "<base>-evil/x" is rejected. It also pins
// the key-equals-base decision: "" and "." resolve to the base directory
// itself, which is not a file, so Upload and OpenFile reject them.
func TestLocalStorage_RejectsSiblingPrefixEscape(t *testing.T) {
	base := t.TempDir()
	secret := "super-secret-jwt-key-32-bytes-long!!"
	encKey := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	store, err := NewLocalStorage(base, "http://localhost:8080", secret, encKey, "test")
	if err != nil {
		t.Fatalf("failed to create LocalStorage: %v", err)
	}

	// A real sibling directory whose name starts with the base directory's
	// name, so the old strings.HasPrefix(absDest, absBase) check passes.
	siblingKey := "../" + filepath.Base(base) + "-evil/x"
	if err := os.MkdirAll(filepath.Join(filepath.Dir(base), filepath.Base(base)+"-evil"), 0700); err != nil {
		t.Fatalf("failed to create sibling dir: %v", err)
	}

	cases := []struct {
		name    string
		key     string
		wantErr bool
	}{
		{name: "nested key inside base", key: "tenant/doc.jpg"},
		{name: "sibling prefix escape", key: siblingKey, wantErr: true},
		{name: "parent escape", key: "../../etc/passwd", wantErr: true},
		{name: "empty key equals base", key: "", wantErr: true},
		{name: "dot key equals base", key: ".", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			uploadErr := store.Upload(context.Background(), tc.key, strings.NewReader("payload"), "text/plain")
			_, openErr := store.OpenFile(tc.key)

			if tc.wantErr {
				if uploadErr == nil {
					t.Fatalf("Upload(%q) = nil, want a directory traversal error", tc.key)
				}
				if !strings.Contains(uploadErr.Error(), "directory traversal detected") {
					t.Fatalf("Upload(%q) error = %v, want directory traversal detected", tc.key, uploadErr)
				}
				if openErr == nil {
					t.Fatalf("OpenFile(%q) = nil error, want a directory traversal error", tc.key)
				}
				if !strings.Contains(openErr.Error(), "directory traversal detected") {
					t.Fatalf("OpenFile(%q) error = %v, want directory traversal detected", tc.key, openErr)
				}
				return
			}

			if uploadErr != nil {
				t.Fatalf("Upload(%q) failed: %v", tc.key, uploadErr)
			}
			if openErr != nil {
				t.Fatalf("OpenFile(%q) failed: %v", tc.key, openErr)
			}
			rc, err := store.OpenFile(tc.key)
			if err != nil {
				t.Fatalf("OpenFile(%q) failed: %v", tc.key, err)
			}
			defer rc.Close()
			got, err := io.ReadAll(rc)
			if err != nil {
				t.Fatalf("read %q: %v", tc.key, err)
			}
			if string(got) != "payload" {
				t.Fatalf("OpenFile(%q) = %q, want %q", tc.key, got, "payload")
			}
		})
	}
}

// TestCreateDocCipher_EnvironmentRules covers issue #29: an empty, invalid-hex
// or wrong-length DOCUMENT_ENCRYPTION_KEY is refused outside local/test, so
// the storage layer never silently falls back to an ephemeral or padded key
// in staging or a mistyped production environment. local/test keep the
// fallback.
func TestCreateDocCipher_EnvironmentRules(t *testing.T) {
	validKey := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	cases := []struct {
		name    string
		key     string
		env     string
		wantErr bool
	}{
		{name: "empty key staging", key: "", env: "staging", wantErr: true},
		{name: "empty key prod", key: "", env: "prod", wantErr: true},
		{name: "empty key Production", key: "", env: "Production", wantErr: true},
		{name: "empty key empty environment", key: "", env: "", wantErr: true},
		{name: "empty key local", key: "", env: "local"},
		{name: "empty key test", key: "", env: "test"},
		{name: "invalid hex staging", key: "not-a-hex-key", env: "staging", wantErr: true},
		{name: "invalid hex local", key: "not-a-hex-key", env: "local"},
		{name: "wrong length staging", key: "abcd", env: "staging", wantErr: true},
		{name: "wrong length test", key: "abcd", env: "test"},
		{name: "valid key staging", key: validKey, env: "staging"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := createDocCipher(tc.key, tc.env)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("createDocCipher(%q, %q) = nil error, want an error", tc.key, tc.env)
				}
				if !strings.Contains(err.Error(), "DOCUMENT_ENCRYPTION_KEY") {
					t.Fatalf("createDocCipher(%q, %q) error = %v, want it to name DOCUMENT_ENCRYPTION_KEY", tc.key, tc.env, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("createDocCipher(%q, %q) failed: %v", tc.key, tc.env, err)
			}
		})
	}
}

func TestLocalStorage_EncryptionAtRest(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "storage-test-enc-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tempDir)

	secret := "secret-jwt-key"
	encKey := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	store, err := NewLocalStorage(tempDir, "http://localhost:8080", secret, encKey, "test")
	if err != nil {
		t.Fatalf("failed to create LocalStorage: %v", err)
	}

	ctx := context.Background()
	plainContent := "Super confidential plaintext passport document"
	key := "kyc/user-1/passport.png"

	if err := store.Upload(ctx, key, strings.NewReader(plainContent), "image/png"); err != nil {
		t.Fatalf("Upload failed: %v", err)
	}

	rawBytes, err := os.ReadFile(tempDir + "/" + key)
	if err != nil {
		t.Fatalf("Failed to read raw on-disk file: %v", err)
	}

	if bytes.Contains(rawBytes, []byte(plainContent)) {
		t.Fatalf("Vulnerability detected: Raw file on disk contains unencrypted plaintext!")
	}

	rc, err := store.OpenFile(key)
	if err != nil {
		t.Fatalf("OpenFile failed: %v", err)
	}
	defer rc.Close()

	decryptedBytes, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("Failed to read decrypted content: %v", err)
	}

	if string(decryptedBytes) != plainContent {
		t.Fatalf("Decrypted content mismatch! Got %q, want %q", string(decryptedBytes), plainContent)
	}
}
