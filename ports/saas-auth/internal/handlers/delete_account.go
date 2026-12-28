package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/svcclient"
	storage "github.com/omarmaarouf18/weft/ports/saas-auth/internal/docstorage"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/logsafe"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/models"
)

const (
	// AccountEraseCallTimeout bounds one call to another service.
	AccountEraseCallTimeout = 10 * time.Second
	// accountEraseTimeout bounds closing or erasing one account.
	accountEraseTimeout = 40 * time.Second
	// maxDeleteAccountBodyBytes: the body is one password.
	maxDeleteAccountBodyBytes = 4 << 10
	// maxAccountEraseReplyBytes bounds the reply read from another service.
	maxAccountEraseReplyBytes = 64 << 10

	// accountDeletionDelay is how long a closed account can be brought back by
	// signing in. The app and the public page state it.
	accountDeletionDelay = 30 * 24 * time.Hour

	userClosePath = "/users/internal/account/close"

	errCodeAccountDeletionBlocked = "account_deletion_blocked"
)

// accountBlocker is one reason user-service gives for refusing a deletion:
// open_jobs, wallet_balance or pending_payout.
type accountBlocker struct {
	Code  string `json:"code"`
	Count int64  `json:"count"`
}

// accountBlockedError is the 409 answer of user-service.
type accountBlockedError struct{ blockers []accountBlocker }

func (e *accountBlockedError) Error() string {
	return fmt.Sprintf("account deletion blocked: %v", e.blockers)
}

// DeleteAccount closes the caller's own account at once and has it erased after 30 days.
//
// DELETE /auth/user
// Accepts: { "password": "..." }
//
// Every session ends. Signing in within the 30 days brings the account back
// (reopenClosedAccount); after them StartAccountPurge erases it. An owner's
// staff is locked out and erased with the owner. Answers 409
// account_deletion_blocked, with the blockers, while the account has open jobs
// or unsettled money.
func (a *Auth) DeleteAccount(w http.ResponseWriter, r *http.Request) {
	claims, err := a.authenticateUser(r)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "missing or invalid authorization", err)
		return
	}
	user := a.store.GetByID(r.Context(), claims.UserID)
	if user == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "user not found"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxDeleteAccountBodyBytes)
	var req models.DeleteAccountRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}
	if req.Password == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "current password is required to delete the account"})
		return
	}

	clientIP := a.getClientIP(r)
	for _, key := range []string{clientIP, user.ID} {
		if denied(w, r, a.limiter.Check(key), "too many attempts. Please try again in %.0f seconds.") {
			return
		}
	}
	hash := []byte(user.Password)
	if len(hash) == 0 {
		hash = dummyBcryptHash // same cost as a real check; refused below
	}
	if err := bcrypt.CompareHashAndPassword(hash, []byte(req.Password)); err != nil || user.Password == "" {
		a.limiter.RecordFailure(clientIP)
		a.limiter.RecordFailure(user.ID)
		a.ship(r.Context(), "ACCOUNT_DELETE_WRONG_PASSWORD", "auth-service", user.ID, user.TenantID, "account deletion refused: wrong password", clientIP)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid password"})
		return
	}

	// From here on a client that hangs up must not stop the work halfway.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), accountEraseTimeout)
	defer cancel()

	accounts, err := a.accountWithStaff(ctx, user)
	if err != nil {
		a.writeAccountDeleteFailed(w, r, user, clientIP, "employee lookup", err)
		return
	}
	ids := accountIDs(accounts)

	// First, because it is the only step that can refuse: a user who is
	// refused stays signed in and can finish the open jobs.
	if err := a.callAccountErase(ctx, a.erase.User, userClosePath, map[string]any{"user_ids": ids, "closed": true}); err != nil {
		a.writeAccountDeleteFailed(w, r, user, clientIP, "closing", err)
		return
	}
	deleteAfter := time.Now().UTC().Add(accountDeletionDelay).Truncate(time.Second)
	if err := a.store.ScheduleDeletion(ctx, user.ID, deleteAfter); err != nil {
		// The account stays open, so its services must too.
		if undoErr := a.callAccountErase(ctx, a.erase.User, userClosePath, map[string]any{"user_ids": ids, "closed": false}); undoErr != nil {
			err = errors.Join(err, undoErr)
		}
		a.writeAccountDeleteFailed(w, r, user, clientIP, "scheduling", err)
		return
	}
	for _, id := range ids {
		if err := a.revokeAll(ctx, id); err != nil {
			a.writeAccountDeleteFailed(w, r, user, clientIP, "session revocation", err)
			return
		}
	}

	a.ship(ctx, "ACCOUNT_DELETE_SCHEDULED", "auth-service", user.ID, user.TenantID, fmt.Sprintf("role=%s staff_accounts=%d delete_after=%s", user.Role, len(ids)-1, deleteAfter.Format(time.RFC3339)), clientIP)
	writeJSON(w, http.StatusOK, map[string]string{"status": "scheduled", "delete_after": deleteAfter.Format(time.RFC3339)})
}

