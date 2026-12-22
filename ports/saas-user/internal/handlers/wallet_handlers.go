package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/logsafe"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/models"
)

// ---------------------------------------------------------------------------
// GET /users/wallet?tenant_id=xxx
// ---------------------------------------------------------------------------

func (u *UserService) GetWallet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use GET"})
		return
	}
	tenantID := httpx.BearerToken(r)
	if tenantID == "" {
		// Deprecated fallback: ?tenant_token= keeps the shipped mobile app
		// working (removal date TBD). Prefer Authorization: Bearer.
		tenantID = r.URL.Query().Get("tenant_token")
	}
	if tenantID == "" {
		tenantID = r.URL.Query().Get("tenant_id")
	}
	if tenantID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id required"})
		return
	}
	resolvedTenantID, err := u.resolveTokenWithRole(r.Context(), tenantID, "owner")
	if err != nil {
		if strings.Contains(err.Error(), "role mismatch") {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
		return
	}
	tenantID = resolvedTenantID
	wallet, err := u.store.GetOrCreateWallet(r.Context(), tenantID)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal server error", err)
		return
	}
	writeJSON(w, http.StatusOK, models.NewWalletResponse(wallet))
}

// ---------------------------------------------------------------------------
// POST /users/wallet/deposit
// ---------------------------------------------------------------------------

func (u *UserService) WalletDeposit(w http.ResponseWriter, r *http.Request) {
	ip := u.clientIP(r)
	if limited, remaining := u.depositLimiter.CheckAndRecord(ip); limited {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{
			"error": fmt.Sprintf("too many requests, locked out for %.0f seconds", remaining.Seconds()),
		})
		return
	}

	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}

	if !u.allowTestPaymentBypass || (u.appEnv != "local" && u.appEnv != "test") {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "payment gateway not yet integrated",
		})
		return
	}

	// Buffer the body so we can decode it for tenant-scoped rate limiting
	// and still have it available for the rest of the handler.
	// Bounded read for WalletDeposit (Q19 defense-in-depth)
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read request body: body too large or unreadable"})
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(bodyBytes))

	var req models.DepositRequest
	if err := json.NewDecoder(bytes.NewReader(bodyBytes)).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}
	if req.TenantToken != "" {
		req.TenantID = req.TenantToken
	}
	const maxDepositAmount = 1_000_000
	if req.TenantID == "" || req.Amount <= 0 || req.Amount > maxDepositAmount {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": fmt.Sprintf("tenant_id and positive amount up to %d required", maxDepositAmount),
		})
		return
	}
	// Cent-boundary discipline: sub-cent residues must never enter balances.
	req.Amount = roundMoney(req.Amount)
	if req.Amount == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "amount rounds to zero"})
		return
	}

	resolvedTenantID, err := u.resolveTokenWithRole(r.Context(), req.TenantID, "owner")
	if err != nil {
		if strings.Contains(err.Error(), "role mismatch") {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
		return
	}
	req.TenantID = resolvedTenantID

	// Secondary rate-limit key: tenant_id. Even if IP-based limiting is
	// somehow defeated, this catches repeated abuse against the same wallet.
	// Mirrors how auth-service locks on both client IP and email independently.
	tenantKey := "tenant:" + req.TenantID
	if limited, remaining := u.depositLimiter.CheckAndRecord(tenantKey); limited {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{
			"error": fmt.Sprintf("too many deposit requests for this tenant, locked out for %.0f seconds", remaining.Seconds()),
		})
		return
	}

	// Verify owner exists and has approved KYC
	kycStatus, err := u.checkKYC(req.TenantID)
	if err != nil {
		logsafe.Printf("[KYC BLOCKED/ERROR] Failed KYC check for owner %s: %v", req.TenantID, err)
		if errors.Is(err, ErrServiceUnavailable) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error":   "service_unavailable",
				"message": "Authentication service is temporarily unavailable. Please try again later.",
			})
			return
		}
		u.ship(r.Context(), "KYC_BLOCKED_ERROR", req.TenantID, req.TenantID, fmt.Sprintf("failed KYC check: %v", err), u.clientIP(r))
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "action blocked: unable to verify owner KYC status",
		})
		return
	}
	if kycStatus != "approved" {
		logsafe.Printf("[KYC BLOCKED] Owner %s attempted to deposit to wallet, but KYC status is %q", req.TenantID, kycStatus)
		u.ship(r.Context(), "KYC_BLOCKED", req.TenantID, req.TenantID, fmt.Sprintf("attempted to deposit, KYC status is %s", kycStatus), u.clientIP(r))
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "action blocked: owner KYC approval is pending",
		})
		return
	}

	// Paid tier membership check
	if !u.enforcePaidTier(w, r, req.TenantID, req.TenantID, "wallet_deposit", "Wallet deposits") {
		return
	}

	if err := u.store.Deposit(r.Context(), req.TenantID, req.Amount); err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal server error", err)
		return
	}
	wallet := u.store.GetWallet(r.Context(), req.TenantID)
	writeJSON(w, http.StatusOK, map[string]any{"message": "deposit successful", "wallet": models.NewWalletResponse(wallet)})
}

