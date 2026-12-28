package main

import (
	"net/http"
	"strings"

	"github.com/omarmaarouf18/weft/kit/httpx"
)

// maxEraseUsers is saas-core's limit for one call: an owner and their staff.
const maxEraseUsers = 1000

// EraseAccount serves POST /notifications/internal/account/erase
// {"user_ids": [...], "contacts": ["email or phone", ...]}: it deletes the
// notifications of accounts that auth-service is erasing. Repeating it is
// safe, and anything but 200 makes auth-service keep the account record and
// try again.
func (n *Notify) EraseAccount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UserIDs  []string `json:"user_ids"`
		Contacts []string `json:"contacts"`
	}
	if err := decodeJSON(r.Body, &req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}
	if len(req.UserIDs) == 0 || len(req.UserIDs) > maxEraseUsers {
		writeErr(w, http.StatusBadRequest, "user_ids must hold 1 to 1000 ids")
		return
	}
	for _, vs := range [][]string{req.UserIDs, req.Contacts} {
		for _, v := range vs {
			// An empty contact would match every send without an address.
			if strings.TrimSpace(v) == "" {
				writeErr(w, http.StatusBadRequest, "user_ids and contacts must not contain empty values")
				return
			}
		}
	}
	if err := n.store.EraseAccountData(r.Context(), req.UserIDs, req.Contacts); err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to erase account data", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "erased"})
}