// accountWithStaff returns the user and, for an owner, the staff accounts:
// they belong to the owner's business and share its fate.
func (a *Auth) accountWithStaff(ctx context.Context, user *models.User) ([]*models.User, error) {
	accounts := []*models.User{user}
	if user.Role == models.RoleOwner {
		employees, err := a.store.GetEmployeesByOwner(ctx, user.ID)
		if err != nil {
			return nil, err
		}
		accounts = append(accounts, employees...)
	}
	return accounts, nil
}

func accountIDs(accounts []*models.User) []string {
	ids := make([]string, 0, len(accounts))
	for _, acc := range accounts {
		ids = append(ids, acc.ID)
	}
	return ids
}

// reopenClosedAccount runs right before a sign-in hands out its token. It
// brings back an account that is waiting for deletion and reports that as
// restored. ok is false when the user must not get in, and then the answer has
// been written: the waiting time is over, or the user works for an owner whose
// account is closed.
func (a *Auth) reopenClosedAccount(w http.ResponseWriter, r *http.Request, user *models.User) (restored, ok bool) {
	ctx := r.Context()
	if user.Role == models.RoleEmployee {
		if owner := a.store.GetByID(ctx, user.OwnerID); owner != nil && owner.DeleteAfter != nil {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "the business account is closed. please contact your tenant owner."})
			return false, false
		}
	}
	if user.DeleteAfter == nil {
		return false, true
	}

	if time.Now().Before(*user.DeleteAfter) {
		// Before the flag is cleared: once it is, nothing would reopen them.
		if user.Role == models.RoleOwner {
			if err := a.callAccountErase(ctx, a.erase.User, userClosePath, map[string]any{"user_ids": []string{user.ID}, "closed": false}); err != nil {
				httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "the account cannot be restored right now, please sign in again", err)
				return false, false
			}
		}
		done, err := a.store.CancelDeletion(ctx, user.ID, time.Now())
		if err != nil {
			httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "the account cannot be restored right now, please sign in again", err)
			return false, false
		}
		if done {
			a.ship(ctx, "ACCOUNT_DELETE_CANCELLED", "auth-service", user.ID, user.TenantID, "the user signed in again", a.getClientIP(r))
			return true, true
		}
	}
	// Due: to the outside the account no longer exists.
	writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid email or password"})
	return false, false
}

// StartAccountPurge erases the accounts whose waiting time is over, now and
// then every interval, until ctx ends. Every replica may run it: all steps can
// be repeated. The returned channel closes when the last run has ended.
func (a *Auth) StartAccountPurge(ctx context.Context, interval time.Duration) (stopped <-chan struct{}) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			a.purgeDueAccounts(ctx, time.Now())
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return done
}

// purgeDueAccounts erases the accounts due at now. One that fails is tried
// again on the next run and does not hold up the others.
func (a *Auth) purgeDueAccounts(ctx context.Context, now time.Time) {
	due, err := a.store.AccountsDueForDeletion(ctx, now)
	if err != nil {
		logsafe.Printf("[ERROR] account purge: %v", err)
		return
	}
	for _, user := range due {
		if ctx.Err() != nil {
			return
		}
		if err := a.eraseAccount(ctx, user); err != nil {
			logsafe.Printf("[ERROR] account purge: user %s: %v", user.ID, err)
			a.ship(ctx, "ACCOUNT_DELETE_FAILED", "auth-service", user.ID, user.TenantID, err.Error(), "")
		}
	}
}