// ---------------------------------------------------------------------------
// GET /users/ledger?tenant_id=xxx
// ---------------------------------------------------------------------------

func (u *UserService) GetLedger(w http.ResponseWriter, r *http.Request) {
	ip := u.clientIP(r)
	if limited, remaining := u.ledgerIPLimiter.CheckAndRecord("get_ledger_ip:" + ip); limited {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{
			"error": fmt.Sprintf("too many requests, locked out for %.0f seconds", remaining.Seconds()),
		})
		return
	}

	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use GET"})
		return
	}
	tenantID := httpx.BearerToken(r)
	if tenantID == "" {
		// Deprecated fallback: ?tenant_token= keeps the shipped mobile app
		// working (removal date TBD). Prefer Authorization: Bearer.
		tenantID = r.URL.Query().Get("tenant_token")
	}
	if tenantID == "" {
		tenantID = r.URL.Query().Get("tenant_id")
	}
	if tenantID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id required"})
		return
	}
	resolvedTenantID, err := u.resolveTokenWithRole(r.Context(), tenantID, "owner")
	if err != nil {
		if strings.Contains(err.Error(), "role mismatch") {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
		return
	}
	tenantID = resolvedTenantID

	tenantKey := "ledger_tenant:" + tenantID
	if limited, remaining := u.ledgerLimiter.CheckAndRecord(tenantKey); limited {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{
			"error": fmt.Sprintf("too many ledger requests for this tenant, locked out for %.0f seconds", remaining.Seconds()),
		})
		return
	}

	// Server-side pagination: default page of 100, hard cap of 500, client
	// tunable via ?limit/&offset. Previously this endpoint serialized every
	// matching ledger document — an unbounded-response DoS surface.
	limit := int64(parseIntDefault(r.URL.Query().Get("limit"), 100))
	offset := int64(parseIntDefault(r.URL.Query().Get("offset"), 0))
	entries := u.store.GetLedger(r.Context(), tenantID, limit, offset)
	resp := make([]models.LedgerEntryResponse, 0, len(entries))
	for _, e := range entries {
		resp = append(resp, models.NewLedgerEntryResponse(e))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"count":   len(resp),
		"entries": resp,
		"limit":   limit,
		"offset":  offset,
	})
}

