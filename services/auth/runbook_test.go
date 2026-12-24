package main

import (
	"net/http"
	"testing"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
)

// TestRunbookOTPKey follows docs/OPERATIONS.md "Rotating keys", one-time
// codes: OTP_KEY is replaced and auth redeployed, one instance at a time.
// The two instances share what production shares (the key-value store of
// pending codes and the users), and the signing keys stay the same.
// Access tokens stay valid until they expire, but a refresh token from before
// the switch is refused: the key also signs the stored refresh records. A code pending at the switch, or entered
// at the other version during the rollout, is refused and a new one
// works.
func TestRunbookOTPKey(t *testing.T) {
	sk, err := jwt.GenerateSigningKey("k1")
	if err != nil {
		t.Fatal(err)
	}
	env := func(otpKey string) map[string]string {
		return map[string]string{"APP_ENV": "test", "OTP_KEY": otpKey, "JWT_SIGNING_KEYS": sk.String()}
	}
	oldInstance := newHarnessEnv(t, env(randomSecret()))
	access, refresh, _ := oldInstance.login("email", "signed-in@example.com")
	pending := requestCode(t, oldInstance, "pending@example.com")

	// One instance rolls to the new OTP_KEY.
	newInstance := newHarnessEnv(t, env(randomSecret()))
	newInstance.a.kv, newInstance.a.users = oldInstance.a.kv, oldInstance.a.users

	if st, out := newInstance.do("GET", "/auth/me", access, nil); st != http.StatusOK {
		t.Fatalf("a user signed in before the rotation: /auth/me = %d %v", st, out)
	}
	if st, _ := newInstance.do("POST", "/auth/refresh", "", map[string]string{"refresh_token": refresh}); st != http.StatusUnauthorized {
		t.Fatalf("a refresh token from before the rotation: %d, want 401", st)
	}
	if st := verifyCode(newInstance, "pending@example.com", pending); st != http.StatusUnauthorized {
		t.Fatalf("a code issued under the old key, at the new instance: %d, want 401", st)
	}
	// During the rollout a code requested at one version and entered at
	// the other is refused too.
	fresh := requestCode(t, newInstance, "rollout@example.com")
	if st := verifyCode(oldInstance, "rollout@example.com", fresh); st != http.StatusUnauthorized {
		t.Fatalf("a new-key code at the instance not rolled yet: %d, want 401", st)
	}
	// Requesting a new code from the rolled instance signs the person in.
	again := requestCode(t, newInstance, "pending@example.com")
	if st := verifyCode(newInstance, "pending@example.com", again); st != http.StatusOK {
		t.Fatalf("a new code after the rotation: %d, want 200", st)
	}
	if st := verifyCode(newInstance, "rollout@example.com", fresh); st != http.StatusOK {
		t.Fatalf("a new-key code at the new instance: %d, want 200", st)
	}
}

// requestCode asks h for a code for dest and returns the code it sent.
func requestCode(t *testing.T, h *harness, dest string) string {
	t.Helper()
	if st, out := h.do("POST", "/auth/otp/request", "", map[string]string{"channel": "email", "destination": dest}); st != http.StatusAccepted {
		t.Fatalf("request a code for %s: %d %v", dest, st, out)
	}
	code := h.cap.code(t, dest)
	h.cap.mu.Lock()
	delete(h.cap.codes, dest)
	h.cap.mu.Unlock()
	return code
}

// verifyCode enters code for dest at h and returns the status.
func verifyCode(h *harness, dest, code string) int {
	st, _ := h.do("POST", "/auth/otp/verify", "", map[string]string{"channel": "email", "destination": dest, "code": code})
	return st
}
