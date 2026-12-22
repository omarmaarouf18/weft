package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/models"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"golang.org/x/crypto/bcrypt"
)

const revokeKeyPrefix = "jwt:invalidated_before:"

// useJWTRedis makes the revocation store of a fail its writes of the
// invalidated-before marker for the user IDs selected by failFor (nil = never
// fail); every other operation, including the reads of the same marker, goes
// through untouched.
func useJWTRedis(t *testing.T, a *Auth, failFor func(userID string) bool) {
	t.Helper()
	if failFor == nil {
		return
	}
	envOf(a).KV.FailWhen(func(op, key string) error {
		if op == "set" && strings.HasPrefix(key, revokeKeyPrefix) && failFor(strings.TrimPrefix(key, revokeKeyPrefix)) {
			return errors.New("forced revocation failure")
		}
		return nil
	})
}

type capturedSecurityEvent struct {
	eventType, actorID, tenantID, detail string
}

// captureSecurityEvents returns a reader of the security events a has emitted.
func captureSecurityEvents(t *testing.T, a *Auth) func() []capturedSecurityEvent {
	t.Helper()
	return func() []capturedSecurityEvent {
		var out []capturedSecurityEvent
		for _, e := range envOf(a).Audit.events() {
			out = append(out, capturedSecurityEvent{e.EventType, e.ActorID, e.TenantID, e.Detail})
		}
		return out
	}
}

func hasSecurityEvent(events []capturedSecurityEvent, eventType string) bool {
	for _, e := range events {
		if e.eventType == eventType {
			return true
		}
	}
	return false
}

func assertSafeErrorCode(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("expected %d, got %d. Body: %s", wantStatus, rec.Code, rec.Body.String())
	}
	var resp struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to decode error response: %v", err)
	}
	if resp.Code != wantCode {
		t.Errorf("expected stable error code %q, got %q", wantCode, resp.Code)
	}
}

// ---------------------------------------------------------------------------
// Password reset
// ---------------------------------------------------------------------------

const sec07bOldPassword = "OldPassword1!"

// seedResetUser creates a user with a known password and runs phase 1 of the
// reset flow, returning the user and the phase-2 reset token.
func seedResetUser(t *testing.T, a *Auth, mongoStore *store.MongoDB) (*models.User, string) {
	t.Helper()
	ctx := context.Background()
	hashed, err := bcrypt.GenerateFromPassword([]byte(sec07bOldPassword), bcrypt.DefaultCost)
	if err != nil {
		t.Fatalf("failed to hash password: %v", err)
	}
	user := &models.User{
		ID:        "user-sec07b-reset",
		Email:     "reset-sec07b@example.com",
		Username:  "reset_sec07b",
		Password:  string(hashed),
		Role:      models.RoleUser,
		IsActive:  true,
		CreatedAt: time.Now().UTC(),
	}
	if err := mongoStore.CreateUser(ctx, user); err != nil {
		t.Fatalf("failed to create user: %v", err)
	}
	otpCode := "246810"
	if err := mongoStore.SetOTP(ctx, user.Email, otpCode); err != nil {
		t.Fatalf("failed to set OTP: %v", err)
	}
	req := httptest.NewRequest("POST", "/auth/reset-password/verify-code", strings.NewReader(fmt.Sprintf(`{"email":%q,"otp":%q}`, user.Email, otpCode)))
	rec := httptest.NewRecorder()
	a.VerifyResetCode(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("verify-code failed: got %d. Body: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to decode verify-code response: %v", err)
	}
	resetToken, _ := resp["reset_token"].(string)
	if resetToken == "" {
		t.Fatalf("expected reset_token, got: %s", rec.Body.String())
	}
	return user, resetToken
}

func doResetPassword(a *Auth, email, resetToken, newPassword string) *httptest.ResponseRecorder {
	body := fmt.Sprintf(`{"email":%q,"reset_token":%q,"new_password":%q}`, email, resetToken, newPassword)
	req := httptest.NewRequest("POST", "/auth/reset-password", strings.NewReader(body))
	rec := httptest.NewRecorder()
	a.ResetPassword(rec, req)
	return rec
}