// eraseAccount erases the account, with its staff, in every service.
//
// There is no transaction across services, so the order makes a failure safe
// to repeat: the user record goes last.
func (a *Auth) eraseAccount(ctx context.Context, user *models.User) error {
	ctx, cancel := context.WithTimeout(ctx, accountEraseTimeout)
	defer cancel()

	accounts, err := a.accountWithStaff(ctx, user)
	if err != nil {
		return fmt.Errorf("employee lookup: %w", err)
	}
	ids := accountIDs(accounts)
	contacts := make([]string, 0, 2*len(accounts))
	for _, acc := range accounts {
		for _, c := range []string{acc.Email, acc.Phone} {
			if c != "" {
				contacts = append(contacts, c)
			}
		}
	}

	steps := []struct {
		name string
		run  func() error
	}{
		// Normally a repeat of what DeleteAccount did: no session may write
		// new data behind the erase.
		{"session revocation", func() error {
			for _, id := range ids {
				if err := a.revokeAll(ctx, id); err != nil {
					return err
				}
			}
			return nil
		}},
		// user-service before the others: it is the only one that can refuse.
		{"user-service", func() error {
			return a.callAccountErase(ctx, a.erase.User, "/users/internal/account/erase", map[string]any{"user_ids": ids})
		}},
		{"chat-service", func() error {
			return a.callAccountErase(ctx, a.erase.Chat, "/chat/internal/account/erase", map[string]any{"user_ids": ids})
		}},
		{"notification-service", func() error {
			return a.callAccountErase(ctx, a.erase.Notification, "/notifications/internal/account/erase", map[string]any{"user_ids": ids, "contacts": contacts})
		}},
		{"identity documents", func() error { return a.deleteIdentityDocuments(ctx, accounts) }},
		{"user records", func() error { return a.store.DeleteAccounts(ctx, ids) }},
	}
	for _, st := range steps {
		if err := st.run(); err != nil {
			return fmt.Errorf("%s: %w", st.name, err)
		}
	}
	a.ship(ctx, "ACCOUNT_DELETED", "auth-service", user.ID, user.TenantID, fmt.Sprintf("role=%s staff_accounts=%d", user.Role, len(ids)-1), "")
	return nil
}

// writeAccountDeleteFailed answers a deletion that stopped at step: 409 with
// the blockers when user-service refused it, else 503 so the user retries.
func (a *Auth) writeAccountDeleteFailed(w http.ResponseWriter, r *http.Request, user *models.User, clientIP, step string, err error) {
	var blocked *accountBlockedError
	if errors.As(err, &blocked) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":    errCodeAccountDeletionBlocked,
			"message":  "the account has open jobs or unsettled money",
			"blockers": blocked.blockers,
		})
		return
	}
	a.ship(r.Context(), "ACCOUNT_DELETE_FAILED", "auth-service", user.ID, user.TenantID, "account deletion stopped at: "+step, clientIP)
	httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "account deletion is temporarily unavailable, please sign in and try again", fmt.Errorf("%s: %w", step, err))
}

// callAccountErase posts body to another service's internal account endpoint.
// Anything but 200 is an error; a service that is not configured is one too,
// because skipping it would report data as deleted that is not.
func (a *Auth) callAccountErase(ctx context.Context, svc *svcclient.Client, path string, body map[string]any) error {
	if svc == nil {
		return fmt.Errorf("no service configured for %s", path)
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := svc.NewRequest(ctx, http.MethodPost, path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	a.withLegacyToken(req)
	resp, err := svc.Send(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusConflict:
		var reply struct {
			Error    string           `json:"error"`
			Blockers []accountBlocker `json:"blockers"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxAccountEraseReplyBytes)).Decode(&reply); err == nil && reply.Error == errCodeAccountDeletionBlocked {
			return &accountBlockedError{blockers: reply.Blockers}
		}
	}
	return fmt.Errorf("%s answered %d", path, resp.StatusCode)
}

// deleteIdentityDocuments removes the KYC/KYE files of the accounts. Besides
// the keys on the record it tries every key an upload can have written: a
// photo sent again in another format leaves the first file behind.
func (a *Auth) deleteIdentityDocuments(ctx context.Context, accounts []*models.User) error {
	deleter, ok := a.storage.(storage.Deleter)
	if !ok {
		return errors.New("document storage cannot delete files")
	}
	for _, acc := range accounts {
		var keys []string
		for _, key := range []string{acc.IDFrontDoc, acc.IDBackDoc, acc.SelfieDoc, acc.BusinessProofDoc} {
			if key != "" {
				keys = append(keys, key)
			}
		}
		for _, kind := range []string{"kyb", "kye"} {
			for _, doc := range []string{"id_front", "id_back", "selfie", "business_proof"} {
				for _, ext := range []string{"jpg", "png", "pdf"} {
					keys = append(keys, fmt.Sprintf("%s/%s/%s.%s", kind, acc.ID, doc, ext))
				}
			}
		}
		for _, key := range keys {
			if err := deleter.Delete(ctx, key); err != nil {
				return fmt.Errorf("documents of user %s: %w", acc.ID, err)
			}
		}
	}
	return nil
}
