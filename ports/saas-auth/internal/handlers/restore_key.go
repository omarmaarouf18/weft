package handlers

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/models"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/store"
)

// Android restore keys (saas-core issue #63). After a sign-in the app makes a key pair
// and registers the public half here. Android carries the private half to the
// user's next device, where the app signs in with it and the user types
// nothing. The key is revoked with the sessions (revokeAll) and on
// logout.

const (
	restoreChallengeTTL    = 5 * time.Minute
	restoreChallengePrefix = "auth:restorekey:challenge:"
	restoreRPName          = "Waddify"
	maxRestoreKeyBodyBytes = 16 << 10
	// maxRestoreUserIDLen is the WebAuthn limit for user.id.
	maxRestoreUserIDLen = 64

	errCodeRestoreKeysDisabled = "restore_keys_disabled"
	errCodeRestoreKeyInvalid   = "restore_key_invalid"
)

type restoreKeyRequest struct {
	// Credential is the JSON that Android returned, unchanged.
	Credential json.RawMessage `json:"credential"`
}

// restoreKeysReady answers 503 while the feature is not configured, and reports
// whether the handler may go on.
func (a *Auth) restoreKeysReady(w http.ResponseWriter, r *http.Request) bool {
	if a.restoreKeys.RPID == "" || a.restoreChallenges == nil {
		httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, errCodeRestoreKeysDisabled, "restore keys are not configured", nil)
		return false
	}
	return true
}

// restoreKeyUser returns the signed-in user, or nil after answering.
func (a *Auth) restoreKeyUser(w http.ResponseWriter, r *http.Request) *models.User {
	claims, err := a.authenticateUser(r)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "missing or invalid authorization", err)
		return nil
	}
	user := a.store.GetByID(r.Context(), claims.UserID)
	if user == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "user not found"})
		return nil
	}
	return user
}

// newRestoreChallenge stores a single-use challenge. userID is the user who
// may register with it, or empty for a sign-in.
func (a *Auth) newRestoreChallenge(ctx context.Context, userID string) (string, error) {
	b := make([]byte, 32)
	if _, err := cryptoRandRead(b); err != nil {
		return "", fmt.Errorf("restore challenge: %w", err)
	}
	challenge := base64.RawURLEncoding.EncodeToString(b)
	if err := a.restoreChallenges.Set(ctx, restoreChallengePrefix+challenge, []byte(userID), restoreChallengeTTL); err != nil {
		return "", fmt.Errorf("restore challenge: %w", err)
	}
	return challenge, nil
}

// takeRestoreChallenge uses the challenge up and reports whether it was issued
// for userID.
func (a *Auth) takeRestoreChallenge(ctx context.Context, challenge, userID string) (bool, error) {
	got, found, err := a.restoreChallenges.Take(ctx, restoreChallengePrefix+challenge)
	if err != nil {
		return false, fmt.Errorf("restore challenge: %w", err)
	}
	return found && string(got) == userID, nil
}

func writeRestoreUnavailable(w http.ResponseWriter, r *http.Request, err error) {
	httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "temporarily unavailable, please retry", err)
}

// RestoreKeyRegisterOptions returns the requestJson for Android's
// CreateRestoreCredentialRequest.
//
// POST /auth/restore-key/register/options (signed in)
func (a *Auth) RestoreKeyRegisterOptions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed, use POST"})
		return
	}
	if !a.restoreKeysReady(w, r) {
		return
	}
	user := a.restoreKeyUser(w, r)
	if user == nil {
		return
	}
	if len(user.ID) > maxRestoreUserIDLen {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to create the restore key", errors.New("user ID is longer than WebAuthn allows"))
		return
	}
	challenge, err := a.newRestoreChallenge(r.Context(), user.ID)
	if err != nil {
		writeRestoreUnavailable(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"challenge": challenge,
		"rp":        map[string]string{"id": a.restoreKeys.RPID, "name": restoreRPName},
		"user": map[string]string{
			"id":          base64.RawURLEncoding.EncodeToString([]byte(user.ID)),
			"name":        user.Username,
			"displayName": user.Username,
		},
		"pubKeyCredParams": []map[string]any{{"type": "public-key", "alg": -7}},
		"attestation":      "none",
		"authenticatorSelection": map[string]any{
			"requireResidentKey": true,
			"residentKey":        "required",
			"userVerification":   "discouraged",
		},
	})
}