// TestResetPassword_RevokeFailure_FailsClosed: SEC-07b — if session revocation
// fails, the reset returns 503, the password is NOT changed, the reset token
// is NOT consumed (a retry succeeds), the old session stays the only session
// (no new password with old sessions alive), and a security event is emitted.
func TestResetPassword_RevokeFailure_FailsClosed(t *testing.T) {
	a, mongoStore, cleanup := setupTestAuth(t)
	if a == nil {
		return
	}
	defer cleanup()

	ctx := context.Background()
	user, resetToken := seedResetUser(t, a, mongoStore)
	newPassword := "NewPassword2@"

	failing := true
	var mu sync.Mutex
	useJWTRedis(t, a, func(string) bool { mu.Lock(); defer mu.Unlock(); return failing })
	events := captureSecurityEvents(t, a)

	oldToken, err := testToken(user.ID, string(user.Role), user.ID, user.Email)
	if err != nil {
		t.Fatalf("failed to generate token: %v", err)
	}

	rec := doResetPassword(a, user.Email, resetToken, newPassword)
	assertSafeErrorCode(t, rec, http.StatusServiceUnavailable, "service_unavailable")

	stored := mongoStore.GetByEmail(ctx, user.Email)
	if stored == nil {
		t.Fatal("user disappeared from store")
	}
	if bcrypt.CompareHashAndPassword([]byte(stored.Password), []byte(sec07bOldPassword)) != nil {
		t.Fatal("password must be unchanged when revocation fails")
	}
	if stored.ResetTokenHash == "" {
		t.Fatal("reset token must not be consumed when revocation fails")
	}
	if !hasSecurityEvent(events(), "PASSWORD_RESET_REVOKE_FAILED") {
		t.Fatalf("expected PASSWORD_RESET_REVOKE_FAILED security event, got %+v", events())
	}

	// Redis recovers: the same reset token works and the old session dies.
	mu.Lock()
	failing = false
	mu.Unlock()
	rec = doResetPassword(a, user.Email, resetToken, newPassword)
	if rec.Code != http.StatusOK {
		t.Fatalf("retry after recovery: expected 200, got %d. Body: %s", rec.Code, rec.Body.String())
	}
	if _, err := a.validateToken(context.Background(), oldToken); err == nil || err.Error() != "jwt: token has been revoked" {
		t.Fatalf("expected pre-reset token to be revoked after successful retry, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Account suspension
// ---------------------------------------------------------------------------

const sec07bReviewerToken = "sec07b-reviewer-token-0123456789abcdef"

func seedReviewer(t *testing.T, mongoStore *store.MongoDB) *models.Reviewer {
	t.Helper()
	rev := &models.Reviewer{ID: "rev-sec07b", Name: "SEC-07b Reviewer", Token: sec07bReviewerToken}
	if err := mongoStore.AddReviewer(context.Background(), rev); err != nil {
		t.Fatalf("AddReviewer failed: %v", err)
	}
	return rev
}

func doSuspend(a *Auth, userID string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(models.SuspendAccountRequest{UserID: userID, Reason: "SEC-07b test suspension"})
	req := httptest.NewRequest(http.MethodPost, "/auth/accounts/suspend", bytes.NewReader(body))
	setPeer(req, testPeer)
	req.Header.Set("X-Reviewer-Token", sec07bReviewerToken)
	rec := httptest.NewRecorder()
	a.SuspendAccount(rec, req)
	return rec
}

func assertNotSuspended(t *testing.T, mongoStore *store.MongoDB, userID string) {
	t.Helper()
	u := mongoStore.GetByID(context.Background(), userID)
	if u == nil {
		t.Fatalf("user %s disappeared from store", userID)
	}
	if u.EffectiveAccountStatus() == models.AccountStatusSuspended || !u.IsActive {
		t.Fatalf("user %s must NOT be suspended when revocation fails (status=%q active=%v)", userID, u.EffectiveAccountStatus(), u.IsActive)
	}
}

// TestSuspendAccount_RevokesSessions: SEC-07b happy path — suspending an owner
// revokes the owner's and the employees' existing tokens and persists the
// suspension.
func TestSuspendAccount_RevokesSessions(t *testing.T) {
	a, mongoStore, cleanup := setupTestAuth(t)
	if a == nil {
		return
	}
	defer cleanup()

	seedReviewer(t, mongoStore)
	owner, emp, _, _ := seedOwnerAndEmployee(t, mongoStore)
	useJWTRedis(t, a, nil)

	ownerToken, _ := testToken(owner.ID, string(owner.Role), owner.ID, owner.Email)
	empToken, _ := testToken(emp.ID, string(emp.Role), owner.ID, emp.Email)

	rec := doSuspend(a, owner.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("suspend failed: got %d. Body: %s", rec.Code, rec.Body.String())
	}
	for name, tok := range map[string]string{"owner": ownerToken, "employee": empToken} {
		if _, err := a.validateToken(context.Background(), tok); err == nil || err.Error() != "jwt: token has been revoked" {
			t.Errorf("expected %s token to be revoked after suspension, got: %v", name, err)
		}
	}
	u := mongoStore.GetByID(context.Background(), owner.ID)
	if u == nil || u.EffectiveAccountStatus() != models.AccountStatusSuspended {
		t.Fatalf("expected owner to be suspended, got %+v", u)
	}
}

// TestSuspendAccount_RevokeFailure_FailsClosed: SEC-07b — if revoking the
// target's sessions fails, the suspension returns 503, is NOT persisted, and
// a security event is emitted.
func TestSuspendAccount_RevokeFailure_FailsClosed(t *testing.T) {
	a, mongoStore, cleanup := setupTestAuth(t)
	if a == nil {
		return
	}
	defer cleanup()

	seedReviewer(t, mongoStore)
	_, emp, _, _ := seedOwnerAndEmployee(t, mongoStore)
	useJWTRedis(t, a, func(string) bool { return true })
	events := captureSecurityEvents(t, a)

	rec := doSuspend(a, emp.ID)
	assertSafeErrorCode(t, rec, http.StatusServiceUnavailable, "service_unavailable")
	assertNotSuspended(t, mongoStore, emp.ID)
	if !hasSecurityEvent(events(), "ACCOUNT_SUSPEND_REVOKE_FAILED") {
		t.Fatalf("expected ACCOUNT_SUSPEND_REVOKE_FAILED security event, got %+v", events())
	}
}

// TestSuspendAccount_OwnerCascadePartialFailure_AbortsAll: SEC-07b — when the
// owner's own revocation succeeds but an employee's fails, the whole
// suspension aborts: 503, owner NOT suspended, security event emitted.
func TestSuspendAccount_OwnerCascadePartialFailure_AbortsAll(t *testing.T) {
	a, mongoStore, cleanup := setupTestAuth(t)
	if a == nil {
		return
	}
	defer cleanup()

	seedReviewer(t, mongoStore)
	owner, emp, _, _ := seedOwnerAndEmployee(t, mongoStore)
	useJWTRedis(t, a, func(userID string) bool { return userID == emp.ID })
	events := captureSecurityEvents(t, a)

	rec := doSuspend(a, owner.ID)
	assertSafeErrorCode(t, rec, http.StatusServiceUnavailable, "service_unavailable")
	assertNotSuspended(t, mongoStore, owner.ID)
	evs := events()
	if !hasSecurityEvent(evs, "ACCOUNT_SUSPEND_REVOKE_FAILED") {
		t.Fatalf("expected ACCOUNT_SUSPEND_REVOKE_FAILED security event, got %+v", evs)
	}
	for _, e := range evs {
		if e.eventType == "ACCOUNT_SUSPEND_REVOKE_FAILED" && !strings.Contains(e.detail, emp.ID) {
			t.Errorf("security event should name the employee whose revocation failed, got detail %q", e.detail)
		}
	}
}

// insertCorruptEmployee adds an employee of ownerID whose is_active field
// cannot be decoded, so store.GetEmployeesByOwner returns an error.
func insertCorruptEmployee(t *testing.T, mongoStore *store.MongoDB, ownerID string) {
	t.Helper()
	if _, err := mongoStore.DatabaseForTesting().Collection("users").InsertOne(context.Background(), bson.M{
		"_id": "emp-sec07b-corrupt", "email": "corrupt-sec07b@example.com", "role": models.RoleEmployee,
		"owner_id": ownerID, "is_active": "corrupt",
	}); err != nil {
		t.Fatalf("failed to insert corrupt employee: %v", err)
	}
}

// TestSuspendAccount_EmployeeLookupFailure_FailsClosed: SEC-07b — if the
// owner's employee lookup fails, the suspension aborts (503, owner NOT
// suspended, security event) instead of treating it as "no employees".
func TestSuspendAccount_EmployeeLookupFailure_FailsClosed(t *testing.T) {
	a, mongoStore, cleanup := setupTestAuth(t)
	if a == nil {
		return
	}
	defer cleanup()

	seedReviewer(t, mongoStore)
	owner, _, _, _ := seedOwnerAndEmployee(t, mongoStore)
	insertCorruptEmployee(t, mongoStore, owner.ID)
	useJWTRedis(t, a, nil)
	events := captureSecurityEvents(t, a)

	rec := doSuspend(a, owner.ID)
	assertSafeErrorCode(t, rec, http.StatusServiceUnavailable, "service_unavailable")
	assertNotSuspended(t, mongoStore, owner.ID)
	if !hasSecurityEvent(events(), "ACCOUNT_SUSPEND_REVOKE_FAILED") {
		t.Fatalf("expected ACCOUNT_SUSPEND_REVOKE_FAILED security event, got %+v", events())
	}
}

// TestGetEmployees_LookupFailure_ReturnsError: SEC-07b — GET /auth/employees
// returns an error instead of an empty list when the lookup fails.
func TestGetEmployees_LookupFailure_ReturnsError(t *testing.T) {
	a, mongoStore, cleanup := setupTestAuth(t)
	if a == nil {
		return
	}
	defer cleanup()

	owner, _, _, _ := seedOwnerAndEmployee(t, mongoStore)
	insertCorruptEmployee(t, mongoStore, owner.ID)
	token, err := testToken(owner.ID, string(owner.Role), owner.ID, owner.Email)
	if err != nil {
		t.Fatalf("failed to generate owner token: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/auth/employees", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	a.GetEmployees(rec, req)
	assertSafeErrorCode(t, rec, http.StatusInternalServerError, "internal_error")
}

// ---------------------------------------------------------------------------
// Post-save re-revocation (closes the revoke-then-save window)
// ---------------------------------------------------------------------------

// revokeCountHook counts the revocation SETs per user ID. For subject it can
// fail the failOn-th SET (0 = never) and runs afterFirst once right after the
// first SET succeeded, i.e. between the pre-save revoke and the save.
type revokeCountHook struct {
	subject    string
	failOn     int
	afterFirst func()
	mu         *sync.Mutex
	counts     map[string]int
}

// useRevokeCountHook counts the writes of the invalidated-before marker of
// h.subject in a's revocation store, fails the failOn-th, and runs afterFirst
// once right after the first one succeeded. It returns the count.
func useRevokeCountHook(t *testing.T, a *Auth, h revokeCountHook) func() int {
	t.Helper()
	h.mu = &sync.Mutex{}
	h.counts = map[string]int{}
	kvs := envOf(a).KV
	kvs.FailWhen(func(op, key string) error {
		if op != "set" || key != revokeKeyPrefix+h.subject {
			return nil
		}
		h.mu.Lock()
		h.counts[h.subject]++
		n := h.counts[h.subject]
		h.mu.Unlock()
		if n == h.failOn {
			return errors.New("forced re-revocation failure")
		}
		return nil
	})
	kvs.AfterSet(func(key string) {
		if key != revokeKeyPrefix+h.subject || h.afterFirst == nil {
			return
		}
		h.mu.Lock()
		n := h.counts[h.subject]
		h.mu.Unlock()
		if n == 1 {
			h.afterFirst()
		}
	})
	return func() int { h.mu.Lock(); defer h.mu.Unlock(); return h.counts[h.subject] }
}

// persistScenario is one revoke-first path: subject is the user whose
// sessions are revoked, do runs the request, saved reports whether the state
// change was persisted, and reRevokeEvent is the best-effort failure event.
type persistScenario struct {
	subject       string
	do            func() *httptest.ResponseRecorder
	saved         func() bool
	reRevokeEvent string
}

func newPersistScenario(t *testing.T, name string, a *Auth, mongoStore *store.MongoDB) persistScenario {
	t.Helper()
	ctx := context.Background()
	switch name {
	case "freeze":
		owner, emp, ownerPassword, _ := seedOwnerAndEmployee(t, mongoStore)
		return persistScenario{
			subject: emp.ID,
			do: func() *httptest.ResponseRecorder {
				body, _ := json.Marshal(models.ToggleEmployeeRequest{EmployeeEmail: emp.Email, OwnerEmail: owner.Email, OwnerPassword: ownerPassword, SetActive: false})
				rec := httptest.NewRecorder()
				a.ToggleEmployee(rec, httptest.NewRequest("POST", "/auth/employee/toggle", bytes.NewReader(body)))
				return rec
			},
			saved: func() bool {
				u := mongoStore.GetByID(ctx, emp.ID)
				return u != nil && !u.IsActive
			},
			reRevokeEvent: "EMPLOYEE_FREEZE_REREVOKE_FAILED",
		}
	case "reset":
		user, resetToken := seedResetUser(t, a, mongoStore)
		newPassword := "NewPassword2@"
		return persistScenario{
			subject: user.ID,
			do:      func() *httptest.ResponseRecorder { return doResetPassword(a, user.Email, resetToken, newPassword) },
			saved: func() bool {
				u := mongoStore.GetByID(ctx, user.ID)
				return u != nil && bcrypt.CompareHashAndPassword([]byte(u.Password), []byte(newPassword)) == nil
			},
			reRevokeEvent: "PASSWORD_RESET_REREVOKE_FAILED",
		}
	case "suspend-owner":
		seedReviewer(t, mongoStore)
		owner, emp, _, _ := seedOwnerAndEmployee(t, mongoStore)
		return persistScenario{
			subject: emp.ID, // an employee reached through the owner cascade
			do:      func() *httptest.ResponseRecorder { return doSuspend(a, owner.ID) },
			saved: func() bool {
				u := mongoStore.GetByID(ctx, owner.ID)
				return u != nil && u.EffectiveAccountStatus() == models.AccountStatusSuspended
			},
			reRevokeEvent: "ACCOUNT_SUSPEND_REREVOKE_FAILED",
		}
	}
	t.Fatalf("unknown scenario %q", name)
	return persistScenario{}
}

var persistScenarioNames = []string{"freeze", "reset", "suspend-owner"}

// TestRevokeFirst_TokenMintedBeforeSave_IsRejected: SEC-07b — a token minted
// after the pre-save revocation (in a later wall-clock second) but before
// the state is saved must be rejected once the request completes. The hook
// mints it right after the first revocation SET returns, so it is not
// covered by the first revocation's timestamp.
func TestRevokeFirst_TokenMintedBeforeSave_IsRejected(t *testing.T) {
	for _, name := range persistScenarioNames {
		t.Run(name, func(t *testing.T) {
			a, mongoStore, cleanup := setupTestAuth(t)
			if a == nil {
				return
			}
			defer cleanup()

			sc := newPersistScenario(t, name, a, mongoStore)
			var raceToken string
			count := useRevokeCountHook(t, a, revokeCountHook{
				subject: sc.subject,
				afterFirst: func() {
					s := time.Now().Unix()
					for time.Now().Unix() <= s {
						time.Sleep(10 * time.Millisecond)
					}
					tok, err := testToken(sc.subject, string(models.RoleEmployee), "", "race-sec07b@example.com")
					if err != nil {
						t.Errorf("failed to mint race token: %v", err)
					}
					raceToken = tok
				},
			})

			rec := sc.do()
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d. Body: %s", rec.Code, rec.Body.String())
			}
			if !sc.saved() {
				t.Fatal("expected the state change to be saved")
			}
			if raceToken == "" {
				t.Fatal("race token was not minted (first revocation never ran?)")
			}
			if got := count(); got != 2 {
				t.Errorf("expected 2 revocations of %s (before and after save), got %d", sc.subject, got)
			}
			if _, err := a.validateToken(context.Background(), raceToken); err == nil || err.Error() != "jwt: token has been revoked" {
				t.Fatalf("expected token minted between revoke and save to be rejected, got: %v", err)
			}
		})
	}
}

// TestRevokeFirst_ReRevokeFailure_IsBestEffort: SEC-07b — if only the
// post-save re-revocation fails, the request still succeeds (state saved,
// first revocation landed) and a security event is emitted.
func TestRevokeFirst_ReRevokeFailure_IsBestEffort(t *testing.T) {
	for _, name := range persistScenarioNames {
		t.Run(name, func(t *testing.T) {
			a, mongoStore, cleanup := setupTestAuth(t)
			if a == nil {
				return
			}
			defer cleanup()

			sc := newPersistScenario(t, name, a, mongoStore)
			useRevokeCountHook(t, a, revokeCountHook{subject: sc.subject, failOn: 2})
			events := captureSecurityEvents(t, a)

			rec := sc.do()
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200 when only the re-revocation fails, got %d. Body: %s", rec.Code, rec.Body.String())
			}
			if !sc.saved() {
				t.Fatal("expected the state change to be saved")
			}
			if !hasSecurityEvent(events(), sc.reRevokeEvent) {
				t.Fatalf("expected %s security event, got %+v", sc.reRevokeEvent, events())
			}
		})
	}
}