// RequestPayout processes a tenant owner's withdrawal request (POST /users/wallet/payout/request).
func (u *UserService) RequestPayout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	// PAY-COD-ONLY: payouts belong to the digital payment flow.
	if !u.digitalPaymentsAvailable() {
		writePaymentMethodUnavailable(w, "payouts are not available yet")
		return
	}

	ctx := r.Context()
	var req models.CreatePayoutRequestInput
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}

	tokenStr := r.Header.Get("Authorization")
	if strings.HasPrefix(tokenStr, "Bearer ") || strings.HasPrefix(tokenStr, "bearer ") {
		tokenStr = strings.TrimSpace(tokenStr[7:])
	}
	if tokenStr == "" {
		tokenStr = req.TenantToken
	}
	if tokenStr == "" {
		tokenStr = req.TenantID
	}
	if tokenStr == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id or authorization token is required"})
		return
	}

	resolvedTenantID, err := u.resolveTokenWithRole(r.Context(), tokenStr, "owner")
	if err != nil {
		if strings.Contains(err.Error(), "role mismatch") {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
		return
	}
	if u.payoutLimiter != nil {
		if limited, remaining := u.payoutLimiter.CheckAndRecord(resolvedTenantID); limited {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": fmt.Sprintf("too many requests; retry in %.0f seconds", remaining.Seconds())})
			return
		}
	}

	// Paid tier membership check
	if !u.enforcePaidTier(w, r, resolvedTenantID, resolvedTenantID, "request_payout", "Payout requests") {
		return
	}

	if req.Amount <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid payout amount: must be greater than 0"})
		return
	}

	payoutMethod := strings.ToLower(strings.TrimSpace(req.PayoutMethod))
	if payoutMethod == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "payout_method is required (e.g. bank_transfer, instapay, vodafone_cash)"})
		return
	}
	if payoutMethod != "bank_transfer" && payoutMethod != "instapay" && payoutMethod != "vodafone_cash" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid payout_method: must be bank_transfer, instapay, or vodafone_cash"})
		return
	}
	req.PayoutMethod = payoutMethod

	if len([]rune(req.AccountDetails)) > 500 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account_details cannot exceed 500 characters"})
		return
	}

	// Cent-boundary discipline for fund movements.
	req.Amount = roundMoney(req.Amount)
	if req.Amount == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid payout amount: must be greater than 0"})
		return
	}

	// Payout idempotency (QA audit Q1): a client network retry of the same
	// logical request previously created duplicate payout requests and
	// deducted funds twice. With an Idempotency-Key present (header first,
	// then body field), the request is reserved atomically; retries replay
	// the stored payout instead of double-deducting.
	idemKey := r.Header.Get("Idempotency-Key")
	if idemKey == "" {
		idemKey = r.Header.Get("X-Idempotency-Key")
	}
	if idemKey == "" {
		idemKey = strings.TrimSpace(req.IdempotencyKey)
	}

	payoutRecorded := false
	defer func() {
		if idemKey != "" && !payoutRecorded {
			u.releasePayoutIdempotencyReservation(resolvedTenantID, idemKey)
		}
	}()

	replayID, conflict := u.reservePayoutIdempotencyKey(resolvedTenantID, idemKey)
	if conflict {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error":   "duplicate_request_in_progress",
			"message": "An identical payout request is still being processed; retry shortly.",
		})
		return
	}
	if replayID != "" {
		if requests, listErr := u.store.GetPayoutRequests(ctx, resolvedTenantID); listErr == nil {
			for _, existing := range requests {
				if existing.ID == replayID {
					// Drop-in replay: identical top-level shape to the 201
					// create response so clients parse both identically;
					// the header signals this is not a new deduction.
					w.Header().Set("X-Idempotent-Replay", "true")
					writeJSON(w, http.StatusOK, existing)
					return
				}
			}
		}
		// Stored payout no longer resolvable: fall through and create fresh;
		// the save below overwrites the mapping with the new ID.
	}

	payoutReq, err := u.store.CreatePayoutRequest(ctx, resolvedTenantID, req)
	if err != nil {
		if strings.Contains(err.Error(), "insufficient withdrawable balance") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to create payout request", err)
		return
	}

	payoutRecorded = true
	u.savePayoutIdempotencyKey(resolvedTenantID, idemKey, payoutReq.ID)

	// #nosec G706 //nolint:gosec -- IDs are from verified JWT tokens and database, log injection not possible
	logsafe.Printf("[USER] Payout request created: id=%s tenant=%s amount=%.2f method=%s", payoutReq.ID, resolvedTenantID, payoutReq.Amount, payoutReq.PayoutMethod)
	writeJSON(w, http.StatusCreated, payoutReq)
}

// GetPayoutRequests retrieves historical payout requests for a tenant owner (GET /users/wallet/payout/requests).
func (u *UserService) GetPayoutRequests(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	ctx := r.Context()
	tokenStr := r.Header.Get("Authorization")
	if strings.HasPrefix(tokenStr, "Bearer ") || strings.HasPrefix(tokenStr, "bearer ") {
		tokenStr = strings.TrimSpace(tokenStr[7:])
	}
	if tokenStr == "" {
		tokenStr = r.URL.Query().Get("tenant_id")
	}
	if tokenStr == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id parameter or authorization token is required"})
		return
	}

	resolvedTenantID, err := u.resolveTokenWithRole(r.Context(), tokenStr, "owner")
	if err != nil {
		if strings.Contains(err.Error(), "role mismatch") {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
		return
	}
	if u.payoutLimiter != nil {
		if limited, remaining := u.payoutLimiter.CheckAndRecord(resolvedTenantID); limited {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": fmt.Sprintf("too many requests; retry in %.0f seconds", remaining.Seconds())})
			return
		}
	}

	requests, err := u.store.GetPayoutRequests(ctx, resolvedTenantID)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to fetch payout requests", err)
		return
	}

	if requests == nil {
		requests = []*models.PayoutRequest{}
	}

	writeJSON(w, http.StatusOK, requests)
}

// parseIntDefault parses a non-negative integer query value, falling back to
// def on empty or malformed input.
func parseIntDefault(s string, def int) int {
	if s == "" {
		return def
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < 0 {
		return def
	}
	return v
}
