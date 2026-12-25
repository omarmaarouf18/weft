package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/omarmaarouf18/weft/kit/httpx"
	storage "github.com/omarmaarouf18/weft/ports/saas-user/internal/docstorage"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/logsafe"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/store"
)

const (
	maxAccountEraseBodyBytes = 256 << 10
	maxAccountEraseUsers     = 1000
)

// CloseAccount takes accounts off the market while their deletion is pending, or puts them back.
//
// POST /users/internal/account/close
// Accepts: { "user_ids": ["..."], "closed": true }
//
// Closing answers 409 with what blocks the deletion. Only auth-service calls
// it: closed=true from DELETE /auth/user, closed=false when the user signs in
// again in time. It is safe to repeat.
func (u *UserService) CloseAccount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UserIDs []string `json:"user_ids"`
		Closed  *bool    `json:"closed"`
	}
	if !u.decodeAccountRequest(w, r, &req, &req.UserIDs) {
		return
	}
	if req.Closed == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "closed is required"})
		return
	}
	ctx := r.Context()
	if !*req.Closed {
		if err := u.store.SetAccountsClosed(ctx, req.UserIDs, false); err != nil {
			u.writeAccountEraseError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "open"})
		return
	}

	if u.accountEraseBlocked(w, r, req.UserIDs) {
		return
	}
	if err := u.store.SetAccountsClosed(ctx, req.UserIDs, true); err != nil {
		u.writeAccountEraseError(w, r, err)
		return
	}
	// A job can have been booked between the check and the closing.
	if u.accountEraseBlocked(w, r, req.UserIDs) {
		if err := u.store.SetAccountsClosed(context.WithoutCancel(ctx), req.UserIDs, false); err != nil {
			logsafe.Printf("[ERROR] account close: services of a refused deletion stay closed: %v", err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "closed"})
}

// EraseAccount removes the personal data of deleted accounts, or answers 409 with what blocks it.
//
// POST /users/internal/account/erase
// Accepts: { "user_ids": ["..."] }
//
// Only auth-service calls it, when the waiting time of a deletion is over. It
// is safe to repeat.
func (u *UserService) EraseAccount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UserIDs []string `json:"user_ids"`
	}
	if !u.decodeAccountRequest(w, r, &req, &req.UserIDs) {
		return
	}
	ctx := r.Context()
	if u.accountEraseBlocked(w, r, req.UserIDs) {
		return
	}
	if err := u.deleteTenantPhotos(ctx, req.UserIDs); err != nil {
		u.writeAccountEraseError(w, r, err)
		return
	}
	if err := u.store.EraseAccountData(ctx, req.UserIDs); err != nil {
		u.writeAccountEraseError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "erased"})
}

// decodeAccountRequest checks the caller and decodes the body into req, whose
// user ids are at userIDs. On false the answer has been written.
func (u *UserService) decodeAccountRequest(w http.ResponseWriter, r *http.Request, req any, userIDs *[]string) bool {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed, use POST"})
		return false
	}
	if !u.peerIs(r, CallerAuth) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized internal caller"})
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAccountEraseBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return false
	}
	if len(*userIDs) == 0 || len(*userIDs) > maxAccountEraseUsers {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("user_ids must hold 1 to %d ids", maxAccountEraseUsers)})
		return false
	}
	for _, id := range *userIDs {
		if strings.TrimSpace(id) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "user_ids must not contain empty ids"})
			return false
		}
	}
	return true
}

// accountEraseBlocked writes the answer and returns true when the accounts
// cannot be erased now, or when that cannot be established.
func (u *UserService) accountEraseBlocked(w http.ResponseWriter, r *http.Request, userIDs []string) bool {
	blockers, err := u.store.AccountDeletionBlockers(r.Context(), userIDs)
	if err != nil {
		u.writeAccountEraseError(w, r, err)
		return true
	}
	if len(blockers) == 0 {
		return false
	}
	writeJSON(w, http.StatusConflict, struct {
		Error    string                 `json:"error"`
		Blockers []store.AccountBlocker `json:"blockers"`
	}{"account_deletion_blocked", blockers})
	return true
}

func (u *UserService) writeAccountEraseError(w http.ResponseWriter, r *http.Request, err error) {
	httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to erase account data", err)
}

// deleteTenantPhotos deletes the stored photo of every service of the tenants.
// Unlike deleteServicePhotoObject it reports a failure: once the service
// record is gone nothing points at the file any more.
func (u *UserService) deleteTenantPhotos(ctx context.Context, tenantIDs []string) error {
	services, err := u.store.GetServicesByTenants(ctx, tenantIDs)
	if err != nil {
		return err
	}
	for _, svc := range services {
		key := svc.PhotoURL
		// Same ownership rule as deleteServicePhotoObject.
		if !strings.HasPrefix(key, "services/"+svc.ID+"/") && !strings.HasPrefix(key, "services/"+svc.TenantID+"/") {
			continue
		}
		deleter, ok := u.storage.(storage.Deleter)
		if !ok {
			return errors.New("photo storage unavailable")
		}
		if err := deleter.Delete(ctx, key); err != nil {
			return fmt.Errorf("delete photo of service %s: %w", svc.ID, err)
		}
	}
	return nil
}
