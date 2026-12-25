package main

import (
	"log/slog"
	"net/http"
	"regexp"
	"strings"

	"github.com/omarmaarouf18/weft/kit/httpx"
)

// maxEraseUsers is saas-core's limit for one call: an owner and their staff.
const maxEraseUsers = 1000

// storedKey matches the keys this service gives its attachments.
var storedKey = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// EraseAccount serves POST /chat/internal/account/erase {"user_ids": [...]}:
// it deletes the messages, support tickets and attachments of accounts that
// saas-core's auth-service is erasing. Repeating it is safe, and anything but
// 200 makes auth-service keep the account record and try again.
func (a *Attachments) EraseAccount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UserIDs []string `json:"user_ids"`
	}
	if err := decodeJSON(r.Body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if len(req.UserIDs) == 0 || len(req.UserIDs) > maxEraseUsers {
		writeErr(w, http.StatusBadRequest, "user_ids must hold 1 to 1000 ids")
		return
	}
	for _, id := range req.UserIDs {
		if strings.TrimSpace(id) == "" {
			writeErr(w, http.StatusBadRequest, "user_ids must not contain empty ids")
			return
		}
	}

	ctx := r.Context()
	fail := func(err error) {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to erase account data", err)
	}
	keys, err := a.chat.store.AccountAttachmentKeys(ctx, req.UserIDs)
	if err != nil {
		fail(err)
		return
	}
	// The messages hold the only reference to the files, so they stay until
	// every file is gone.
	foreign := 0
	for _, key := range keys {
		if !storedKey.MatchString(key) {
			// Written by the original chat-service: its files are on another
			// volume, which this service does not mount. Failing here would
			// block the erase for good.
			foreign++
			continue
		}
		if a.files == nil {
			storageUnavailable(w, r)
			return
		}
		if err := a.files.Delete(ctx, key); err != nil {
			fail(err)
			return
		}
	}
	if foreign > 0 {
		a.chat.log.Warn("account erase: attachments of the original chat-service are not in this storage", slog.Int("count", foreign))
	}
	if err := a.chat.store.EraseAccountData(ctx, req.UserIDs); err != nil {
		fail(err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "erased"})
}