// RegisterRestoreKey stores the key that Android made.
//
// POST /auth/restore-key/register (signed in)
// Accepts: { "credential": <responseJson of CreateRestoreCredentialResponse> }
func (a *Auth) RegisterRestoreKey(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed, use POST"})
		return
	}
	if !a.restoreKeysReady(w, r) {
		return
	}
	user := a.restoreKeyUser(w, r)
	if user == nil {
		return
	}
	req, ok := readRestoreKeyRequest(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	reg, err := a.restoreKeys.ParseRegistration(req.Credential)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, errCodeRestoreKeyInvalid, "invalid restore key", err)
		return
	}
	issued, err := a.takeRestoreChallenge(ctx, reg.Challenge, user.ID)
	if err != nil {
		writeRestoreUnavailable(w, r, err)
		return
	}
	if !issued {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, errCodeRestoreKeyInvalid, "invalid restore key", errors.New("unknown or used challenge"))
		return
	}

	err = a.store.AddRestoreKey(ctx, &models.RestoreKey{
		CredentialID: reg.CredentialID,
		UserID:       user.ID,
		PublicKey:    reg.PublicKey,
		CreatedAt:    time.Now().UTC(),
	})
	if errors.Is(err, store.ErrRestoreKeyTaken) {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, errCodeRestoreKeyInvalid, "invalid restore key", err)
		return
	}
	if err != nil {
		writeRestoreUnavailable(w, r, err)
		return
	}
	// If revokeAll ran since the check above, this key may have been
	// stored after its last delete and would outlive it.
	if _, err := a.authenticateUser(r); err != nil {
		if delErr := a.store.DeleteRestoreKey(context.WithoutCancel(ctx), user.ID, reg.CredentialID); delErr != nil {
			err = errors.Join(err, delErr)
			a.ship(ctx, "RESTORE_KEY_CLEANUP_FAILED", "auth-service", user.ID, user.TenantID, "a restore key registered while the sessions were revoked could not be deleted", a.getClientIP(r))
		}
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "missing or invalid authorization", err)
		return
	}

	a.ship(ctx, "RESTORE_KEY_REGISTERED", "auth-service", user.ID, user.TenantID, "restore key registered", a.getClientIP(r))
	writeJSON(w, http.StatusCreated, map[string]string{"status": "success", "credential_id": reg.CredentialID})
}

// RestoreKeyLoginOptions returns the requestJson for Android's
// GetRestoreCredentialOption. It is public: the new device does not know yet
// whose key it holds.
//
// POST /auth/restore-key/login/options
func (a *Auth) RestoreKeyLoginOptions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed, use POST"})
		return
	}
	if !a.restoreKeysReady(w, r) {
		return
	}
	challenge, err := a.newRestoreChallenge(r.Context(), "")
	if err != nil {
		writeRestoreUnavailable(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"challenge":        challenge,
		"rpId":             a.restoreKeys.RPID,
		"allowCredentials": []any{},
		"userVerification": "discouraged",
	})
}

// LoginWithRestoreKey signs the user in on a new device. The answer is that of
// POST /auth/login without 2FA: the key replaces both the password and the
// code. The key stays valid, since the old device may still hold it.
//
// Every refusal of the key is the same 401 restore_key_invalid; the app then
// clears its key and shows the login page. Failures are not counted against
// the address: a signature cannot be guessed, and an app holding a revoked key
// must not lock out the login that follows.
//
// POST /auth/restore-key/login
// Accepts: { "credential": <authenticationResponseJson of RestoreCredential> }
func (a *Auth) LoginWithRestoreKey(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed, use POST"})
		return
	}
	if !a.restoreKeysReady(w, r) {
		return
	}
	req, ok := readRestoreKeyRequest(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	refuse := func(reason error) {
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, errCodeRestoreKeyInvalid, "please sign in", reason)
	}

	assertion, err := a.restoreKeys.ParseAssertion(req.Credential)
	if err != nil {
		refuse(err)
		return
	}
	issued, err := a.takeRestoreChallenge(ctx, assertion.Challenge, "")
	if err != nil {
		writeRestoreUnavailable(w, r, err)
		return
	}
	if !issued {
		refuse(errors.New("unknown or used challenge"))
		return
	}
	key, err := a.store.GetRestoreKey(ctx, assertion.CredentialID)
	if err != nil {
		writeRestoreUnavailable(w, r, err)
		return
	}
	if key == nil {
		refuse(errors.New("unknown or revoked key"))
		return
	}
	if subtle.ConstantTimeCompare([]byte(key.UserID), []byte(assertion.UserID)) != 1 {
		refuse(errors.New("the key belongs to another user"))
		return
	}
	if err := assertion.Verify(key.PublicKey); err != nil {
		refuse(err)
		return
	}

	user := a.store.GetByID(ctx, key.UserID)
	if user == nil {
		refuse(errors.New("user not found"))
		return
	}
	if user.EffectiveAccountStatus() == models.AccountStatusSuspended {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "account is suspended"})
		return
	}
	// Only a sign-in the user makes on purpose reopens a closed account.
	if user.DeleteAfter != nil {
		refuse(errors.New("the account is waiting for deletion"))
		return
	}
	if _, ok := a.reopenClosedAccount(w, r, user); !ok { // staff of a closed owner
		return
	}

	token, err := a.generateToken(user.ID, string(user.Role), user.TenantID, user.Email, []string{"swk"})
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to generate token", err)
		return
	}
	// If the key is still there now, revokeAll has not started to end
	// the sessions, so it will end this one too.
	if used, err := a.store.TouchRestoreKey(ctx, key.CredentialID, time.Now().UTC()); err != nil {
		writeRestoreUnavailable(w, r, err)
		return
	} else if !used {
		refuse(errors.New("the key was revoked meanwhile"))
		return
	}

	a.ship(ctx, "RESTORE_KEY_LOGIN", "auth-service", user.ID, user.TenantID, "signed in with a restore key", a.getClientIP(r))
	response := map[string]any{
		"status":             "success",
		"message":            "authenticated",
		"user_id":            user.ID,
		"role":               user.Role,
		"username":           user.Username,
		"token":              token,
		"two_factor_enabled": user.Is2FAEnabled(),
	}
	if user.Role == models.RoleOwner {
		response["kyc_status"] = user.KYCStatus
	}
	writeJSON(w, http.StatusOK, response)
}

func readRestoreKeyRequest(w http.ResponseWriter, r *http.Request) (restoreKeyRequest, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRestoreKeyBodyBytes)
	var req restoreKeyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return req, false
	}
	if len(req.Credential) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "credential is required"})
		return req, false
	}
	return req, true
}
