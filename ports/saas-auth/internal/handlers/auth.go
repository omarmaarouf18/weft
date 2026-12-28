// Package handlers implements HTTP handlers for the auth-service.
package handlers

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/kv"
	"github.com/omarmaarouf18/weft/kit/passwordpolicy"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/kit/svcclient"
	"github.com/omarmaarouf18/weft/kit/tlsx"
	storage "github.com/omarmaarouf18/weft/ports/saas-auth/internal/docstorage"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/logsafe"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/models"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/otp"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/restorekey"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"golang.org/x/crypto/bcrypt"
)

var (
	phoneRegex = regexp.MustCompile(`^\+?[0-9]{7,15}$`)
	emailRegex = regexp.MustCompile(`^[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}$`)
)

// waitForNextSecond blocks until the wall clock is in a later whole second
// than after, so a JWT minted afterwards has iat > after.Unix() (SEC-07c).
func waitForNextSecond(ctx context.Context, after time.Time) error {
	d := time.Until(time.Unix(after.Unix()+1, 0))
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func isValidEmail(email string) bool {
	if len(email) < 3 || len(email) > 254 {
		return false
	}
	return emailRegex.MatchString(email)
}

// Service names in the certificates of the saas-core services that call
// auth-service (the first DNS SAN, see infrastructure/certs).
const (
	CallerChat         = "chat-service"
	CallerNotification = "notification-service"
	CallerUser         = "user-service"
	CallerConsole      = "reviewer-console"
)

// Config wires Auth to its dependencies.
type Config struct {
	Store      *store.MongoDB
	Dispatcher otp.OTPDispatcher
	Storage    storage.Storage
	Tokens     *jwt.Manager
	Limits     ratelimit.Store
	Log        *slog.Logger
	// Audit receives the security events (sign-ins, lockouts, reviews, ...).
	Audit *httpx.Auditor

	// Local (APP_ENV=local) returns OTP codes in responses as dev_otp.
	Local bool

	// GatewayIdentity is the gateway's certificate name: only a request from
	// it may report the client address in X-Forwarded-For.
	GatewayIdentity string
	// InternalCallers may call /auth/internal/* and read GET /auth/user by id.
	InternalCallers []string
	// ReviewerCallers may call the reviewer endpoints (with a reviewer token).
	ReviewerCallers []string

	// Peers; a nil one is "not configured" and its calls are skipped.
	User         *svcclient.Client
	Notification *svcclient.Client
	Chat         *svcclient.Client
	Gateway      *svcclient.Client
	// Erase are the clients of the account close and erase calls. A nil one
	// makes those calls fail: skipping a service would report data as deleted
	// that is not.
	Erase EraseClients
	// LegacyInternalToken is sent as X-Internal-Token to peers that are still
	// the original services, which require it next to the certificate. It is
	// also what lets a gateway verify a reviewer at /auth/reviewer/verify.
	LegacyInternalToken string

	// RestoreKeys turns on the Android restore keys, and RestoreChallenges
	// holds their single-use challenges (Service.KV). Without an RPID or a
	// store the endpoints answer 503.
	RestoreKeys       restorekey.Verifier
	RestoreChallenges kv.Store
}

// EraseClients call the account endpoints of the other services. They are
// apart from the other clients because an erase may take longer
// (AccountEraseCallTimeout), and so that a failing one does not open the
// circuit breaker of the everyday calls.
type EraseClients struct {
	User, Notification, Chat *svcclient.Client
}

// Auth holds runtime dependencies for the authentication handlers.
type Auth struct {
	store           *store.MongoDB
	dispatcher      otp.OTPDispatcher
	isLocal         bool // true when APP_ENV == "local"
	limiter         *RateLimiter
	storage         storage.Storage
	tokens          *jwt.Manager
	audit           *httpx.Auditor
	log             *slog.Logger
	gatewayIdentity string
	internalCallers []string
	reviewerCallers []string
	legacyToken     string

	userSvc         *svcclient.Client
	notificationSvc *svcclient.Client
	chatSvc         *svcclient.Client
	gatewaySvc      *svcclient.Client
	erase           EraseClients

	// deviceTokenStore is the narrow store capability used by the internal
	// device-token endpoint. It stays nil when the Mongo store is not
	// available, so the endpoint can answer "unavailable" instead of
	// dereferencing a nil store.
	deviceTokenStore DeviceTokenUnregisterStore
	// restoreKeys checks Android restore keys; an empty RPID means off. Their
	// single-use challenges live in restoreChallenges.
	restoreKeys       restorekey.Verifier
	restoreChallenges kv.Store
}

// NewAuth creates a new Auth handler group.
func NewAuth(c Config) *Auth {
	log := c.Log
	if log == nil {
		log = slog.Default()
	}
	if c.Local {
		log.Warn("auth: running in LOCAL mode, OTP codes are exposed in API responses")
	}
	// A typed nil (*store.MongoDB)(nil) would make the interface non-nil and
	// the first store call would panic, so the narrow store capability is
	// only wired when the store exists.
	var deviceTokenStore DeviceTokenUnregisterStore
	if c.Store != nil {
		deviceTokenStore = c.Store
	}
	return &Auth{
		store:            c.Store,
		dispatcher:       c.Dispatcher,
		isLocal:          c.Local,
		limiter:          NewRateLimiter(c.Limits, log),
		storage:          c.Storage,
		tokens:           c.Tokens,
		audit:            c.Audit,
		log:              log,
		gatewayIdentity:  c.GatewayIdentity,
		internalCallers:  c.InternalCallers,
		reviewerCallers:  c.ReviewerCallers,
		legacyToken:      c.LegacyInternalToken,
		userSvc:          c.User,
		notificationSvc:  c.Notification,
		chatSvc:          c.Chat,
		gatewaySvc:       c.Gateway,
		erase:            c.Erase,
		deviceTokenStore: deviceTokenStore,

		restoreKeys:       c.RestoreKeys,
		restoreChallenges: c.RestoreChallenges,
	}
}

// ship records a security event.
func (a *Auth) ship(ctx context.Context, eventType, _ string, actorID, tenantID, detail, clientIP string) {
	if a == nil || a.audit == nil {
		return
	}
	a.audit.Emit(ctx, eventType, actorID, tenantID, detail, clientIP)
}

// peer is the service name in the caller's verified certificate, "" when it
// presented none (end users, anything on plain HTTP).
func (a *Auth) peer(r *http.Request) string { return tlsx.PeerName(r.TLS) }

// peerIs reports whether the caller's verified certificate names one of names.
func (a *Auth) peerIs(r *http.Request, names ...string) bool {
	p := a.peer(r)
	return p != "" && slices.Contains(names, p)
}

// isInternal reports whether the caller is a service allowed on /auth/internal.
func (a *Auth) isInternal(r *http.Request) bool { return a.peerIs(r, a.internalCallers...) }

// requireInternal answers 401 and returns false unless the caller is a service
// allowed on /auth/internal.
func (a *Auth) requireInternal(w http.ResponseWriter, r *http.Request) bool {
	if a.isInternal(r) {
		return true
	}
	writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized internal caller"})
	return false
}

// hasLegacyToken reports whether r carries the shared token of the original
// services. It never identifies a caller by itself; see VerifyReviewer.
func (a *Auth) hasLegacyToken(r *http.Request) bool {
	return a.legacyToken != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Internal-Token")), []byte(a.legacyToken)) == 1
}

// withLegacyToken adds the X-Internal-Token the original services still
// require, when one is configured.
func (a *Auth) withLegacyToken(req *http.Request) {
	if a.legacyToken != "" {
		req.Header.Set("X-Internal-Token", a.legacyToken)
	}
}

func (a *Auth) generateToken(userID, role, tenantID, email string, amr ...[]string) (string, error) {
	var methods []string
	if len(amr) > 0 {
		methods = amr[0]
	}
	return a.tokens.Issue(jwt.Subject{UserID: userID, Role: role, TenantID: tenantID, Email: email, AMR: methods})
}

func (a *Auth) validateToken(ctx context.Context, token string) (*jwt.Claims, error) {
	return a.tokens.Verify(ctx, token)
}

// revokeAll ends every session of the user and deletes the restore keys, so
// that none of the user's devices can get back in without a sign-in.
//
// The keys are deleted on both sides of the revocation: before it, so that no
// LoginWithRestoreKey makes a token the revocation misses, and after it for a
// key that RegisterRestoreKey stored in between with a session still valid.
func (a *Auth) revokeAll(ctx context.Context, userID string) error {
	if err := a.store.DeleteRestoreKeys(ctx, userID); err != nil {
		return err
	}
	if err := a.tokens.RevokeAllUserTokens(ctx, userID); err != nil {
		return err
	}
	return a.store.DeleteRestoreKeys(ctx, userID)
}

func (a *Auth) revokeToken(ctx context.Context, token string) error {
	return a.tokens.RevokeToken(ctx, token)
}

// reRevokeAfterPersist runs a second, best-effort RevokeAllUserTokens for each
// user after a revoke-first state change has been saved (SEC-07b). The first
// revocation happens before the save, so a token minted in a later second
// but before the save landed (e.g. a login racing a freeze, reset or
// suspension) would otherwise survive. The state is already saved and the
// first revocation succeeded, so a failure here is reported as a security
// event (eventType) but does not fail the request.
func (a *Auth) reRevokeAfterPersist(ctx context.Context, eventType, actorID, tenantID, clientIP string, userIDs ...string) {
	for _, id := range userIDs {
		if err := a.revokeAll(ctx, id); err != nil {
			a.ship(ctx, eventType, "auth-service", actorID, tenantID, fmt.Sprintf("post-save session re-revocation failed for user %s; state saved, first revocation succeeded", id), clientIP)
		}
	}
}

// Router is what routes are registered on: *http.ServeMux or *service.Service.
type Router interface {
	Handle(pattern string, h http.Handler)
}

// RegisterRoutes mounts all auth endpoints on r.
// Paths include the /auth/ prefix so they align with the gateway's
// routing: /api/v1/auth/* → auth-service → /auth/*.
func (a *Auth) RegisterRoutes(mux Router) {
	mux.Handle("/auth/signup", http.HandlerFunc(a.Signup))
	mux.Handle("/auth/login", http.HandlerFunc(a.Login))
	mux.Handle("/auth/resend-otp", http.HandlerFunc(a.ResendOTP))
	mux.Handle("/auth/verify-otp", http.HandlerFunc(a.VerifyOTP))
	mux.Handle("/auth/forgot-password", http.HandlerFunc(a.ForgotPassword))
	mux.Handle("/auth/reset-password/verify-code", http.HandlerFunc(a.VerifyResetCode))
	mux.Handle("/auth/reset-password", http.HandlerFunc(a.ResetPassword))
	mux.Handle("/auth/refresh", http.HandlerFunc(a.Refresh))
	mux.Handle("/auth/restore-key/register/options", http.HandlerFunc(a.RestoreKeyRegisterOptions))
	mux.Handle("/auth/restore-key/register", http.HandlerFunc(a.RegisterRestoreKey))
	mux.Handle("/auth/restore-key/login/options", http.HandlerFunc(a.RestoreKeyLoginOptions))
	mux.Handle("/auth/restore-key/login", http.HandlerFunc(a.LoginWithRestoreKey))
	mux.Handle("/auth/employee/toggle", http.HandlerFunc(a.ToggleEmployee))
	mux.Handle("/auth/employee/action", http.HandlerFunc(a.SimulateEmployeeAction))
	mux.Handle("/auth/audit-log", http.HandlerFunc(a.GetAuditLog))
	mux.Handle("/auth/employees", http.HandlerFunc(a.GetEmployees))
	mux.Handle("/auth/user", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			a.GetUser(w, r)
		case http.MethodPatch, http.MethodPut:
			a.UpdateProfile(w, r)
		case http.MethodDelete:
			a.DeleteAccount(w, r)
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	}))
	mux.Handle("/auth/user/public-profile", http.HandlerFunc(a.GetPublicProfile))
	mux.Handle("/auth/kyb/upload", http.HandlerFunc(a.UploadKYB))
	mux.Handle("/auth/kye/upload", http.HandlerFunc(a.UploadKYE))
	mux.Handle("/auth/kyb-kye/pending", http.HandlerFunc(a.GetPendingKYBKYESubmissions))
	mux.Handle("/auth/kyb-kye/review", http.HandlerFunc(a.ReviewKYBKYESubmissions))
	mux.Handle("/auth/reviewer/user-documents", http.HandlerFunc(a.GetUserDocuments))
	mux.Handle("/auth/kyb-kye/user-documents", http.HandlerFunc(a.GetUserDocuments))
	mux.Handle("/auth/documents/view", http.HandlerFunc(a.ViewDocument))
	mux.Handle("/auth/accounts", http.HandlerFunc(a.GetAccounts))
	mux.Handle("/auth/accounts/{id}/suspend", http.HandlerFunc(a.SuspendAccount))
	mux.Handle("/auth/accounts/suspend", http.HandlerFunc(a.SuspendAccount))
	mux.Handle("/auth/accounts/{id}/reactivate", http.HandlerFunc(a.ReactivateAccount))
	mux.Handle("/auth/accounts/reactivate", http.HandlerFunc(a.ReactivateAccount))
	mux.Handle("/auth/reviewer/verify", http.HandlerFunc(a.VerifyReviewer))
	mux.Handle("/auth/device-token", http.HandlerFunc(a.DeviceToken))
	mux.Handle("/auth/email-change/request", http.HandlerFunc(a.RequestEmailChange))
	mux.Handle("/auth/email-change/confirm", http.HandlerFunc(a.ConfirmEmailChange))
	mux.Handle("/auth/logout", http.HandlerFunc(a.Logout))
	mux.Handle("/auth/internal/overview-stats", http.HandlerFunc(a.GetInternalOverviewStats))
	mux.Handle("/auth/internal/user-by-phone", http.HandlerFunc(a.GetUserByPhone))
	mux.Handle("/auth/internal/audience-lookup", http.HandlerFunc(a.AudienceLookup))
	mux.Handle("/auth/internal/device-token/unregister", http.HandlerFunc(a.UnregisterStaleDeviceToken))
	mux.Handle("/auth/admin/audit", http.HandlerFunc(a.AdminGetAuditLogs))
	mux.Handle("/admin/audit", http.HandlerFunc(a.AdminGetAuditLogs))
	// Not under /auth/: the gateway forwards only /auth/* from clients.
	mux.Handle("/internal/reviewer/verify", http.HandlerFunc(a.VerifyReviewerFromGateway))
}

// ---------------------------------------------------------------------------
// POST /auth/signup
// ---------------------------------------------------------------------------

// Signup handles new user registration.
//
// Accepts: { "email", "password", "role", "owner_id"? }
// Roles:   "owner", "user", "employee"
//
// For "owner" and "user" roles, a 6-digit OTP is generated, encrypted
// via AES-256-GCM, stored in MongoDB, and dispatched to the user.
// When APP_ENV=local, the plaintext OTP is appended as "dev_otp" in the response.
func (a *Auth) Signup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{
			"error": "method not allowed, use POST",
		})
		return
	}

	var req models.SignupRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}

	// Validate required fields.
	req.Email = strings.TrimSpace(req.Email)
	if req.Email == "" || req.Password == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "email and password are required",
		})
		return
	}

	// SEC-03: shared password policy (min 8 runes, max 72 bytes, common-
	// password blocklist) instead of the old ad-hoc 6-character minimum.
	if err := passwordpolicy.Validate(req.Password); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": err.Error(),
		})
		return
	}

	if !isValidEmail(req.Email) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "invalid email format",
		})
		return
	}

	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "username is required",
		})
		return
	}

	runeCount := len([]rune(req.Username))
	if runeCount < 3 || runeCount > 30 {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "username must be between 3 and 30 characters",
		})
		return
	}

	// Accepts Latin and Arabic scripts, digits, underscore, and space; rejects other characters to reduce injection/XSS risk.
	for _, r := range req.Username {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == ' ' || (r >= 0x0600 && r <= 0x06FF)) {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "username contains invalid characters",
			})
			return
		}
	}

	if !models.ValidRole(req.Role) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":       "invalid role",
			"valid_roles": "owner, user, employee",
		})
		return
	}

	ctx := r.Context()

	clientIP := a.getClientIP(r)

	// KYE Enforce OwnerID binding for employees
	if req.Role == models.RoleEmployee {
		// Rate limiting check on client IP
		if denied(w, r, a.limiter.Check(clientIP), "too many failed attempts from this IP. Please try again in %.0f seconds.") {
			return
		}

		if req.OwnerID == "" {
			a.limiter.RecordFailure(clientIP)
			a.ship(ctx, "UNAUTHORIZED_EMPLOYEE_PROVISION_BLOCKED", "auth-service", "unauthenticated", "", fmt.Sprintf("attempted to provision employee %s: missing owner_id", req.Email), a.getClientIP(r))
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "owner_id binding is required for employees to satisfy KYE",
			})
			return
		}

		// Require proof that the caller is the owner identified by owner_id.
		claims, err := a.authenticateUser(r)
		if err != nil {
			a.limiter.RecordFailure(clientIP)
			a.ship(ctx, "UNAUTHORIZED_EMPLOYEE_PROVISION_BLOCKED", "auth-service", "unauthenticated", req.OwnerID, fmt.Sprintf("attempted to provision employee %s: authentication failed: %s", req.Email, err.Error()), a.getClientIP(r))
			httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "missing or invalid authorization", err)
			return
		}

		if claims.UserID != req.OwnerID {
			a.limiter.RecordFailure(clientIP)
			a.ship(ctx, "UNAUTHORIZED_EMPLOYEE_PROVISION_BLOCKED", "auth-service", claims.UserID, req.OwnerID, fmt.Sprintf("attempted to provision employee %s: token user ID %s does not match requested owner ID %s", req.Email, claims.UserID, req.OwnerID), a.getClientIP(r))
			writeJSON(w, http.StatusForbidden, map[string]string{
				"error": "access denied: caller is not the owner specified by owner_id",
			})
			return
		}

		if claims.Role != string(models.RoleOwner) {
			a.limiter.RecordFailure(clientIP)
			a.ship(ctx, "UNAUTHORIZED_EMPLOYEE_PROVISION_BLOCKED", "auth-service", claims.UserID, req.OwnerID, fmt.Sprintf("attempted to provision employee %s: token role %s is not owner", req.Email, claims.Role), a.getClientIP(r))
			writeJSON(w, http.StatusForbidden, map[string]string{
				"error": "access denied: owner role required to provision employees",
			})
			return
		}

		// Verify owner exists and has RoleOwner
		owner := a.store.GetByID(ctx, req.OwnerID)
		if owner == nil {
			a.limiter.RecordFailure(clientIP)
			a.ship(ctx, "UNAUTHORIZED_EMPLOYEE_PROVISION_BLOCKED", "auth-service", claims.UserID, req.OwnerID, fmt.Sprintf("attempted to provision employee %s: specified owner %s does not exist", req.Email, req.OwnerID), a.getClientIP(r))
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": fmt.Sprintf("specified owner_id %q does not exist", req.OwnerID),
			})
			return
		}
		if owner.Role != models.RoleOwner {
			a.limiter.RecordFailure(clientIP)
			a.ship(ctx, "UNAUTHORIZED_EMPLOYEE_PROVISION_BLOCKED", "auth-service", claims.UserID, req.OwnerID, fmt.Sprintf("attempted to provision employee %s: specified user %s has role %s, not owner", req.Email, req.OwnerID, owner.Role), a.getClientIP(r))
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": fmt.Sprintf("user %q is not an owner tenant", req.OwnerID),
			})
			return
		}

		// Reset limiter upon successful checks/provisioning start
		a.limiter.Reset(clientIP)
	}

	// For owner/user roles, generate and dispatch OTP on signup and store as pending.
	if req.Role == models.RoleOwner || req.Role == models.RoleUser {
		// Duplicate checks against CONFIRMED existing users in DB.
		if existing := a.store.GetByEmail(ctx, req.Email); existing != nil {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error": "email already registered",
			})
			return
		}

		if existing := a.store.GetByUsername(ctx, req.Username); existing != nil {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error": "username already taken",
			})
			return
		}

		hashedPassword, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
		if err != nil {
			httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to hash password", err)
			return
		}

		otpCode, err := generate6DigitOTP()
		if err != nil {
			httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to generate OTP", err)
			return
		}
		pending := &models.PendingSignup{
			Email:    req.Email,
			Username: req.Username,
			Password: string(hashedPassword),
			Role:     req.Role,
			OwnerID:  req.OwnerID,
		}

		if err := a.store.SetPendingSignup(ctx, req.Email, pending, otpCode); err != nil {
			logsafe.Printf("[AUTH] Failed to set pending signup for %s: %v", req.Email, err)
			httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to set pending signup", err)
			return
		}

		if err := a.dispatcher.Dispatch(req.Email, otpCode); err != nil {
			logsafe.Printf("[AUTH] OTP dispatch error via %s: %v", a.dispatcher.Name(), err)
		}

		if a.isLocal {
			logsafe.Printf("[AUTH] OTP generated for signup: email=%s code=%s dispatcher=%s",
				req.Email, otpCode, a.dispatcher.Name())
		} else {
			logsafe.Printf("[AUTH] OTP generated for signup: email=%s dispatcher=%s",
				req.Email, a.dispatcher.Name())
		}

		resp := map[string]any{
			"status":  "success",
			"message": "OTP dispatched",
		}
		if a.isLocal {
			resp["dev_otp"] = otpCode
		}

		writeJSON(w, http.StatusCreated, resp)
		return
	}

	// Employee signup — immediate creation, no OTP required.
	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to hash password", err)
		return
	}

	userID, err := generateID()
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to create user ID", err)
		return
	}

	user := &models.User{
		ID:        userID,
		Email:     req.Email,
		Username:  req.Username,
		Password:  string(hashedPassword),
		Role:      req.Role,
		OwnerID:   req.OwnerID,
		TenantID:  req.OwnerID,
		IsActive:  true,
		CreatedAt: time.Now().UTC(),
	}

	if err := a.store.CreateUser(ctx, user); err != nil {
		if err.Error() == "email already registered" || err.Error() == "username already taken" {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error": err.Error(),
			})
			return
		}
		httpx.WriteSafeError(w, r, http.StatusConflict, httpx.ErrCodeConflict, "signup failed", err)
		return
	}

	logsafe.Printf("[AUTH] Employee Signup: email=%s role=%s id=%s owner_id=%s", user.Email, user.Role, user.ID, user.OwnerID)

	writeJSON(w, http.StatusCreated, map[string]any{
		"status":  "success",
		"message": "registration successful",
		"user_id": user.ID,
		"email":   user.Email,
		"role":    user.Role,
	})
}

// ---------------------------------------------------------------------------
// POST /auth/login
// ---------------------------------------------------------------------------

// Login validates credentials and determines 2FA requirements by role.
//
// Accepts: { "email", "password" }
//
// Behavior:
//   - Enforces IsActive status check for employees (frozen accounts blocked)
//   - "owner" / "user": generates a 6-digit OTP, encrypts via AES-256,
//     stores in MongoDB, dispatches via OTPDispatcher.
//     When APP_ENV=local, appends "dev_otp" to the JSON response.
//   - "employee": bypasses 2FA, returns authenticated immediately
func (a *Auth) Login(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{
			"error": "method not allowed, use POST",
		})
		return
	}

	var req models.LoginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}

	clientIP := a.getClientIP(r)

	// Check if IP is locked out
	if denied(w, r, a.limiter.Check(clientIP), "too many failed attempts from this IP. Please try again in %.0f seconds.") {
		return
	}

	// Check if Email is locked out
	if req.Email != "" {
		if denied(w, r, a.limiter.Check(req.Email), "too many failed attempts for this email. Please try again in %.0f seconds.") {
			return
		}
	}

	ctx := r.Context()
	user := a.store.GetByEmail(ctx, req.Email)
	if user == nil {
		// Timing-parity: burn a real bcrypt comparison against a dummy hash
		// so the not-found path costs the same as the wrong-password path,
		// closing the response-time enumeration side channel.
		_ = bcrypt.CompareHashAndPassword(dummyBcryptHash, []byte(req.Password))
		a.limiter.RecordFailure(clientIP)
		if req.Email != "" {
			a.limiter.RecordFailure(req.Email)
		}
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "invalid email or password",
		})
		return
	}

	// Verify hashed password using bcrypt.
	if err := bcrypt.CompareHashAndPassword([]byte(user.Password), []byte(req.Password)); err != nil {
		a.limiter.RecordFailure(clientIP)
		if req.Email != "" {
			a.limiter.RecordFailure(req.Email)
		}
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "invalid email or password",
		})
		return
	}

	// Reset limits on success
	a.limiter.Reset(clientIP)
	a.limiter.Reset(req.Email)

	// Account Suspension & Freeze check (ADR-0022)
	if user.EffectiveAccountStatus() == models.AccountStatusSuspended || !user.IsActive {
		if user.Role == models.RoleEmployee {
			writeJSON(w, http.StatusForbidden, map[string]string{
				"error": "employee account is frozen/inactive. please contact your tenant owner.",
			})
		} else {
			writeJSON(w, http.StatusForbidden, map[string]string{
				"error": "account is suspended",
			})
		}
		return
	}

	logsafe.Printf("[AUTH] Login: email=%s role=%s", user.Email, user.Role)

	// Role-based 2FA decision.
	switch user.Role {
	case models.RoleOwner, models.RoleUser:
		if !user.Is2FAEnabled() {
			// 2FA disabled by user preference: issue JWT token directly.
			restored, ok := a.reopenClosedAccount(w, r, user)
			if !ok {
				return
			}
			token, err := a.generateToken(user.ID, string(user.Role), user.TenantID, user.Email, []string{"pwd"})
			if err != nil {
				httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to generate token", err)
				return
			}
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
			if restored {
				response["account_restored"] = true
			}
			writeJSON(w, http.StatusOK, response)
			return
		}

		// Generate a 6-digit OTP.
		otpCode, err := generate6DigitOTP()
		if err != nil {
			httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to generate OTP", err)
			return
		}

		// Encrypt and store in MongoDB (AES-256-GCM).
		if err := a.store.SetOTP(ctx, user.Email, otpCode); err != nil {
			httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to generate OTP", err)
			return
		}

		// Dispatch via the configured dispatcher (mock logs to stdout).
		if err := a.dispatcher.Dispatch(user.Email, otpCode); err != nil {
			logsafe.Printf("[AUTH] OTP dispatch error via %s: %v", a.dispatcher.Name(), err)
		}

		if a.isLocal {
			logsafe.Printf("[AUTH] 2FA triggered: email=%s role=%s code=%s dispatcher=%s",
				user.Email, user.Role, otpCode, a.dispatcher.Name())
		} else {
			logsafe.Printf("[AUTH] 2FA triggered: email=%s role=%s dispatcher=%s",
				user.Email, user.Role, a.dispatcher.Name())
		}

		resp := map[string]any{
			"status":  "success",
			"message": "OTP dispatched",
		}
		// Expose OTP in response ONLY in local environment.
		if a.isLocal {
			resp["dev_otp"] = otpCode
		}

		writeJSON(w, http.StatusOK, resp)

	case models.RoleEmployee:
		// Employees bypass 2FA.
		restored, ok := a.reopenClosedAccount(w, r, user)
		if !ok {
			return
		}
		token, err := a.generateToken(user.ID, string(user.Role), user.TenantID, user.Email, []string{"pwd"})
		if err != nil {
			httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to generate token", err)
			return
		}
		response := map[string]any{
			"status":             "success",
			"message":            "authenticated",
			"user_id":            user.ID,
			"role":               user.Role,
			"username":           user.Username,
			"token":              token,
			"two_factor_enabled": user.Is2FAEnabled(),
		}
		if restored {
			response["account_restored"] = true
		}
		writeJSON(w, http.StatusOK, response)
	}
}

// ---------------------------------------------------------------------------
// POST /auth/verify-otp
// ---------------------------------------------------------------------------

// VerifyOTP completes the 2FA flow by validating the OTP code.
// The store decrypts the AES-256-GCM encrypted OTP from MongoDB and
// compares it against the submitted plaintext — identical to production.
//
// Accepts: { "email", "otp" }
func (a *Auth) VerifyOTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{
			"error": "method not allowed, use POST",
		})
		return
	}

	var req models.VerifyOTPRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}

	if req.Email == "" || req.OTP == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "email and otp are required",
		})
		return
	}

	clientIP := a.getClientIP(r)

	// Check if IP is locked out
	if denied(w, r, a.limiter.Check(clientIP), "too many failed attempts from this IP. Please try again in %.0f seconds.") {
		return
	}

	// Check if Email is locked out
	if denied(w, r, a.limiter.Check(req.Email), "too many failed attempts for this email. Please try again in %.0f seconds.") {
		return
	}
	if denied(w, r, a.limiter.CheckCode(req.Email), "too many failed attempts for this email. Please try again in %.0f seconds.") {
		return
	}

	ctx := r.Context()

	// 1. Check if user already exists in DB (2FA login verification flow)
	if user := a.store.GetByEmail(ctx, req.Email); user != nil {
		if user.EffectiveAccountStatus() == models.AccountStatusSuspended || !user.IsActive {
			writeJSON(w, http.StatusForbidden, map[string]string{
				"error": "account is suspended",
			})
			return
		}

		if err := a.store.VerifyOTP(ctx, req.Email, req.OTP); err != nil {
			a.limiter.RecordFailure(clientIP)
			a.limiter.RecordFailure(req.Email)
			a.limiter.RecordCodeFailure(req.Email)
			writeJSON(w, http.StatusUnauthorized, map[string]string{
				"error": "invalid or expired OTP code",
			})
			return
		}

		a.limiter.Reset(clientIP)
		a.limiter.Reset(req.Email)
		a.limiter.ResetCode(req.Email)

		logsafe.Printf("[AUTH] 2FA Login OTP verified: email=%s role=%s", user.Email, user.Role)

		restored, ok := a.reopenClosedAccount(w, r, user)
		if !ok {
			return
		}
		token, err := a.generateToken(user.ID, string(user.Role), user.TenantID, user.Email, []string{"pwd", "otp"})
		if err != nil {
			httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to generate token", err)
			return
		}

		response := map[string]any{
			"status":             "success",
			"message":            "2FA verification successful — authenticated",
			"user_id":            user.ID,
			"role":               user.Role,
			"username":           user.Username,
			"otp_verified":       true,
			"token":              token,
			"two_factor_enabled": user.Is2FAEnabled(),
		}
		if user.Role == models.RoleOwner {
			response["kyc_status"] = user.KYCStatus
		}
		if restored {
			response["account_restored"] = true
		}

		writeJSON(w, http.StatusOK, response)
		return
	}

	// 2. No user record exists in DB — check pending signup (Signup OTP verification flow)
	pending, err := a.store.GetAndConsumePendingSignup(ctx, req.Email, req.OTP)
	if err != nil {
		a.limiter.RecordFailure(clientIP)
		a.limiter.RecordFailure(req.Email)
		a.limiter.RecordCodeFailure(req.Email)
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "invalid or expired OTP code",
		})
		return
	}

	// Reset limits on success
	a.limiter.Reset(clientIP)
	a.limiter.Reset(req.Email)
	a.limiter.ResetCode(req.Email)

	// Build real user record now that OTP verification succeeded
	newUserID, err := generateID()
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to create user ID", err)
		return
	}

	newUser := &models.User{
		ID:        newUserID,
		Email:     pending.Email,
		Username:  pending.Username,
		Password:  pending.Password, // already bcrypt hashed
		Role:      pending.Role,
		IsActive:  true,
		CreatedAt: time.Now().UTC(),
	}

	if pending.Role == models.RoleOwner {
		newUser.KYCStatus = models.KYCPendingApproval
		newUser.TenantID = newUser.ID
	}

	if err := a.store.CreateUser(ctx, newUser); err != nil {
		if err.Error() == "email already registered" || err.Error() == "username already taken" {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error": err.Error(),
			})
			return
		}
		httpx.WriteSafeError(w, r, http.StatusConflict, httpx.ErrCodeConflict, "signup failed", err)
		return
	}

	logsafe.Printf("[AUTH] Signup completed & user created: email=%s role=%s id=%s", newUser.Email, newUser.Role, newUser.ID)

	token, err := a.generateToken(newUser.ID, string(newUser.Role), newUser.TenantID, newUser.Email, []string{"pwd", "otp"})
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to generate token", err)
		return
	}

	response := map[string]any{
		"status":             "success",
		"message":            "2FA verification successful — authenticated",
		"user_id":            newUser.ID,
		"role":               newUser.Role,
		"username":           newUser.Username,
		"otp_verified":       true,
		"token":              token,
		"two_factor_enabled": newUser.Is2FAEnabled(),
	}

	if newUser.Role == models.RoleOwner {
		response["kyc_status"] = newUser.KYCStatus
	}

	writeJSON(w, http.StatusOK, response)
}

// ---------------------------------------------------------------------------
// POST /auth/employee/toggle
// ---------------------------------------------------------------------------

// ToggleEmployee allows owners to activate or freeze their employee accounts.
//
// Accepts: { "employee_email", "owner_email", "set_active" }
func (a *Auth) ToggleEmployee(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{
			"error": "method not allowed, use POST",
		})
		return
	}

	var req models.ToggleEmployeeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}

	if req.EmployeeEmail == "" || req.OwnerEmail == "" || req.OwnerPassword == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "employee_email, owner_email, and owner_password are required",
		})
		return
	}

	clientIP := a.getClientIP(r)
	if denied(w, r, a.limiter.Check(clientIP), "too many attempts, locked out for %.0f seconds") {
		return
	}
	if denied(w, r, a.limiter.Check(req.OwnerEmail), "too many attempts, locked out for %.0f seconds") {
		return
	}

	ctx := r.Context()

	// Get Owner. Both failure shapes (nonexistent / non-owner account vs
	// wrong password) MUST be indistinguishable in status and body — the
	// prior distinct wordings confirmed which emails belong to real owners.
	owner := a.store.GetByEmail(ctx, req.OwnerEmail)
	if owner == nil || owner.Role != models.RoleOwner {
		_ = bcrypt.CompareHashAndPassword(dummyBcryptHash, []byte(req.OwnerPassword))
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "invalid owner credentials",
		})
		return
	}

	// Verify owner password using bcrypt
	if err := bcrypt.CompareHashAndPassword([]byte(owner.Password), []byte(req.OwnerPassword)); err != nil {
		a.limiter.RecordFailure(clientIP)
		a.limiter.RecordFailure(req.OwnerEmail)
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "invalid owner credentials",
		})
		return
	}

	// Verify owner is approved KYC
	if owner.KYCStatus != models.KYCApproved {
		logsafe.Printf("[KYC BLOCKED] Owner %s (ID: %s) attempted to toggle employee %s, but KYC status is %q", owner.Email, owner.ID, req.EmployeeEmail, owner.KYCStatus)
		a.ship(r.Context(), "KYC_BLOCKED", "auth-service", owner.ID, owner.ID, fmt.Sprintf("attempted to toggle employee %s, KYC status is %s", req.EmployeeEmail, owner.KYCStatus), a.getClientIP(r))
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "action blocked: owner KYC approval is pending",
		})
		return
	}

	// Verify owner has an active Paid tier subscription
	if a.userSvc != nil {
		tierReq, err := a.userSvc.NewRequest(ctx, http.MethodGet, "/users/subscription/internal?tenant_id="+url.QueryEscape(owner.ID), nil)
		if err == nil {
			a.withLegacyToken(tierReq)
			tierResp, err := a.userSvc.Send(tierReq)
			if err == nil {
				defer tierResp.Body.Close()
				if tierResp.StatusCode == http.StatusPaymentRequired {
					a.ship(ctx, "UPGRADE_REQUIRED", "auth-service", owner.ID, owner.ID, fmt.Sprintf("staff management toggle rejected for owner %s, paid subscription required", owner.ID), clientIP)
					writeJSON(w, http.StatusPaymentRequired, map[string]string{
						"error":   "upgrade_required",
						"message": "Staff management requires a paid subscription.",
					})
					return
				}
			}
		}
	}

	// Get Employee to resolve ID. Nonexistent and foreign-tenant employees
	// return the SAME status and body here: the previous 404-vs-400 split
	// distinguished "no such account" from "not yours".
	emp := a.store.GetByEmail(ctx, req.EmployeeEmail)
	if emp == nil {
		logsafe.Printf("[AUTH ERROR] ToggleEmployee failed: employee %q not found", req.EmployeeEmail)
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "employee not found or not authorized for this owner",
		})
		return
	}

	// SEC-07: freezing an employee must revoke their sessions. Order chosen:
	// revoke FIRST, then persist the inactive state. If revocation fails the
	// toggle fails and the account stays active (consistent, fail closed);
	// there is never a window where the account is frozen but its tokens are
	// still accepted. The reverse order (persist, roll back on revoke
	// failure) can itself fail mid-rollback and leave the account
	// inactive-but-unrevoked, which is the exact state this guards against.
	//
	// Ownership is re-checked here BEFORE revoking so that a toggle aimed at
	// another owner's employee cannot revoke that employee's sessions before
	// ToggleEmployeeActive rejects the request. The store still re-validates
	// atomically when persisting.
	if !req.SetActive {
		if emp.Role != models.RoleEmployee || emp.OwnerID != owner.ID {
			logsafe.Printf("[AUTH ERROR] ToggleEmployee refused for employee %q: not owned by %s", req.EmployeeEmail, owner.ID)
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "employee not found or not authorized for this owner",
			})
			return
		}
		if err := a.revokeAll(r.Context(), emp.ID); err != nil {
			logsafe.Printf("[AUTH ERROR] ToggleEmployee failed to revoke sessions for employee %s: %v", emp.ID, err)
			httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "failed to freeze employee account, please retry", err)
			return
		}
	}

	// Toggle Active Status
	err := a.store.ToggleEmployeeActive(ctx, req.EmployeeEmail, owner.ID, req.SetActive)
	if err != nil {
		// A revocation above may already have landed (freeze path): the
		// account stays active in that case, which is fail-closed — sessions
		// revoked, account not frozen.
		logsafe.Printf("[AUTH ERROR] ToggleEmployeeActive failed: %v", err)
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "employee not found or not authorized for this owner",
		})
		return
	}

	if !req.SetActive {
		a.reRevokeAfterPersist(ctx, "EMPLOYEE_FREEZE_REREVOKE_FAILED", owner.ID, owner.ID, clientIP, emp.ID)
	}

	statusStr := "frozen"
	if req.SetActive {
		statusStr = "activated"
	}

	// Reset limits on success
	a.limiter.Reset(clientIP)
	a.limiter.Reset(req.OwnerEmail)

	logsafe.Printf("[AUTH] Owner %s toggled employee %s to %s", owner.Email, req.EmployeeEmail, statusStr)

	writeJSON(w, http.StatusOK, map[string]any{
		"message":        fmt.Sprintf("employee account successfully %s", statusStr),
		"employee_email": req.EmployeeEmail,
		"is_active":      req.SetActive,
	})
}

// ---------------------------------------------------------------------------
// POST /auth/employee/action
// ---------------------------------------------------------------------------

// SimulateEmployeeAction represents a simulated write operation by an employee.
// It performs validation and appends the action to the audit log.
//
// Accepts: { "email", "action" }
func (a *Auth) SimulateEmployeeAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{
			"error": "method not allowed, use POST",
		})
		return
	}

	var req struct {
		Email  string `json:"email"`
		Action string `json:"action"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}

	if req.Email == "" || req.Action == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "email and action are required",
		})
		return
	}
	if len(req.Action) > 255 {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "action cannot exceed 255 characters",
		})
		return
	}

	// Validate caller JWT token matches requested employee email
	authHeader := r.Header.Get("Authorization")
	if !strings.HasPrefix(authHeader, "Bearer ") {
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "missing or invalid authorization header, Bearer token required",
		})
		return
	}
	tokenStr := strings.TrimPrefix(authHeader, "Bearer ")
	claims, err := a.validateToken(r.Context(), tokenStr)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
		return
	}

	if claims.Email != req.Email {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "access denied: token identity does not match requested employee email",
		})
		return
	}

	ctx := r.Context()

	// Fetch employee
	emp := a.store.GetByEmail(ctx, req.Email)
	if emp == nil || emp.Role != models.RoleEmployee {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "specified user is not an employee or does not exist",
		})
		return
	}

	// Verify employee is active
	if !emp.IsActive || emp.EffectiveAccountStatus() == models.AccountStatusSuspended {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "action blocked: employee account is frozen",
		})
		return
	}

	// Verify employee's owner has approved KYC and is active
	owner := a.store.GetByID(ctx, emp.OwnerID)
	if owner == nil || owner.KYCStatus != models.KYCApproved || owner.EffectiveAccountStatus() == models.AccountStatusSuspended || !owner.IsActive {
		ownerStatus := "none"
		if owner != nil {
			ownerStatus = string(owner.KYCStatus)
		}
		logsafe.Printf("[KYC BLOCKED] Employee %s (ID: %s, Owner ID: %s) attempted action %q, but owner KYC status is %q", emp.Email, emp.ID, emp.OwnerID, req.Action, ownerStatus)
		a.ship(r.Context(), "KYC_BLOCKED", "auth-service", emp.ID, emp.OwnerID, fmt.Sprintf("attempted action %s, owner KYC status is %s", req.Action, ownerStatus), a.getClientIP(r))
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "action blocked: owner KYC approval is pending",
		})
		return
	}

	// Append to Audit Log (no client IP: routine IPs are not persisted —
	// forensic IPs stay in CloudWatch security events; see models.AuditEntry).
	entry := models.AuditEntry{
		EmployeeID: emp.ID,
		TenantID:   emp.OwnerID,
		Action:     req.Action,
		Timestamp:  time.Now().UTC(),
	}
	if err := a.store.AppendAudit(ctx, entry); err != nil {
		logsafe.Printf("[AUDIT] Failed to record action in audit log: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to record audit entry"})
		return
	}

	// #nosec G706 //nolint:gosec -- action is sanitized by stripping carriage return and newline characters to prevent log injection
	logsafe.Printf("[AUDIT] Action recorded: employee=%s tenant=%s action=%s", emp.ID, emp.OwnerID, strings.ReplaceAll(strings.ReplaceAll(req.Action, "\n", " "), "\r", " "))

	writeJSON(w, http.StatusOK, map[string]any{
		"message":     "action recorded in audit log",
		"audit_entry": entry.ToResponse(),
	})
}

// GET /auth/user?id=<user_id>
func (a *Auth) GetUser(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{
			"error": "method not allowed, use GET",
		})
		return
	}

	id := httpx.BearerToken(r)
	if id == "" {
		// Deprecated fallback: ?user_token= keeps the shipped mobile app
		// working (removal date TBD). Prefer Authorization: Bearer.
		id = r.URL.Query().Get("user_token")
	}
	if id == "" {
		id = r.URL.Query().Get("user_id")
	}
	if id == "" {
		id = r.URL.Query().Get("id")
	}
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "id parameter is required",
		})
		return
	}

	ctx := r.Context()
	var lookupID string

	// A6: GET /auth/user serves two audiences. Internal services
	// (notification push fan-out) need device_tokens + tenant_id and
	// authenticate with their certificate; end-user callers (Flutter profile)
	// must not receive other-device tokens or tenant echoes — strip them.
	isInternal := a.isInternal(r)
	if isInternal {
		lookupID = id
	} else {
		claims, err := a.validateToken(r.Context(), id)
		if err != nil {
			httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
			return
		}
		lookupID = claims.UserID
	}

	user := a.store.GetByID(ctx, lookupID)
	if user == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error": "user not found",
		})
		return
	}

	deviceTokens := user.DeviceTokens
	if deviceTokens == nil {
		deviceTokens = []models.DeviceToken{}
	}

	resp := map[string]any{
		"id":                 user.ID,
		"email":              user.Email,
		"role":               user.Role,
		"username":           user.Username,
		"phone":              user.Phone,
		"frequent_addresses": user.FrequentAddresses,
		"saved_addresses":    user.SavedAddresses,
		"tenant_id":          user.TenantID,
		"kyc_status":         user.KYCStatus,
		"is_active":          user.IsActive,
		"account_status":     user.EffectiveAccountStatus(),
		"device_tokens":      deviceTokens,
		"two_factor_enabled": user.Is2FAEnabled(),
	}
	if !isInternal {
		// A6: end-user callers (Flutter profile) must not receive
		// other-device tokens or tenant echoes. Internal services
		// (notification push fan-out reads device_tokens; user-service
		// KYC checks read tenant_id) authenticate via X-Internal-Token
		// and keep the full map. Keys stay statically present so the
		// tests/contracts AST guards keep passing.
		delete(resp, "device_tokens")
		delete(resp, "tenant_id")
	}
	if user.Role == models.RoleEmployee {
		resp["kye_status"] = user.KYEStatus
	}
	if user.RejectionReason != "" {
		resp["rejection_reason"] = user.RejectionReason
	}
	if user.SuspensionReason != "" {
		resp["suspension_reason"] = user.SuspensionReason
	}
	writeJSON(w, http.StatusOK, resp)
}

// ---------------------------------------------------------------------------
// PATCH /auth/user — Self-service profile update for authenticated user
// ---------------------------------------------------------------------------

func (a *Auth) UpdateProfile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPatch && r.Method != http.MethodPut {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed, use PATCH or PUT"})
		return
	}

	claims, err := a.authenticateUser(r)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "missing or invalid authorization", err)
		return
	}

	userID := claims.UserID
	if userID == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid user token: missing user ID"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	// #nosec G120 //nolint:gosec -- body is bounded by http.MaxBytesReader, preventing memory exhaustion
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read request body"})
		return
	}
	if len(bodyBytes) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "request body cannot be empty"})
		return
	}

	var raw map[string]any
	if err := json.Unmarshal(bodyBytes, &raw); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}

	// IDOR Protection: If request body explicitly specifies user_id, id, or user_token that differs from JWT claims, reject with 403 Forbidden.
	if reqUserID, ok := raw["user_id"].(string); ok && reqUserID != "" && reqUserID != userID {
		logsafe.Printf("[SECURITY WARNING] User %s attempted IDOR profile update on user %s", userID, reqUserID) // #nosec G706 -- user IDs are authenticated claims vs request string
		a.ship(r.Context(), "IDOR_PROFILE_UPDATE_ATTEMPT", "auth-service", userID, reqUserID, fmt.Sprintf("user %s attempted profile update on user %s", userID, reqUserID), a.getClientIP(r))
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied: cannot update another user's profile"})
		return
	}
	if reqID, ok := raw["id"].(string); ok && reqID != "" && reqID != userID {
		logsafe.Printf("[SECURITY WARNING] User %s attempted IDOR profile update on user %s", userID, reqID) // #nosec G706 -- user IDs are authenticated claims vs request string
		a.ship(r.Context(), "IDOR_PROFILE_UPDATE_ATTEMPT", "auth-service", userID, reqID, fmt.Sprintf("user %s attempted profile update on user %s", userID, reqID), a.getClientIP(r))
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied: cannot update another user's profile"})
		return
	}
	if reqUserToken, ok := raw["user_token"].(string); ok && reqUserToken != "" {
		tokenClaims, err := a.validateToken(r.Context(), reqUserToken)
		if err != nil || tokenClaims.UserID != userID {
			logsafe.Printf("[SECURITY WARNING] User %s attempted IDOR profile update via mismatched user_token", userID) // #nosec G706 -- user IDs are authenticated claims
			a.ship(r.Context(), "IDOR_PROFILE_UPDATE_ATTEMPT", "auth-service", userID, reqUserToken, "user attempted profile update via mismatched user_token", a.getClientIP(r))
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied: cannot update another user's profile"})
			return
		}
	}

	ctx := r.Context()
	user := a.store.GetByID(ctx, userID)
	if user == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}

	updateFields := bson.M{}

	// 1. Username
	if val, exists := raw["username"]; exists {
		str, ok := val.(string)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "username must be a string"})
			return
		}
		str = strings.TrimSpace(str)
		if str == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "username cannot be empty"})
			return
		}
		runeCount := len([]rune(str))
		if runeCount < 3 || runeCount > 30 {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "username must be between 3 and 30 characters",
			})
			return
		}
		for _, r := range str {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == ' ' || (r >= 0x0600 && r <= 0x06FF)) {
				writeJSON(w, http.StatusBadRequest, map[string]string{
					"error": "username contains invalid characters",
				})
				return
			}
		}
		if str != user.Username {
			existing := a.store.GetByUsername(ctx, str)
			if existing != nil && existing.ID != user.ID {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "username is already taken"})
				return
			}
			updateFields["username"] = str
		}
	}

	// 2. Phone
	if val, exists := raw["phone"]; exists {
		str, ok := val.(string)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "phone must be a string"})
			return
		}
		str = strings.TrimSpace(str)
		if str == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "phone number cannot be empty"})
			return
		}
		if !phoneRegex.MatchString(str) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid phone number format"})
			return
		}
		updateFields["phone"] = str
	}

	// 3. Frequent Addresses
	if val, exists := raw["frequent_addresses"]; exists {
		arr, ok := val.([]any)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "frequent_addresses must be an array of strings"})
			return
		}
		if len(arr) > 10 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "frequent_addresses cannot exceed 10 entries"})
			return
		}
		addresses := make([]string, 0, len(arr))
		for _, item := range arr {
			addrStr, ok := item.(string)
			if !ok {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "frequent_addresses entries must be strings"})
				return
			}
			addrStr = strings.TrimSpace(addrStr)
			if addrStr != "" {
				if len([]rune(addrStr)) > 200 {
					writeJSON(w, http.StatusBadRequest, map[string]string{"error": "frequent_addresses entry cannot exceed 200 characters"})
					return
				}
				addresses = append(addresses, addrStr)
			}
		}
		updateFields["frequent_addresses"] = addresses
	}

	// 3b. Saved Addresses with coordinates (ADR-0028 §2.8)
	if val, exists := raw["saved_addresses"]; exists {
		rawArr, ok := val.([]any)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "saved_addresses must be an array of objects"})
			return
		}
		if len(rawArr) > 10 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "saved_addresses cannot exceed 10 entries"})
			return
		}
		bytesArr, err := json.Marshal(rawArr)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid saved_addresses format"})
			return
		}
		var parsed []models.SavedAddress
		if err := json.Unmarshal(bytesArr, &parsed); err != nil {
			httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid saved_addresses structure", err)
			return
		}

		derivedFrequent := make([]string, 0, len(parsed))
		for i := range parsed {
			addr := &parsed[i]
			addr.Address = models.SanitizeAddressText(addr.Address)
			if addr.Address == "" {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "address is required for saved address"})
				return
			}
			if len([]rune(addr.Address)) > models.MaxAddressLength {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "address cannot exceed 250 characters"})
				return
			}
			addr.Building = models.SanitizeAddressText(addr.Building)
			if len([]rune(addr.Building)) > models.MaxBuildingLength {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "building cannot exceed 50 characters"})
				return
			}
			addr.Floor = models.SanitizeAddressText(addr.Floor)
			if len([]rune(addr.Floor)) > models.MaxFloorLength {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "floor cannot exceed 20 characters"})
				return
			}
			addr.Apartment = models.SanitizeAddressText(addr.Apartment)
			if len([]rune(addr.Apartment)) > models.MaxApartmentLength {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "apartment cannot exceed 20 characters"})
				return
			}
			addr.Label = strings.TrimSpace(addr.Label)
			if addr.Label == "" {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "label is required for saved address"})
				return
			}
			if len([]rune(addr.Label)) > 100 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "label cannot exceed 100 characters"})
				return
			}
			addr.AddressNote = strings.TrimSpace(addr.AddressNote)
			if len([]rune(addr.AddressNote)) > 500 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "address_note cannot exceed 500 characters"})
				return
			}
			if addr.Latitude < -90 || addr.Latitude > 90 || addr.Longitude < -180 || addr.Longitude > 180 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid coordinates: latitude must be between -90 and 90, longitude between -180 and 180"})
				return
			}
			if addr.ID == "" {
				addr.ID = fmt.Sprintf("addr_%d_%d", time.Now().UnixNano(), i)
			}
			derivedFrequent = append(derivedFrequent, addr.Address)
		}

		updateFields["saved_addresses"] = parsed
		// Keep frequent_addresses as the derived string list for old apps (ADR-0028 §2.8)
		updateFields["frequent_addresses"] = derivedFrequent
	}

	// 4. Two-Factor Authentication (2FA) Preference Toggle
	if val, exists := raw["two_factor_enabled"]; exists {
		b, ok := val.(bool)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "two_factor_enabled must be a boolean"})
			return
		}
		if !b {
			clientIP := a.getClientIP(r)
			if denied(w, r, a.limiter.Check(clientIP), "too many failed attempts from this IP. Please try again in %.0f seconds.") {
				return
			}
			if user.Email != "" {
				if denied(w, r, a.limiter.Check(user.Email), "too many failed attempts for this account. Please try again in %.0f seconds.") {
					return
				}
			}

			// Disabling 2FA weakens account security and requires password re-verification.
			pwdVal, hasPwd := raw["password"]
			pwdStr, isStr := pwdVal.(string)
			if !hasPwd || !isStr || strings.TrimSpace(pwdStr) == "" {
				writeJSON(w, http.StatusBadRequest, map[string]string{
					"error": "current password is required to disable two-factor authentication",
				})
				return
			}
			if user.Password == "" {
				// Timing-parity: burn a real bcrypt comparison against a dummy hash
				// so accounts without passwords do not reveal account state or bypass timing.
				_ = bcrypt.CompareHashAndPassword(dummyBcryptHash, []byte(pwdStr))
				a.limiter.RecordFailure(clientIP)
				if user.Email != "" {
					a.limiter.RecordFailure(user.Email)
				}
				writeJSON(w, http.StatusUnauthorized, map[string]string{
					"error": "invalid password",
				})
				return
			}
			if err := bcrypt.CompareHashAndPassword([]byte(user.Password), []byte(pwdStr)); err != nil {
				a.limiter.RecordFailure(clientIP)
				if user.Email != "" {
					a.limiter.RecordFailure(user.Email)
				}
				writeJSON(w, http.StatusUnauthorized, map[string]string{
					"error": "invalid password",
				})
				return
			}

			// Reset limits on success
			a.limiter.Reset(clientIP)
			if user.Email != "" {
				a.limiter.Reset(user.Email)
			}
		}
		updateFields["two_factor_enabled"] = b
	}

	if len(updateFields) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"message": "no profile fields updated", "user": user})
		return
	}

	if err := a.store.UpdateUser(ctx, userID, bson.M{"$set": updateFields}); err != nil {
		logsafe.Printf("[AUTH] Failed to update user profile for user %s: %v", userID, err)
		if mongo.IsDuplicateKeyError(err) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "username is already taken"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to update user profile"})
		return
	}

	updatedUser := a.store.GetByID(ctx, userID)
	logsafe.Printf("[AUTH] User profile updated: id=%s username=%s", updatedUser.ID, updatedUser.Username) // #nosec G706 -- updatedUser.ID and Username are loaded from DB record
	writeJSON(w, http.StatusOK, map[string]any{
		"message": "profile updated successfully",
		"user":    updatedUser,
	})
}

// ---------------------------------------------------------------------------
// GET /auth/audit-log?tenant_id=<tenant_id>&limit=<n>&cursor=<next_cursor>
// ---------------------------------------------------------------------------

const (
	auditLogDefaultLimit = 50
	auditLogMaxLimit     = 200
	// auditLogUnpagedLimit caps a request with neither limit nor cursor.
	// Installed apps send neither and cannot ask for a second page, so they
	// get a much larger one.
	auditLogUnpagedLimit = 1000
)

// auditLogLimit reads the page size of a GET /auth/audit-log request.
func auditLogLimit(q url.Values) int {
	raw := q.Get("limit")
	if raw == "" && q.Get("cursor") == "" {
		return auditLogUnpagedLimit
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return auditLogDefaultLimit
	}
	return min(n, auditLogMaxLimit)
}

// GetAuditLog returns one page of a tenant's action server audit log, newest
// first. has_more tells whether older entries exist; next_cursor fetches them.
func (a *Auth) GetAuditLog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{
			"error": "method not allowed, use GET",
		})
		return
	}

	tenantID := r.URL.Query().Get("tenant_id")
	if tenantID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "tenant_id parameter is required",
		})
		return
	}

	requesterParam := httpx.BearerToken(r)
	if requesterParam == "" {
		// Deprecated fallback: ?requester_token= keeps the shipped mobile
		// app working (removal date TBD). Prefer Authorization: Bearer.
		requesterParam = r.URL.Query().Get("requester_token")
	}
	if requesterParam == "" {
		requesterParam = r.URL.Query().Get("requester_id")
	}
	if requesterParam == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "requester_id parameter is required",
		})
		return
	}

	claims, err := a.validateToken(r.Context(), requesterParam)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
		return
	}
	resolvedRequesterID := claims.UserID

	if resolvedRequesterID != tenantID {
		// #nosec G706 //nolint:gosec -- user and tenant IDs are validated and extracted from cryptographically verified JWT claims, log injection is not possible
		logsafe.Printf("[TENANT SCOPE BLOCKED] User %s attempted to access audit log for tenant %s", resolvedRequesterID, tenantID)
		a.ship(r.Context(), "TENANT_SCOPE_BLOCKED", "auth-service", resolvedRequesterID, tenantID, "attempted to access audit log", a.getClientIP(r))
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "access denied: you are not authorized to view this tenant's audit log",
		})
		return
	}

	ctx := r.Context()
	q := r.URL.Query()
	entries, nextCursor, err := a.store.GetAuditLog(ctx, tenantID, auditLogLimit(q), q.Get("cursor"))
	if errors.Is(err, store.ErrInvalidAuditCursor) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid cursor"})
		return
	}
	if err != nil {
		logsafe.Printf("[AUTH] Failed to load audit log: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load audit log"})
		return
	}

	// A1: project to the client-safe DTO — the owner UI must never
	// receive employee device IPs (no client_ip key in the response).
	resp := make([]models.AuditEntryResponse, 0, len(entries))
	for _, e := range entries {
		resp = append(resp, e.ToResponse())
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"count":       len(resp),
		"entries":     resp,
		"has_more":    nextCursor != "",
		"next_cursor": nextCursor,
	})
}

// ---------------------------------------------------------------------------
// POST /auth/refresh
// ---------------------------------------------------------------------------

// Refresh accepts a POST request with an expired or active JWT token and reissues a new one.
func (a *Auth) Refresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed, use POST"})
		return
	}

	var req struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}

	if req.Token == "" {
		// Fallback to Authorization header
		authHeader := r.Header.Get("Authorization")
		if strings.HasPrefix(authHeader, "Bearer ") {
			req.Token = strings.TrimPrefix(authHeader, "Bearer ")
		}
	}

	if req.Token == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "token is required"})
		return
	}

	// Validate token, allowing expired token to be parsed for refresh purposes
	claims, err := a.validateToken(r.Context(), req.Token)
	if err != nil && !errors.Is(err, jwt.ErrExpiredToken) {
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
		return
	}

	if claims.ExpiresAt != nil && time.Since(claims.ExpiresAt.Time) > 7*24*time.Hour {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "token expired too long ago to refresh"})
		return
	}

	ctx := r.Context()
	user := a.store.GetByID(ctx, claims.UserID)
	if user == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "user associated with token not found"})
		return
	}

	if !user.IsActive {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "user account is frozen/inactive"})
		return
	}
	if user.DeleteAfter != nil {
		// Only a new sign-in reopens an account that is waiting for deletion.
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "please sign in again"})
		return
	}

	amr := claims.AMR
	if len(amr) == 0 {
		amr = []string{"pwd"}
	}
	newToken, err := a.generateToken(user.ID, string(user.Role), user.TenantID, user.Email, amr)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to generate fresh token"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status": "success",
		"token":  newToken,
	})
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// dummyBcryptHash is a valid bcrypt digest of an unknown random string,
// compared against on every user-not-found authentication path so response
// timing is independent of account existence (cost 10).
var dummyBcryptHash = []byte("$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy")

func writeJSON(w http.ResponseWriter, status int, data any) {
	httpx.WriteJSON(w, status, data)
}

// denied answers a request a limiter did not allow and reports whether it
// answered. A locked-out caller gets 429 with limitedMsg, whose one verb takes
// the seconds to wait. A limiter that cannot reach its store denies too, with
// 503 and Retry-After: the caller did nothing wrong.
func denied(w http.ResponseWriter, r *http.Request, d ratelimit.Decision, limitedMsg string) bool {
	if d.Outcome == ratelimit.Limited {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": fmt.Sprintf(limitedMsg, d.Wait.Seconds())})
		return true
	}
	return httpx.WriteDecision(w, r, d)
}

// cryptoRandRead is the entropy source used by generateID and
// generate6DigitOTP. It is a package-level var so tests can inject a failing
// reader; production code must not reassign it.
var cryptoRandRead = rand.Read

// generateID creates a short random hex ID (16 chars).
func generateID() (string, error) {
	b := make([]byte, 8)
	if _, err := cryptoRandRead(b); err != nil {
		return "", fmt.Errorf("generateID: failed to read random bytes: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// generate6DigitOTP returns a cryptographically random 6-digit numeric OTP.
func generate6DigitOTP() (string, error) {
	b := make([]byte, 4)
	if _, err := cryptoRandRead(b); err != nil {
		return "", fmt.Errorf("generate6DigitOTP: failed to read random bytes: %w", err)
	}
	// Convert 4 random bytes to a number in [0, 999999].
	num := (uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])) % 1000000
	return fmt.Sprintf("%06d", num), nil
}

// getClientIP extracts the user's real IP from the request headers or RemoteAddr.
// Trust Chain Hop 2 (api-gateway -> auth-service):
// auth-service trusts X-Forwarded-For ONLY on a request from the api-gateway, identified by
// its verified certificate (GATEWAY_IDENTITY). Then it parses the first IP in the
// X-Forwarded-For chain (the original client IP preserved by api-gateway).
// Otherwise auth-service falls back to r.RemoteAddr.
func (a *Auth) getClientIP(r *http.Request) string {
	var ip string
	// Only the gateway, identified by its verified certificate, is believed
	// about the client address; it sets one X-Forwarded-For entry itself.
	if a.gatewayIdentity != "" && a.peer(r) == a.gatewayIdentity {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			ip = strings.TrimSpace(parts[0])
		} else if rip := r.Header.Get("X-Real-IP"); rip != "" {
			ip = rip
		}
	}

	if ip == "" {
		ip = r.RemoteAddr
	}

	if strings.Contains(ip, "]") {
		if idx := strings.LastIndex(ip, ":"); idx != -1 {
			ip = ip[:idx]
		}
		ip = strings.Trim(ip, "[]")
	} else {
		if count := strings.Count(ip, ":"); count == 1 {
			if idx := strings.LastIndex(ip, ":"); idx != -1 {
				ip = ip[:idx]
			}
		}
	}
	return ip
}

func (a *Auth) authenticateUser(r *http.Request) (*jwt.Claims, error) {
	authHeader := r.Header.Get("Authorization")
	if !strings.HasPrefix(authHeader, "Bearer ") {
		return nil, fmt.Errorf("missing or invalid authorization header, Bearer token required")
	}
	tokenStr := strings.TrimPrefix(authHeader, "Bearer ")
	return a.validateToken(r.Context(), tokenStr)
}

// POST /auth/kyb/upload?type=id_front|id_back|selfie|business_proof
func (a *Auth) UploadKYB(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}

	claims, err := a.authenticateUser(r)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "missing or invalid authorization", err)
		return
	}

	ctx := r.Context()
	user := a.store.GetByID(ctx, claims.UserID)
	if user == nil || user.Role != models.RoleOwner {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied: owner role required"})
		return
	}

	docType := r.URL.Query().Get("type")
	if docType != "id_front" && docType != "id_back" && docType != "selfie" && docType != "business_proof" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid doc type"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
	// #nosec G120 //nolint:gosec -- body is bounded by http.MaxBytesReader, preventing memory exhaustion
	if err := r.ParseMultipartForm(10 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "file too large (max 10MB) or invalid multipart"})
		return
	}

	file, _, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "file parameter is required"})
		return
	}
	defer file.Close()

	buf := make([]byte, 512)
	n, _ := file.Read(buf)
	contentType := http.DetectContentType(buf[:n])
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal server error", err)
		return
	}

	ext := ""
	switch contentType {
	case "image/jpeg":
		ext = "jpg"
	case "image/png":
		ext = "png"
	case "application/pdf":
		if docType == "business_proof" {
			ext = "pdf"
		}
	}

	if ext == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported file format"})
		return
	}

	key := fmt.Sprintf("kyb/%s/%s.%s", user.ID, docType, ext)
	if err := a.storage.Upload(ctx, key, file, contentType); err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal server error", err)
		return
	}

	update := bson.M{}
	switch docType {
	case "id_front":
		update["$set"] = bson.M{"id_front_doc": key}
	case "id_back":
		update["$set"] = bson.M{"id_back_doc": key}
	case "selfie":
		update["$set"] = bson.M{"selfie_doc": key}
	case "business_proof":
		update["$set"] = bson.M{"business_proof_doc": key}
	}

	if err := a.store.UpdateUser(ctx, user.ID, update); err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal server error", err)
		return
	}

	updated := a.store.GetByID(ctx, user.ID)
	if updated.IDFrontDoc != "" && updated.IDBackDoc != "" && updated.SelfieDoc != "" && updated.BusinessProofDoc != "" {
		if err := a.store.UpdateUser(ctx, user.ID, bson.M{"$set": bson.M{"kyc_status": models.KYCPendingApproval, "reviewer_id": "", "rejection_reason": ""}}); err != nil {
			logsafe.Printf("[KYB] failed to update status to pending: %v", err)
		}
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "uploaded", "key": key})
}

// POST /auth/kye/upload?type=id_front|id_back|selfie
func (a *Auth) UploadKYE(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}

	claims, err := a.authenticateUser(r)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "missing or invalid authorization", err)
		return
	}

	ctx := r.Context()
	user := a.store.GetByID(ctx, claims.UserID)
	if user == nil || user.Role != models.RoleEmployee {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied: employee role required"})
		return
	}

	docType := r.URL.Query().Get("type")
	if docType != "id_front" && docType != "id_back" && docType != "selfie" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid doc type"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
	// #nosec G120 //nolint:gosec -- body is bounded by http.MaxBytesReader, preventing memory exhaustion
	if err := r.ParseMultipartForm(10 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "file too large (max 10MB) or invalid multipart"})
		return
	}

	file, _, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "file parameter is required"})
		return
	}
	defer file.Close()

	buf := make([]byte, 512)
	n, _ := file.Read(buf)
	contentType := http.DetectContentType(buf[:n])
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal server error", err)
		return
	}

	ext := ""
	switch contentType {
	case "image/jpeg":
		ext = "jpg"
	case "image/png":
		ext = "png"
	}

	if ext == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported file format"})
		return
	}

	key := fmt.Sprintf("kye/%s/%s.%s", user.ID, docType, ext)
	if err := a.storage.Upload(ctx, key, file, contentType); err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal server error", err)
		return
	}

	update := bson.M{}
	switch docType {
	case "id_front":
		update["$set"] = bson.M{"id_front_doc": key}
	case "id_back":
		update["$set"] = bson.M{"id_back_doc": key}
	case "selfie":
		update["$set"] = bson.M{"selfie_doc": key}
	}

	if err := a.store.UpdateUser(ctx, user.ID, update); err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal server error", err)
		return
	}

	updated := a.store.GetByID(ctx, user.ID)
	if updated.IDFrontDoc != "" && updated.IDBackDoc != "" && updated.SelfieDoc != "" {
		if err := a.store.UpdateUser(ctx, user.ID, bson.M{"$set": bson.M{"kye_status": models.KYCPendingApproval, "reviewer_id": "", "rejection_reason": ""}}); err != nil {
			logsafe.Printf("[KYE] failed to update status to pending: %v", err)
		}
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "uploaded", "key": key})
}

// GET /auth/kyb-kye/pending
func (a *Auth) GetPendingKYBKYESubmissions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use GET"})
		return
	}

	reviewer, err := a.authenticateReviewer(r)
	if err != nil {
		writeReviewerAuthError(w, r, err)
		return
	}

	ctx := r.Context()
	users, err := a.store.GetPendingKYBKYE(ctx)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal server error", err)
		return
	}

	type Submission struct {
		UserID           string           `json:"user_id"`
		Email            string           `json:"email"`
		Username         string           `json:"username"`
		Role             models.Role      `json:"role"`
		KYCStatus        models.KYCStatus `json:"kyc_status,omitempty"`
		KYEStatus        models.KYCStatus `json:"kye_status,omitempty"`
		IDFrontURL       string           `json:"id_front_url,omitempty"`
		IDBackURL        string           `json:"id_back_url,omitempty"`
		SelfieURL        string           `json:"selfie_url,omitempty"`
		BusinessProofURL string           `json:"business_proof_url,omitempty"`
		DocumentErrors   []string         `json:"document_errors,omitempty"`
	}

	results := make([]Submission, 0, len(users))
	for _, u := range users {
		sub := Submission{
			UserID:    u.ID,
			Email:     u.Email,
			Username:  u.Username,
			Role:      u.Role,
			KYCStatus: u.KYCStatus,
			KYEStatus: u.KYEStatus,
		}

		if u.IDFrontDoc != "" {
			url, err := a.storage.GetSignedURL(ctx, u.IDFrontDoc, 15*time.Minute)
			if err != nil {
				logsafe.Printf("[AUTH] Failed to generate signed URL for id_front doc (user %s): %v", u.ID, err)
				sub.DocumentErrors = append(sub.DocumentErrors, "Failed to load id_front")
			} else {
				sub.IDFrontURL = url
				a.ship(ctx, "DOCUMENT_VIEWED", "auth-service", reviewer.ID, u.ID, fmt.Sprintf("generated signed url for IDFrontDoc key: %s", u.IDFrontDoc), a.getClientIP(r))
			}
		}
		if u.IDBackDoc != "" {
			url, err := a.storage.GetSignedURL(ctx, u.IDBackDoc, 15*time.Minute)
			if err != nil {
				logsafe.Printf("[AUTH] Failed to generate signed URL for id_back doc (user %s): %v", u.ID, err)
				sub.DocumentErrors = append(sub.DocumentErrors, "Failed to load id_back")
			} else {
				sub.IDBackURL = url
				a.ship(ctx, "DOCUMENT_VIEWED", "auth-service", reviewer.ID, u.ID, fmt.Sprintf("generated signed url for IDBackDoc key: %s", u.IDBackDoc), a.getClientIP(r))
			}
		}
		if u.SelfieDoc != "" {
			url, err := a.storage.GetSignedURL(ctx, u.SelfieDoc, 15*time.Minute)
			if err != nil {
				logsafe.Printf("[AUTH] Failed to generate signed URL for selfie doc (user %s): %v", u.ID, err)
				sub.DocumentErrors = append(sub.DocumentErrors, "Failed to load selfie")
			} else {
				sub.SelfieURL = url
				a.ship(ctx, "DOCUMENT_VIEWED", "auth-service", reviewer.ID, u.ID, fmt.Sprintf("generated signed url for SelfieDoc key: %s", u.SelfieDoc), a.getClientIP(r))
			}
		}
		if u.BusinessProofDoc != "" {
			url, err := a.storage.GetSignedURL(ctx, u.BusinessProofDoc, 15*time.Minute)
			if err != nil {
				logsafe.Printf("[AUTH] Failed to generate signed URL for business_proof doc (user %s): %v", u.ID, err)
				sub.DocumentErrors = append(sub.DocumentErrors, "Failed to load business_proof")
			} else {
				sub.BusinessProofURL = url
				a.ship(ctx, "DOCUMENT_VIEWED", "auth-service", reviewer.ID, u.ID, fmt.Sprintf("generated signed url for BusinessProofDoc key: %s", u.BusinessProofDoc), a.getClientIP(r))
			}
		}

		results = append(results, sub)
	}

	a.ship(ctx, "KYC_PENDING_LISTED", "auth-service", reviewer.ID, "", "retrieved list of pending KYB/KYE applications", a.getClientIP(r))

	writeJSON(w, http.StatusOK, results)
}

// POST /auth/kyb-kye/review
func (a *Auth) ReviewKYBKYESubmissions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}

	reviewer, err := a.authenticateReviewer(r)
	if err != nil {
		writeReviewerAuthError(w, r, err)
		return
	}

	var req struct {
		UserID string `json:"user_id"`
		Action string `json:"action"` // "approve" or "reject"
		Reason string `json:"reason,omitempty"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}

	if req.UserID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "user_id is required"})
		return
	}

	if req.Action != "approve" && req.Action != "reject" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "action must be approve or reject"})
		return
	}

	// ADR-0021: a rejection must always carry an explanation. Enforced at the
	// API layer (defense in depth) so the rule holds regardless of which
	// client calls this endpoint.
	if req.Action == "reject" && strings.TrimSpace(req.Reason) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reason is required for rejection"})
		return
	}

	// Bound the reason length, mirroring the RateJob comment limit.
	if len(req.Reason) > 1000 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reason exceeds maximum length of 1000 characters"})
		return
	}

	ctx := r.Context()
	targetUser := a.store.GetByID(ctx, req.UserID)
	if targetUser == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}

	isOwner := targetUser.Role == models.RoleOwner
	isEmployee := targetUser.Role == models.RoleEmployee

	if isOwner {
		if targetUser.KYCStatus != models.KYCPendingApproval {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "no pending KYB application for this owner"})
			return
		}
	} else if isEmployee {
		if targetUser.KYEStatus != models.KYCPendingApproval {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "no pending KYE application for this employee"})
			return
		}
	} else {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "specified user role cannot undergo KYB/KYE review"})
		return
	}

	var finalStatus models.KYCStatus
	if req.Action == "approve" {
		finalStatus = models.KYCApproved
	} else {
		finalStatus = models.KYCRejected
	}

	update := bson.M{
		"$set": bson.M{
			"reviewer_id":      reviewer.ID,
			"reviewed_at":      time.Now().UTC(),
			"rejection_reason": req.Reason,
		},
	}

	var statusField string
	if isOwner {
		statusField = "kyc_status"
		update["$set"].(bson.M)["kyc_status"] = finalStatus
	} else {
		statusField = "kye_status"
		update["$set"].(bson.M)["kye_status"] = finalStatus
	}

	updated, err := a.store.UpdateUserConditional(ctx, targetUser.ID, statusField, models.KYCPendingApproval, update)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal server error", err)
		return
	}
	if !updated {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "submission status has already changed or been reviewed"})
		return
	}

	if err := a.store.AppendAudit(ctx, models.AuditEntry{
		EmployeeID: reviewer.ID,
		TenantID:   targetUser.ID,
		Action:     "KYC_REVIEWED",
		Timestamp:  time.Now().UTC(),
	}); err != nil {
		logsafe.Printf("[AUTH] Failed to record KYC review in audit log: %v", err)
	}

	a.ship(ctx, "KYC_REVIEWED", "auth-service", reviewer.ID, req.UserID, fmt.Sprintf("action: %s, reason: %s", req.Action, req.Reason), a.getClientIP(r))
	a.recordAdminAudit(r, reviewer.ID, auditKYCReview, "user", req.UserID, req.Reason, "decision="+req.Action)

	// ADR-0021: fire-and-forget user notification. Deliberately decoupled from
	// the review transaction — a dispatch failure must never fail the
	// already-persisted review (see dispatchReviewOutcomeNotification).
	a.dispatchReviewOutcomeNotification(targetUser, finalStatus, req.Reason)

	writeJSON(w, http.StatusOK, map[string]string{"status": "reviewed", "action": req.Action})
}

// dispatchReviewOutcomeNotification informs the reviewed user of an approve or
// reject decision via notification-service's internal send endpoint
// (POST /notifications/send). It runs asynchronously: if the dispatch fails,
// the failure is logged distinctly under [KYC-NOTIFY] and swallowed — the
// review itself remains recorded and auditable, and the existing KYC status
// screens remain the source of truth. No inline retry in this iteration
// (deferred per ADR-0021).
func (a *Auth) dispatchReviewOutcomeNotification(targetUser *models.User, finalStatus models.KYCStatus, reason string) {
	if a.notificationSvc == nil {
		logsafe.Printf("[KYC-NOTIFY] notification-service not configured; skipping outcome notification for user %s", targetUser.ID)
		return
	}

	kind := "KYE"
	if targetUser.Role == models.RoleOwner {
		kind = "KYB"
	}

	var notifType, title, body string
	var params map[string]string // PUSH-L10N: notification-service AR/EN push templates
	switch finalStatus {
	case models.KYCApproved:
		notifType = "kyc_approved"
		title = "Verification approved"
		body = fmt.Sprintf("Your %s verification has been approved.", kind)
	case models.KYCRejected:
		notifType = "kyc_rejected"
		title = "Verification rejected"
		body = fmt.Sprintf("Your %s verification was rejected. Reason: %s", kind, reason)
		params = map[string]string{"reason": reason}
	default:
		return
	}

	payload := map[string]any{
		"type":      notifType,
		"tenant_id": targetUser.TenantID,
		"user_id":   targetUser.ID,
		"title":     title,
		"body":      body,
	}
	if params != nil {
		payload["params"] = params
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		logsafe.Printf("[KYC-NOTIFY] Failed to marshal outcome notification for user %s: %v", targetUser.ID, err)
		return
	}

	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				logsafe.Printf("[KYC-NOTIFY] Recovered from panic dispatching outcome notification for user %s: %v", targetUser.ID, rec)
			}
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		req, err := a.notificationSvc.NewRequest(ctx, http.MethodPost, "/notifications/send", bytes.NewReader(bodyBytes))
		if err != nil {
			logsafe.Printf("[KYC-NOTIFY] Failed to build outcome notification request for user %s: %v", targetUser.ID, err)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		a.withLegacyToken(req)

		resp, err := a.notificationSvc.Send(req)
		if err != nil {
			logsafe.Printf("[KYC-NOTIFY] FAILED to dispatch %s notification for user %s: %v (review remains recorded; status screens are source of truth)", notifType, targetUser.ID, err)
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			// #nosec G706 //nolint:gosec -- status code only; no user-controlled data interpolated
			logsafe.Printf("[KYC-NOTIFY] notification-service returned status %d for %s notification targeting user %s", resp.StatusCode, notifType, targetUser.ID)
			return
		}
	}()
}

// GET /auth/reviewer/user-documents?user_id=...&reason=...
// POST /auth/reviewer/user-documents (JSON body: {"user_id":"...","reason":"..."})
func (a *Auth) GetUserDocuments(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use GET or POST"})
		return
	}

	reviewer, err := a.authenticateReviewer(r)
	if err != nil {
		writeReviewerAuthError(w, r, err)
		return
	}

	var reqBody struct {
		UserID string `json:"user_id"`
		Email  string `json:"email"`
		Reason string `json:"reason"`
	}
	if r.Method == http.MethodPost && r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
			return
		}
	}

	userID := strings.TrimSpace(reqBody.UserID)
	if userID == "" {
		userID = strings.TrimSpace(r.URL.Query().Get("user_id"))
	}
	email := strings.TrimSpace(reqBody.Email)
	if email == "" {
		email = strings.TrimSpace(r.URL.Query().Get("email"))
	}
	if userID == "" && email == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "user_id or email is required"})
		return
	}

	reason := strings.TrimSpace(reqBody.Reason)
	if reason == "" {
		reason = strings.TrimSpace(r.URL.Query().Get("reason"))
	}
	if reason == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reason is required for out-of-band document access"})
		return
	}
	if len(reason) > 1000 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reason exceeds maximum length of 1000 characters"})
		return
	}

	ctx := r.Context()
	var u *models.User
	if userID != "" {
		u = a.store.GetByID(ctx, userID)
	} else {
		u = a.store.GetByEmail(ctx, email)
	}

	if u == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}

	type UserDocumentsResponse struct {
		UserID           string           `json:"user_id"`
		Email            string           `json:"email"`
		Username         string           `json:"username"`
		Role             models.Role      `json:"role"`
		KYCStatus        models.KYCStatus `json:"kyc_status,omitempty"`
		KYEStatus        models.KYCStatus `json:"kye_status,omitempty"`
		IDFrontURL       string           `json:"id_front_url,omitempty"`
		IDBackURL        string           `json:"id_back_url,omitempty"`
		SelfieURL        string           `json:"selfie_url,omitempty"`
		BusinessProofURL string           `json:"business_proof_url,omitempty"`
		DocumentErrors   []string         `json:"document_errors,omitempty"`
	}

	resp := UserDocumentsResponse{
		UserID:    u.ID,
		Email:     u.Email,
		Username:  u.Username,
		Role:      u.Role,
		KYCStatus: u.KYCStatus,
		KYEStatus: u.KYEStatus,
	}

	clientIP := a.getClientIP(r)

	if u.IDFrontDoc != "" {
		url, err := a.storage.GetSignedURL(ctx, u.IDFrontDoc, 15*time.Minute)
		if err != nil {
			// #nosec G706 //nolint:gosec -- u.ID is loaded from DB record
			logsafe.Printf("[AUTH] Failed to generate signed URL for id_front doc (user %s): %v", u.ID, err)
			resp.DocumentErrors = append(resp.DocumentErrors, "Failed to load id_front")
		} else {
			resp.IDFrontURL = url
			a.ship(ctx, "DOCUMENT_VIEWED", "auth-service", reviewer.ID, u.ID, fmt.Sprintf("out-of-band doc access (IDFrontDoc) key: %s reason: %s", u.IDFrontDoc, reason), clientIP)
		}
	}

	if u.IDBackDoc != "" {
		url, err := a.storage.GetSignedURL(ctx, u.IDBackDoc, 15*time.Minute)
		if err != nil {
			// #nosec G706 //nolint:gosec -- u.ID is loaded from DB record
			logsafe.Printf("[AUTH] Failed to generate signed URL for id_back doc (user %s): %v", u.ID, err)
			resp.DocumentErrors = append(resp.DocumentErrors, "Failed to load id_back")
		} else {
			resp.IDBackURL = url
			a.ship(ctx, "DOCUMENT_VIEWED", "auth-service", reviewer.ID, u.ID, fmt.Sprintf("out-of-band doc access (IDBackDoc) key: %s reason: %s", u.IDBackDoc, reason), clientIP)
		}
	}

	if u.SelfieDoc != "" {
		url, err := a.storage.GetSignedURL(ctx, u.SelfieDoc, 15*time.Minute)
		if err != nil {
			// #nosec G706 //nolint:gosec -- u.ID is loaded from DB record
			logsafe.Printf("[AUTH] Failed to generate signed URL for selfie doc (user %s): %v", u.ID, err)
			resp.DocumentErrors = append(resp.DocumentErrors, "Failed to load selfie")
		} else {
			resp.SelfieURL = url
			a.ship(ctx, "DOCUMENT_VIEWED", "auth-service", reviewer.ID, u.ID, fmt.Sprintf("out-of-band doc access (SelfieDoc) key: %s reason: %s", u.SelfieDoc, reason), clientIP)
		}
	}

	if u.BusinessProofDoc != "" {
		url, err := a.storage.GetSignedURL(ctx, u.BusinessProofDoc, 15*time.Minute)
		if err != nil {
			// #nosec G706 //nolint:gosec -- u.ID is loaded from DB record
			logsafe.Printf("[AUTH] Failed to generate signed URL for business_proof doc (user %s): %v", u.ID, err)
			resp.DocumentErrors = append(resp.DocumentErrors, "Failed to load business_proof")
		} else {
			resp.BusinessProofURL = url
			a.ship(ctx, "DOCUMENT_VIEWED", "auth-service", reviewer.ID, u.ID, fmt.Sprintf("out-of-band doc access (BusinessProofDoc) key: %s reason: %s", u.BusinessProofDoc, reason), clientIP)
		}
	}

	a.ship(ctx, "USER_DOCUMENTS_RETRIEVED", "auth-service", reviewer.ID, u.ID, fmt.Sprintf("retrieved documents for user %s reason: %s", u.ID, reason), clientIP)
	a.recordAdminAudit(r, reviewer.ID, auditUserDocumentsView, "user", u.ID, reason, "")

	writeJSON(w, http.StatusOK, resp)
}

// GET /auth/documents/view?token=xxx
func (a *Auth) ViewDocument(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use GET"})
		return
	}

	reviewer, err := a.authenticateReviewer(r)
	if err != nil {
		writeReviewerAuthError(w, r, err)
		return
	}

	tokenStr := r.URL.Query().Get("token")
	if tokenStr == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "token is required"})
		return
	}

	key, err := a.storage.ValidateSignedURLToken(tokenStr)
	if err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "invalid or expired token"})
		return
	}

	a.ship(r.Context(), "DOCUMENT_VIEWED", "auth-service", reviewer.ID, "", fmt.Sprintf("accessed document key: %s", key), a.getClientIP(r))
	a.recordAdminAudit(r, reviewer.ID, auditDocumentView, "document", key, "", "")

	file, err := a.storage.OpenFile(key)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "document not found"})
		return
	}
	defer file.Close()

	ext := filepath.Ext(key)
	contentType := "application/octet-stream"
	switch ext {
	case ".jpg", ".jpeg":
		contentType = "image/jpeg"
	case ".png":
		contentType = "image/png"
	case ".pdf":
		contentType = "application/pdf"
	}

	w.Header().Set("Content-Type", contentType)
	if _, err := io.Copy(w, file); err != nil {
		// #nosec G706 //nolint:gosec -- key is validated and extracted from cryptographically signed JWT token, log injection is not possible
		logsafe.Printf("[VIEW] failed to stream document %s: %v", key, err)
	}
}

// GET /auth/accounts
func (a *Auth) GetAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use GET"})
		return
	}

	reviewer, err := a.authenticateReviewer(r)
	if err != nil {
		writeReviewerAuthError(w, r, err)
		return
	}

	search := r.URL.Query().Get("search")
	role := r.URL.Query().Get("role")
	status := r.URL.Query().Get("status")

	// A limit above 100 means 100 here, not the default: the console relies on it.
	p := httpx.PageFrom(r, 20, 0)
	page, limit := p.Page, min(p.Limit, 100)

	ctx := r.Context()
	users, total, err := a.store.ListAccounts(ctx, search, role, status, page, limit)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal server error", err)
		return
	}

	items := make([]models.AccountDirectoryItem, 0, len(users))
	for _, u := range users {
		items = append(items, models.AccountDirectoryItem{
			ID:               u.ID,
			Email:            u.Email,
			Username:         u.Username,
			Role:             u.Role,
			KYCStatus:        u.KYCStatus,
			KYEStatus:        u.KYEStatus,
			AccountStatus:    u.EffectiveAccountStatus(),
			IsActive:         u.IsActive,
			SuspensionReason: u.SuspensionReason,
			SuspendedAt:      u.SuspendedAt,
			ReactivatedAt:    u.ReactivatedAt,
			CreatedAt:        u.CreatedAt,
		})
	}

	a.ship(ctx, "ACCOUNTS_LISTED", "auth-service", reviewer.ID, "", fmt.Sprintf("listed accounts search=%q role=%q status=%q page=%d limit=%d total=%d", search, role, status, page, limit, total), a.getClientIP(r))

	writeJSON(w, http.StatusOK, models.AccountDirectoryResponse{
		Accounts: items,
		Total:    total,
		Page:     page,
		Limit:    limit,
	})
}

// POST /auth/accounts/suspend or POST /auth/accounts/{id}/suspend
func (a *Auth) SuspendAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}

	reviewer, err := a.authenticateReviewer(r)
	if err != nil {
		writeReviewerAuthError(w, r, err)
		return
	}

	// Extract target user ID from PathValue, URL path prefix, or JSON body
	targetUserID := r.PathValue("id")
	if targetUserID == "" && strings.HasPrefix(r.URL.Path, "/auth/accounts/") {
		trimmed := strings.TrimPrefix(r.URL.Path, "/auth/accounts/")
		if idx := strings.Index(trimmed, "/suspend"); idx > 0 {
			targetUserID = trimmed[:idx]
		}
	}

	var req models.SuspendAccountRequest
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
	}
	if targetUserID == "" {
		targetUserID = req.UserID
	}

	if targetUserID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "user_id is required"})
		return
	}

	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reason is required for suspension"})
		return
	}
	if len(reason) > 1000 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reason exceeds maximum length of 1000 characters"})
		return
	}

	ctx := r.Context()
	targetUser := a.store.GetByID(ctx, targetUserID)
	if targetUser == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}

	// SEC-07b: invalidate active JWT tokens in Redis across all services
	// BEFORE persisting the suspension, same order as SEC-07's freeze. If
	// any revocation fails the suspension is aborted with 503 and nothing is
	// persisted, so there is never a suspended-but-unrevoked account. The
	// admin retries; until then ValidateToken already fails closed for every
	// token while Redis is unreachable.
	//
	// F-04: when suspending an owner, the cascade covers all tenant
	// employees. A failure on ANY of them aborts the whole suspension
	// (owner included): a partially revoked tenant is not reported as
	// suspended. Revocations that already landed stay in place, which only
	// logs those users out (fail closed).
	//
	// The employee lookup fails closed too: a store error aborts the
	// suspension instead of being read as "no employees", which would leave
	// every employee session alive under a suspended owner.
	revokeIDs := []string{targetUserID}
	if targetUser.Role == "owner" {
		employees, err := a.store.GetEmployeesByOwner(ctx, targetUserID)
		if err != nil {
			a.ship(ctx, "ACCOUNT_SUSPEND_REVOKE_FAILED", "auth-service", reviewer.ID, targetUserID, "suspension aborted: employee lookup for session revocation failed, account not suspended", a.getClientIP(r))
			httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "account suspension temporarily unavailable, please retry", err)
			return
		}
		for _, emp := range employees {
			if emp != nil && emp.ID != "" {
				revokeIDs = append(revokeIDs, emp.ID)
			}
		}
	}
	for _, id := range revokeIDs {
		if err := a.revokeAll(r.Context(), id); err != nil {
			a.ship(ctx, "ACCOUNT_SUSPEND_REVOKE_FAILED", "auth-service", reviewer.ID, targetUserID, fmt.Sprintf("suspension aborted: session revocation failed for user %s, account not suspended", id), a.getClientIP(r))
			httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "account suspension temporarily unavailable, please retry", err)
			return
		}
	}

	// Atomic CAS update: only suspend if not already suspended
	suspended, err := a.store.SuspendUser(ctx, targetUserID, reason, reviewer.ID)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal server error", err)
		return
	}
	if !suspended {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "account is already suspended"})
		return
	}

	a.reRevokeAfterPersist(ctx, "ACCOUNT_SUSPEND_REREVOKE_FAILED", reviewer.ID, targetUserID, a.getClientIP(r), revokeIDs...)

	// Append audit log
	if err := a.store.AppendAudit(ctx, models.AuditEntry{
		EmployeeID: reviewer.ID,
		TenantID:   targetUser.ID,
		Action:     "ACCOUNT_SUSPENDED",
		Timestamp:  time.Now().UTC(),
	}); err != nil {
		logsafe.Printf("[AUTH] Failed to record account suspension in audit log: %v", err)
	}

	a.ship(ctx, "ACCOUNT_SUSPENDED", "auth-service", reviewer.ID, targetUserID, fmt.Sprintf("reason: %s", reason), a.getClientIP(r))
	a.recordAdminAudit(r, reviewer.ID, auditAccountSuspend, "user", targetUserID, reason, "")

	// Dispatch notification fire-and-forget
	a.dispatchAccountStatusNotification(targetUser, models.AccountStatusSuspended, reason)

	writeJSON(w, http.StatusOK, map[string]any{
		"status":         "suspended",
		"user_id":        targetUserID,
		"account_status": models.AccountStatusSuspended,
	})
}

// POST /auth/accounts/reactivate or POST /auth/accounts/{id}/reactivate
func (a *Auth) ReactivateAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}

	reviewer, err := a.authenticateReviewer(r)
	if err != nil {
		writeReviewerAuthError(w, r, err)
		return
	}

	// Extract target user ID from PathValue, URL path prefix, or JSON body
	targetUserID := r.PathValue("id")
	if targetUserID == "" && strings.HasPrefix(r.URL.Path, "/auth/accounts/") {
		trimmed := strings.TrimPrefix(r.URL.Path, "/auth/accounts/")
		if idx := strings.Index(trimmed, "/reactivate"); idx > 0 {
			targetUserID = trimmed[:idx]
		}
	}

	var req models.ReactivateAccountRequest
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
	}
	if targetUserID == "" {
		targetUserID = req.UserID
	}

	if targetUserID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "user_id is required"})
		return
	}

	reason := strings.TrimSpace(req.Reason)
	if len(reason) > 1000 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reason exceeds maximum length of 1000 characters"})
		return
	}

	ctx := r.Context()
	targetUser := a.store.GetByID(ctx, targetUserID)
	if targetUser == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}

	// Atomic CAS update: only reactivate if currently suspended
	reactivated, err := a.store.ReactivateUser(ctx, targetUserID, reason, reviewer.ID)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal server error", err)
		return
	}
	if !reactivated {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "account is already active"})
		return
	}

	// Append audit log
	if err := a.store.AppendAudit(ctx, models.AuditEntry{
		EmployeeID: reviewer.ID,
		TenantID:   targetUser.ID,
		Action:     "ACCOUNT_REACTIVATED",
		Timestamp:  time.Now().UTC(),
	}); err != nil {
		logsafe.Printf("[AUTH] Failed to record account reactivation in audit log: %v", err)
	}

	a.ship(ctx, "ACCOUNT_REACTIVATED", "auth-service", reviewer.ID, targetUserID, fmt.Sprintf("reason: %s", reason), a.getClientIP(r))
	a.recordAdminAudit(r, reviewer.ID, auditAccountReactivate, "user", targetUserID, reason, "")

	// Dispatch notification fire-and-forget
	a.dispatchAccountStatusNotification(targetUser, models.AccountStatusActive, reason)

	writeJSON(w, http.StatusOK, map[string]any{
		"status":         "reactivated",
		"user_id":        targetUserID,
		"account_status": models.AccountStatusActive,
	})
}

// dispatchAccountStatusNotification informs the affected user of account suspension or reactivation
// via notification-service's internal send endpoint (POST /notifications/send).
func (a *Auth) dispatchAccountStatusNotification(targetUser *models.User, newStatus models.AccountStatus, reason string) {
	if a.notificationSvc == nil {
		logsafe.Printf("[ACCOUNT-NOTIFY] notification-service not configured; skipping account status notification for user %s", targetUser.ID)
		return
	}

	var notifType, title, body string
	var params map[string]string // PUSH-L10N: notification-service AR/EN push templates
	switch newStatus {
	case models.AccountStatusSuspended:
		notifType = "account_suspended"
		title = "Account suspended"
		body = fmt.Sprintf("Your account has been suspended. Reason: %s", reason)
		params = map[string]string{"reason": reason}
	case models.AccountStatusActive:
		notifType = "account_reactivated"
		title = "Account reactivated"
		body = "Your account has been reactivated and access has been restored."
	default:
		return
	}

	payload := map[string]any{
		"type":      notifType,
		"tenant_id": targetUser.TenantID,
		"user_id":   targetUser.ID,
		"title":     title,
		"body":      body,
	}
	if params != nil {
		payload["params"] = params
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		// #nosec G706 //nolint:gosec -- log format string does not interpolate unsanitized user inputs
		logsafe.Printf("[ACCOUNT-NOTIFY] Failed to marshal account status notification for user %s: %v", targetUser.ID, err)
		return
	}

	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				// #nosec G706 //nolint:gosec -- log format string does not interpolate unsanitized user inputs
				logsafe.Printf("[ACCOUNT-NOTIFY] Recovered from panic dispatching account status notification for user %s: %v", targetUser.ID, rec)
			}
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		req, err := a.notificationSvc.NewRequest(ctx, http.MethodPost, "/notifications/send", bytes.NewReader(bodyBytes))
		if err != nil {
			// #nosec G706 //nolint:gosec -- log format string does not interpolate unsanitized user inputs
			logsafe.Printf("[ACCOUNT-NOTIFY] Failed to build account status notification request for user %s: %v", targetUser.ID, err)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		a.withLegacyToken(req)

		resp, err := a.notificationSvc.Send(req)
		if err != nil {
			// #nosec G706 //nolint:gosec -- log format string does not interpolate unsanitized user inputs
			logsafe.Printf("[ACCOUNT-NOTIFY] FAILED to dispatch %s notification for user %s: %v", notifType, targetUser.ID, err)
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			// #nosec G706 //nolint:gosec -- status code only; no user-controlled data interpolated
			logsafe.Printf("[ACCOUNT-NOTIFY] notification-service returned status %d for %s notification targeting user %s", resp.StatusCode, notifType, targetUser.ID)
			return
		}
	}()
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func hashTokenPrefix(token string) string {
	sum := sha256.Sum256([]byte(token))
	hexStr := hex.EncodeToString(sum[:])
	if len(hexStr) > 16 {
		return hexStr[:16]
	}
	return hexStr
}

// ConsoleClientIPHeader carries the reviewer's browser IP from the
// kyc-reviewer-console (or the gateway's reviewer version handler) to
// auth-service, for the per-IP reviewer rate limit.
const ConsoleClientIPHeader = "X-Console-Client-IP"

// getReviewerClientIP returns the key for the per-IP reviewer rate limit.
// X-Forwarded-For and X-Real-IP are never trusted here: every hop can append
// to them, and a caller that rotated them got a fresh per-IP budget on each
// attempt. Only the dedicated X-Console-Client-IP header is trusted, and only
// on a request from a service of the internal network, identified by its
// verified certificate (the console, or the gateway's reviewer version
// handler), and whose value parses as an IP. Everything else keys on RemoteAddr.
//
// certCallers, the services an endpoint names besides those, are trusted the
// same way.
func (a *Auth) getReviewerClientIP(r *http.Request, certCallers ...string) string {
	if a.peerIs(r, append(a.reviewerProxies(), certCallers...)...) {
		if ip := cleanIP(strings.TrimSpace(r.Header.Get(ConsoleClientIPHeader))); ip != "" && net.ParseIP(ip) != nil {
			return ip
		}
	}
	return cleanIP(r.RemoteAddr)
}

// reviewerProxies are the services that report the reviewer's browser address.
func (a *Auth) reviewerProxies() []string {
	names := append([]string{}, a.reviewerCallers...)
	names = append(names, a.internalCallers...)
	if a.gatewayIdentity != "" {
		names = append(names, a.gatewayIdentity)
	}
	return names
}

func cleanIP(ip string) string {
	if strings.Contains(ip, "]") {
		if idx := strings.LastIndex(ip, ":"); idx != -1 {
			ip = ip[:idx]
		}
		ip = strings.Trim(ip, "[]")
	} else if count := strings.Count(ip, ":"); count == 1 {
		if idx := strings.LastIndex(ip, ":"); idx != -1 {
			ip = ip[:idx]
		}
	}
	return ip
}

// ReviewerRateLimitError indicates that the reviewer login attempt was rejected due to rate limiting.
type ReviewerRateLimitError struct {
	Remaining time.Duration
}

func (e *ReviewerRateLimitError) Error() string {
	return fmt.Sprintf("too many failed reviewer login attempts. Please try again in %.0f seconds.", e.Remaining.Seconds())
}

// errReviewerLimiter is a reviewer sign-in denied because the limiter's store
// is unavailable: an outage (503), not a lockout of this client.
type errReviewerLimiter struct{ decision ratelimit.Decision }

func (e *errReviewerLimiter) Error() string { return "reviewer limiter unavailable" }
func (e *errReviewerLimiter) Unwrap() error { return e.decision.Err }

// reviewerDenial is the error of a reviewer sign-in the limiters did not
// allow, or nil when all of them did. A known lockout (the longest) wins over
// an outage of another limiter.
func reviewerDenial(ds ...ratelimit.Decision) error {
	var limited, down *ratelimit.Decision
	for i := range ds {
		d := &ds[i]
		switch {
		case d.Allowed():
		case d.Outcome != ratelimit.Limited:
			down = d
		case limited == nil || d.Wait > limited.Wait:
			limited = d
		}
	}
	switch {
	case limited != nil:
		return &ReviewerRateLimitError{Remaining: limited.Wait}
	case down != nil:
		return &errReviewerLimiter{decision: *down}
	}
	return nil
}

func writeReviewerAuthError(w http.ResponseWriter, r *http.Request, err error) {
	var down *errReviewerLimiter
	if errors.As(err, &down) {
		httpx.WriteDecision(w, r, down.decision)
		return
	}
	var rle *ReviewerRateLimitError
	if errors.As(err, &rle) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{
			"error": rle.Error(),
		})
		return
	}
	writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
}

// authenticateReviewer verifies the reviewer's credentials.
// It checks both the X-Internal-Token and the X-Reviewer-Token headers.
// Defaulting to requiring both as the safer option (internal network context + reviewer token).
// Enforces rate limiting keyed by token hash prefix + forwarded client IP (trusted via internal token), with a global ceiling.
func (a *Auth) authenticateReviewer(r *http.Request) (*models.Reviewer, error) {
	return a.authenticateReviewerFrom(r, a.reviewerCallers...)
}

// authenticateReviewerFrom is authenticateReviewer where, besides the
// X-Internal-Token, a verified mTLS certificate named in certCallers counts
// as the internal network context. Only GET /auth/reviewer/verify passes a
// name (the weft chat service, which holds no internal token), so the
// reviewer write endpoints still require the token.
//
// The chat service relays tokens from public routes, where anyone can send
// made-up ones. Its failures are therefore counted per end client, apart from
// the console's keys, and never toward the global ceiling. The user and
// notification services take a reviewer only from the console's certificate.
func (a *Auth) authenticateReviewerFrom(r *http.Request, certCallers ...string) (*models.Reviewer, error) {
	// FLAGGED: Operationally, KYB/KYE reviews could be performed by internal staff via an internal network
	// or remote staff over HTTPS. As it is unclear whether remote access is required without the internal token,
	// we default to the safer option of requiring BOTH the X-Internal-Token (internal network context)
	// and the reviewer token (X-Reviewer-Token).

	// 1. The caller must be one of the services named for this endpoint,
	// identified by its verified certificate.
	if !a.peerIs(r, certCallers...) {
		return nil, errors.New("unauthorized internal caller")
	}

	// 2. Check global failed-attempt ceiling
	if err := reviewerDenial(a.limiter.CheckReviewerGlobal()); err != nil {
		return nil, err
	}

	// 3. Extract forwarded client IP (trusted because the caller is a verified service)
	clientIP := a.getReviewerClientIP(r, certCallers...)
	relayed := a.peerIs(r, CallerChat)
	if relayed {
		clientIP = "chat:" + clientIP
	}
	// recordFailure counts a refused attempt against keys and returns the
	// denial it caused, nil when none.
	recordFailure := func(keys ...string) error {
		var ds []ratelimit.Decision
		for _, key := range keys {
			ds = append(ds, a.limiter.RecordReviewerFailure(key))
		}
		if !relayed {
			ds = append(ds, a.limiter.RecordReviewerGlobalFailure())
		}
		return reviewerDenial(ds...)
	}

	// Check if client IP is currently locked out
	if err := reviewerDenial(a.limiter.CheckReviewer(clientIP)); err != nil {
		return nil, err
	}

	// 4. Verify X-Reviewer-Token header
	reviewerToken := r.Header.Get("X-Reviewer-Token")
	if reviewerToken == "" {
		if err := recordFailure(clientIP); err != nil {
			return nil, err
		}
		return nil, errors.New("missing reviewer token")
	}

	tokenPrefixKey := "tok_prefix:" + hashTokenPrefix(reviewerToken)
	// Check if attempted token hash prefix is currently locked out
	if err := reviewerDenial(a.limiter.CheckReviewer(tokenPrefixKey)); err != nil {
		return nil, err
	}

	ctx := r.Context()
	rev, err := a.store.GetReviewerByToken(ctx, reviewerToken)
	if err != nil {
		if err := recordFailure(clientIP, tokenPrefixKey); err != nil {
			return nil, err
		}
		return nil, errors.New("invalid reviewer token")
	}

	// Constant-time confirmation against the single candidate row. The stored
	// credential is a SHA-256 digest for all reviewers onboarded since the
	// at-rest hashing migration, so the presented RAW token must be hashed
	// before comparison; legacy plaintext rows compare directly.
	if !store.MatchesStoredReviewerCredential(rev.Token, reviewerToken) {
		if err := recordFailure(clientIP, tokenPrefixKey); err != nil {
			return nil, err
		}
		return nil, errors.New("invalid reviewer token")
	}

	// Reset failure counter on successful authentication
	a.limiter.ResetReviewer(clientIP)
	a.limiter.ResetReviewer(tokenPrefixKey)

	return rev, nil
}

// VerifyReviewer verifies a reviewer's token and returns reviewer identity.
// GET /auth/reviewer/verify
func (a *Auth) VerifyReviewer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use GET"})
		return
	}

	callers := append([]string{CallerChat, CallerUser, CallerNotification}, a.reviewerCallers...)
	// The gateway forwards client traffic with its own certificate, so here
	// that certificate alone means nothing. A gateway that still speaks the
	// original protocol also sends the shared token, which every gateway
	// strips from client requests. Migration only: off without
	// LEGACY_INTERNAL_TOKEN.
	if a.hasLegacyToken(r) {
		callers = append(callers, a.gatewayIdentity)
	}
	reviewer, err := a.authenticateReviewerFrom(r, callers...)
	if err != nil {
		writeReviewerAuthError(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"id":   reviewer.ID,
		"name": reviewer.Name,
	})
}

// VerifyReviewerFromGateway is GET /auth/reviewer/verify for the api-gateway's
// own reviewer version handler. It is a separate path because the gateway
// also forwards public traffic with the same certificate: this path is not
// under /auth/, so nothing a client sends through the gateway reaches it.
// GET /internal/reviewer/verify
func (a *Auth) VerifyReviewerFromGateway(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use GET"})
		return
	}
	reviewer, err := a.authenticateReviewerFrom(r, a.gatewayIdentity)
	if err != nil {
		writeReviewerAuthError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": reviewer.ID, "name": reviewer.Name})
}

// Logout ends the session of the token.
//
// POST /auth/logout
// Accepts, optionally: { "restore_credential_id": "..." }, the restore key of
// this device, which is deleted too. When that fails nothing is revoked, so
// the app can call again.
func (a *Auth) Logout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}

	authHeader := r.Header.Get("Authorization")
	if !strings.HasPrefix(authHeader, "Bearer ") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing or invalid authorization header, Bearer token required"})
		return
	}
	tokenStr := strings.TrimPrefix(authHeader, "Bearer ")

	r.Body = http.MaxBytesReader(w, r.Body, maxRestoreKeyBodyBytes)
	var req struct {
		RestoreCredentialID string `json:"restore_credential_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}
	if req.RestoreCredentialID != "" {
		// An expired token may still log out, as in RevokeToken.
		claims, err := a.validateToken(r.Context(), tokenStr)
		if err != nil && !errors.Is(err, jwt.ErrExpiredToken) {
			httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "logout failed", err)
			return
		}
		if err := a.store.DeleteRestoreKey(r.Context(), claims.UserID, req.RestoreCredentialID); err != nil {
			writeRestoreUnavailable(w, r, err)
			return
		}
	}

	err := a.revokeToken(r.Context(), tokenStr)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "logout failed", err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"message": "successfully logged out"})
}

// ResendOTPRequest represents the payload for resending an OTP.
type ResendOTPRequest struct {
	Email string `json:"email"`
}

// ResendOTP handles resending a fresh OTP for unconfirmed accounts.
func (a *Auth) ResendOTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{
			"error": "method not allowed, use POST",
		})
		return
	}

	var req ResendOTPRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}

	if req.Email == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "email is required",
		})
		return
	}

	clientIP := a.getClientIP(r)

	// Check if IP is locked out
	if denied(w, r, a.limiter.Check(clientIP), "too many attempts from this IP. Please try again in %.0f seconds.") {
		return
	}

	// Check if Email is locked out
	if denied(w, r, a.limiter.Check(req.Email), "too many attempts for this email. Please try again in %.0f seconds.") {
		return
	}

	ctx := r.Context()

	// Generic success response to avoid identity leakage
	genericResponse := map[string]any{
		"status":  "success",
		"message": "OTP dispatched",
	}

	user := a.store.GetByEmail(ctx, req.Email)
	if user != nil {
		// If user has an active, unverified 2FA login challenge, generate and dispatch a new OTP.
		if user.OTPCode != "" && !user.OTPVerified && user.EffectiveAccountStatus() != models.AccountStatusSuspended && user.IsActive {
			otpCode, err := generate6DigitOTP()
			if err != nil {
				httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to generate OTP", err)
				return
			}
			if err := a.store.SetOTP(ctx, user.Email, otpCode); err != nil {
				httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to set OTP", err)
				return
			}
			if err := a.dispatcher.Dispatch(user.Email, otpCode); err != nil {
				logsafe.Printf("[AUTH] OTP resend dispatch error via %s: %v", a.dispatcher.Name(), err)
			}
			if a.isLocal {
				logsafe.Printf("[AUTH] OTP generated for 2FA login resend: email=%s code=%s dispatcher=%s",
					user.Email, otpCode, a.dispatcher.Name())
				genericResponse["dev_otp"] = otpCode
			} else {
				logsafe.Printf("[AUTH] OTP generated for 2FA login resend: email=%s dispatcher=%s",
					user.Email, a.dispatcher.Name())
			}
			a.limiter.RecordFailure(clientIP)
			a.limiter.RecordFailure(req.Email)
			writeJSON(w, http.StatusOK, genericResponse)
			return
		}

		// Existing user without pending login challenge: record limiter failure and return generic response
		a.limiter.RecordFailure(clientIP)
		a.limiter.RecordFailure(req.Email)
		writeJSON(w, http.StatusOK, genericResponse)
		return
	}

	// Check if a pending signup exists for this email
	pending := a.store.GetPendingSignup(ctx, req.Email)
	if pending == nil {
		a.limiter.RecordFailure(clientIP)
		a.limiter.RecordFailure(req.Email)
		writeJSON(w, http.StatusOK, genericResponse)
		return
	}

	// Pending signup found: generate a fresh 6-digit OTP code and overwrite the pending signup.
	otpCode, err := generate6DigitOTP()
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to generate OTP", err)
		return
	}
	if err := a.store.SetPendingSignup(ctx, req.Email, pending, otpCode); err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to set OTP", err)
		return
	}

	// Dispatch via the configured dispatcher (mock logs to stdout).
	if err := a.dispatcher.Dispatch(req.Email, otpCode); err != nil {
		logsafe.Printf("[AUTH] OTP resend dispatch error via %s: %v", a.dispatcher.Name(), err)
	}

	if a.isLocal {
		logsafe.Printf("[AUTH] OTP generated for resend: email=%s code=%s dispatcher=%s",
			req.Email, otpCode, a.dispatcher.Name())
		genericResponse["dev_otp"] = otpCode
	} else {
		logsafe.Printf("[AUTH] OTP generated for resend: email=%s dispatcher=%s",
			req.Email, a.dispatcher.Name())
	}

	// Record request in rate limiter
	a.limiter.RecordFailure(clientIP)
	a.limiter.RecordFailure(req.Email)

	writeJSON(w, http.StatusOK, genericResponse)
}

// ---------------------------------------------------------------------------
// POST /auth/forgot-password
// ---------------------------------------------------------------------------

// ForgotPassword dispatches a 6-digit password reset OTP to the specified email if registered.
// Regardless of whether the email exists or OTP generation fails, it returns an identical 200 OK
// response to prevent identity enumeration.
func (a *Auth) ForgotPassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{
			"error": "method not allowed, use POST",
		})
		return
	}

	var req models.ForgotPasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}

	if req.Email == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "email is required",
		})
		return
	}

	clientIP := a.getClientIP(r)

	// Rate limiting check on client IP
	if denied(w, r, a.limiter.Check(clientIP), "too many attempts from this IP. Please try again in %.0f seconds.") {
		return
	}

	// Rate limiting check on Email
	if denied(w, r, a.limiter.Check(req.Email), "too many attempts for this email. Please try again in %.0f seconds.") {
		return
	}

	ctx := r.Context()
	user := a.store.GetByEmail(ctx, req.Email)

	// Base response payload identical for all cases to prevent account enumeration.
	resp := map[string]any{
		"status":  "success",
		"message": "If an account exists for this email, a reset code has been sent.",
	}

	if user == nil {
		a.limiter.RecordFailure(clientIP)
		a.limiter.RecordFailure(req.Email)
		writeJSON(w, http.StatusOK, resp)
		return
	}

	// User exists: generate OTP, encrypt & store in MongoDB, and dispatch.
	otpCode, err := generate6DigitOTP()
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to generate OTP", err)
		return
	}

	if err := a.store.SetOTP(ctx, user.Email, otpCode); err != nil {
		logsafe.Printf("[AUTH] Failed to set password reset OTP for %s: %v", user.Email, err)
		writeJSON(w, http.StatusOK, resp)
		return
	}

	if err := a.dispatcher.Dispatch(user.Email, otpCode); err != nil {
		logsafe.Printf("[AUTH] Password reset OTP dispatch error for %s via %s: %v", user.Email, a.dispatcher.Name(), err)
	}

	if a.isLocal {
		logsafe.Printf("[AUTH] Password reset OTP generated: email=%s code=%s dispatcher=%s",
			user.Email, otpCode, a.dispatcher.Name())
		resp["dev_otp"] = otpCode
	} else {
		logsafe.Printf("[AUTH] Password reset OTP generated: email=%s dispatcher=%s",
			user.Email, a.dispatcher.Name())
	}

	writeJSON(w, http.StatusOK, resp)
}

// ---------------------------------------------------------------------------
// POST /auth/reset-password/verify-code (ADR-0026 phase 1)
// ---------------------------------------------------------------------------

// VerifyResetCode validates a password-reset OTP code WITHOUT changing the
// password or issuing any session/token. On success it mints a single-use,
// short-lived phase-2 reset token (returned raw exactly once, in this
// response) and stores only its hash — the store atomically consumes the
// code and writes the token fields in one write. The new password is set
// later via POST /auth/reset-password, which requires that token. This must
// NOT be confused with a.VerifyOTP (auth.go VerifyOTP), which serves the
// login/signup 2FA flow and issues JWTs — a reset code must never become
// an authentication grant.
//
// Accepts: { "email", "otp" }
func (a *Auth) VerifyResetCode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{
			"error": "method not allowed, use POST",
		})
		return
	}

	var req models.VerifyResetCodeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}

	if req.Email == "" || req.OTP == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "email and otp are required",
		})
		return
	}

	clientIP := a.getClientIP(r)

	// Rate limiting check on client IP — BEFORE any OTP comparison.
	if denied(w, r, a.limiter.Check(clientIP), "too many attempts from this IP. Please try again in %.0f seconds.") {
		return
	}

	// Rate limiting check on Email — BEFORE any OTP comparison.
	if denied(w, r, a.limiter.Check(req.Email), "too many attempts for this email. Please try again in %.0f seconds.") {
		return
	}
	if denied(w, r, a.limiter.CheckCode(req.Email), "too many attempts for this email. Please try again in %.0f seconds.") {
		return
	}

	ctx := r.Context()

	// Validate OTP against MongoDB and mint the phase-2 token atomically
	// (code consumed + token hash/expiry written in one update). Every
	// failure cause — unknown email, wrong code, expired code, no code
	// pending — returns an error here and maps to the SAME generic response
	// below (no oracle).
	rawToken, err := a.store.VerifyOTPAndIssueResetToken(ctx, req.Email, req.OTP)
	if err != nil {
		a.limiter.RecordFailure(clientIP)
		a.limiter.RecordFailure(req.Email)
		a.limiter.RecordCodeFailure(req.Email)
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "invalid or expired OTP code",
		})
		return
	}

	// Reset limiter on successful code verification
	a.limiter.Reset(clientIP)
	a.limiter.Reset(req.Email)
	a.limiter.ResetCode(req.Email)

	logsafe.Printf("[AUTH] Password reset code verified for email=%s", req.Email)

	// The raw token is returned EXACTLY once, here — never logged, never
	// persisted. No session, no user object.
	writeJSON(w, http.StatusOK, map[string]any{
		"status":      "success",
		"message":     "reset code verified",
		"reset_token": rawToken,
	})
}

// ---------------------------------------------------------------------------
// POST /auth/reset-password (ADR-0026 phase 2)
// ---------------------------------------------------------------------------

// ResetPassword sets a new password for the holder of a live phase-1 reset
// token (POST /auth/reset-password/verify-code). It accepts NO raw OTP
// code, and the email alone is NOT sufficient: the caller must present the
// single-use token, proving it is the same party that supplied the correct
// OTP. The token's own short expiry (from verification time) is the only
// deadline — otp_expires_at no longer gates this endpoint. On success the
// token (and the OTP fields) are cleared so the token cannot be reused for
// a second reset.
func (a *Auth) ResetPassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{
			"error": "method not allowed, use POST",
		})
		return
	}

	var req models.ResetPasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}

	if req.Email == "" || req.NewPassword == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "email and new_password are required",
		})
		return
	}

	clientIP := a.getClientIP(r)

	// Rate limiting check on client IP
	if denied(w, r, a.limiter.Check(clientIP), "too many attempts from this IP. Please try again in %.0f seconds.") {
		return
	}

	// Rate limiting check on Email
	if denied(w, r, a.limiter.Check(req.Email), "too many attempts for this email. Please try again in %.0f seconds.") {
		return
	}

	ctx := r.Context()

	// Phase-2 gate (ADR-0026 as amended): possession of a live reset token.
	// An empty/missing token is NOT a distinct 400 path — it falls through
	// to the same generic 401 as a wrong or expired one, so the endpoint
	// never distinguishes "no token" from "bad token". All failure causes —
	// unknown email, no token issued, wrong token, expired token — record
	// rate-limit failures and return the SAME generic error (no oracle).
	user, err := a.store.VerifyResetToken(ctx, req.Email, req.ResetToken)
	if err != nil {
		a.limiter.RecordFailure(clientIP)
		a.limiter.RecordFailure(req.Email)
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "invalid or expired reset verification",
		})
		return
	}

	// Reset limiter on successful verification check
	a.limiter.Reset(clientIP)
	a.limiter.Reset(req.Email)

	// SEC-03: enforce the shared password policy after token verification
	// (so invalid-token probes keep returning the same generic 401 and no
	// policy oracle is exposed before possession is proven) and before
	// hashing. A rejected attempt does NOT consume the single-use token:
	// the holder can retry with a compliant password.
	if err := passwordpolicy.Validate(req.NewPassword); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": err.Error(),
		})
		return
	}

	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to hash password", err)
		return
	}

	// SEC-07b: revoke every existing session BEFORE the new password is
	// persisted. If revocation fails the reset fails closed: the password is
	// NOT changed and the reset token is NOT consumed, so the holder can
	// retry once Redis is back. The reverse order (persist, roll back on
	// revoke failure) can itself fail mid-rollback and leave a new password
	// with the old sessions still alive, which is what this guards against.
	// If revocation succeeds but the update below fails, the user is merely
	// logged out with the old password intact (fail closed).
	if err := a.revokeAll(r.Context(), user.ID); err != nil {
		a.ship(ctx, "PASSWORD_RESET_REVOKE_FAILED", "auth-service", user.ID, user.TenantID, "password reset aborted: session revocation failed, password unchanged", clientIP)
		httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "password reset temporarily unavailable, please retry", err)
		return
	}

	// Update password and clear the token + OTP fields so neither the token
	// nor the code can be reused for a second reset (single-use).
	update := bson.M{
		"$set": bson.M{
			"password":               string(hashedPassword),
			"otp_code":               "",
			"otp_verified":           false,
			"otp_expires_at":         time.Time{},
			"reset_token_hash":       "",
			"reset_token_expires_at": time.Time{},
		},
	}

	if err := a.store.UpdateUser(ctx, user.ID, update); err != nil {
		logsafe.Printf("[AUTH] Failed to update user password for user %s: %v", user.ID, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error": "failed to update password",
		})
		return
	}

	a.reRevokeAfterPersist(ctx, "PASSWORD_RESET_REREVOKE_FAILED", user.ID, user.TenantID, clientIP, user.ID)

	logsafe.Printf("[AUTH] Password reset successfully for email=%s user_id=%s", user.Email, user.ID)

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "success",
		"message": "password reset successfully",
	})
}

// GET /auth/user/public-profile?id=<target_id>&requester_id=<token>
// GetPublicProfile returns only non-sensitive, public profile fields (ID and username).
// Note: This endpoint is consciously designed to allow any authenticated user to lookup
// another user's username by ID (acting as a public display name), while strictly
// excluding sensitive user attributes (kyc_status, role, tenant_id, email) to prevent
// information disclosure.
func (a *Auth) GetPublicProfile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{
			"error": "method not allowed, use GET",
		})
		return
	}

	targetID := r.URL.Query().Get("id")
	if targetID == "" {
		targetID = r.URL.Query().Get("user_id")
	}
	if targetID == "" {
		targetID = r.URL.Query().Get("user_token")
	}
	if targetID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "id parameter is required",
		})
		return
	}

	// If targetID is a JWT token alias, resolve to UserID
	if claims, err := a.validateToken(r.Context(), targetID); err == nil && claims.UserID != "" {
		targetID = claims.UserID
	}

	requesterToken := r.Header.Get("Authorization")
	if strings.HasPrefix(requesterToken, "Bearer ") || strings.HasPrefix(requesterToken, "bearer ") {
		requesterToken = strings.TrimSpace(requesterToken[7:])
	}
	if requesterToken == "" {
		requesterToken = r.URL.Query().Get("requester_token")
	}
	if requesterToken == "" {
		requesterToken = r.URL.Query().Get("requester_id")
	}
	if requesterToken == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "requester_id parameter or Authorization header is required",
		})
		return
	}

	// Validate requester token signature
	_, err := a.validateToken(r.Context(), requesterToken)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
		return
	}

	ctx := r.Context()
	user := a.store.GetByID(ctx, targetID)
	if user == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error": "user not found",
		})
		return
	}

	// Return ONLY public, non-sensitive profile information
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"id":       user.ID,
		"username": user.Username,
	})
}

// EmployeeResponse represents an employee item returned by GetEmployees.
type EmployeeResponse struct {
	ID        string           `json:"id"`
	Username  string           `json:"username"`
	Email     string           `json:"email"`
	IsActive  bool             `json:"is_active"`
	KYEStatus models.KYCStatus `json:"kye_status,omitempty"`
	CreatedAt time.Time        `json:"created_at"`
}

// GetEmployees returns all employees registered under the caller's tenant owner account.
//
// GET /auth/employees
func (a *Auth) GetEmployees(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use GET"})
		return
	}

	tokenStr := ""
	authHeader := r.Header.Get("Authorization")
	if strings.HasPrefix(authHeader, "Bearer ") {
		tokenStr = strings.TrimPrefix(authHeader, "Bearer ")
	} else {
		tokenStr = r.URL.Query().Get("owner_token")
	}
	if tokenStr == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authorization token required"})
		return
	}

	claims, err := a.validateToken(r.Context(), tokenStr)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "missing or invalid authorization", err)
		return
	}

	ctx := r.Context()
	owner := a.store.GetByID(ctx, claims.UserID)
	if owner == nil || owner.Role != models.RoleOwner {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied: owner role required"})
		return
	}

	if denied(w, r, a.limiter.Count(owner.ID), "too many requests for this account. Please try again in %.0f seconds.") {
		return
	}

	// Fail closed: a lookup error is an error response, not an empty list
	// (an owner shown "no employees" could not freeze anyone).
	employees, err := a.store.GetEmployeesByOwner(ctx, owner.ID)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to load employees", err)
		return
	}

	res := make([]EmployeeResponse, 0, len(employees))
	for _, emp := range employees {
		if emp == nil {
			continue
		}
		res = append(res, EmployeeResponse{
			ID:        emp.ID,
			Username:  emp.Username,
			Email:     emp.Email,
			IsActive:  emp.IsActive,
			KYEStatus: emp.KYEStatus,
			CreatedAt: emp.CreatedAt,
		})
	}

	writeJSON(w, http.StatusOK, res)
}

// ---------------------------------------------------------------------------
// POST /auth/device-token & DELETE /auth/device-token
// ---------------------------------------------------------------------------

// DeviceToken handles registration, update, and removal of client device tokens.
//
// Accepts:
// POST: { "token": "...", "platform": "android|ios|web", "action": "register|unregister"?, "locale": "ar|en"? }
//
// locale (PUSH-L10N) is the app language on that device, stored per token
// (one user can have an Arabic phone and an English tablet). Absent means a
// legacy app: the token keeps no locale and pushes keep the English text.
// DELETE: { "token": "..." } or ?token=...
func (a *Auth) DeviceToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{
			"error": "use POST or DELETE",
		})
		return
	}

	claims, err := a.authenticateUser(r)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "missing or invalid authorization", err)
		return
	}

	ctx := r.Context()

	if r.Method == http.MethodDelete {
		var req models.DeviceTokenRequest
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&req)
		}
		if req.Token == "" {
			req.Token = r.URL.Query().Get("token")
		}

		if err := a.store.RemoveDeviceToken(ctx, claims.UserID, req.Token); err != nil {
			httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to unregister device token", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{
			"message": "device token unregistered successfully",
		})
		return
	}

	// POST method
	var req models.DeviceTokenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "invalid request body",
		})
		return
	}

	// Platform whitelist: only known client platforms may be recorded.
	// (Empty keeps the store's legacy "android" default.)
	switch req.Platform {
	case "", "android", "ios", "web":
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "invalid platform: must be one of android, ios, web",
		})
		return
	}

	if req.Action == "unregister" || req.Token == "" {
		if err := a.store.RemoveDeviceToken(ctx, claims.UserID, req.Token); err != nil {
			httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to unregister device token", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{
			"message": "device token unregistered successfully",
		})
		return
	}

	locale, ok := models.NormalizeDeviceLocale(req.Locale)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "invalid locale: must be one of ar, en",
		})
		return
	}

	// Upsert token
	if err := a.store.UpsertDeviceToken(ctx, claims.UserID, req.Token, req.Platform, locale); err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to register device token", err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{
		"message": "device token registered successfully",
	})
}

// ---------------------------------------------------------------------------
// POST /auth/email-change/request
// ---------------------------------------------------------------------------

// RequestEmailChange accepts a new email address, validates its format and availability,
// and sends an OTP verification code to the new email address.
func (a *Auth) RequestEmailChange(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{
			"error": "method not allowed, use POST",
		})
		return
	}

	claims, err := a.authenticateUser(r)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "missing or invalid authorization", err)
		return
	}

	ctx := r.Context()
	user := a.store.GetByID(ctx, claims.UserID)
	if user == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "user not found",
		})
		return
	}

	var req models.EmailChangeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}

	newEmail := strings.ToLower(strings.TrimSpace(req.NewEmail))
	if newEmail == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "new_email is required",
		})
		return
	}

	if !isValidEmail(newEmail) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "invalid email format",
		})
		return
	}

	if strings.EqualFold(user.Email, newEmail) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "new_email must be different from current email",
		})
		return
	}

	clientIP := a.getClientIP(r)

	// Rate limiting checks
	if denied(w, r, a.limiter.Check(clientIP), "too many attempts from this IP. Please try again in %.0f seconds.") {
		return
	}

	if denied(w, r, a.limiter.Check(user.ID), "too many attempts for this user. Please try again in %.0f seconds.") {
		return
	}

	// The address is how an account is recovered, so a session alone (a stolen
	// token) must not be enough to move it: the password is asked again, as
	// for switching two-factor sign-in off. Checked before the lookup below,
	// which tells whether an address is registered.
	if req.Password == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "current password is required to change the email address",
		})
		return
	}
	hash := []byte(user.Password)
	if len(hash) == 0 {
		hash = dummyBcryptHash // same cost as a real check; refused below
	}
	if err := bcrypt.CompareHashAndPassword(hash, []byte(req.Password)); err != nil || user.Password == "" {
		a.limiter.RecordFailure(clientIP)
		a.limiter.RecordFailure(user.ID)
		a.ship(ctx, "EMAIL_CHANGE_WRONG_PASSWORD", "auth-service", user.ID, user.TenantID, "email change refused: wrong password", clientIP)
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "invalid password",
		})
		return
	}

	// Check if new_email is already registered to another account
	existing := a.store.GetByEmail(ctx, newEmail)
	if existing != nil && existing.ID != user.ID {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "email is already registered to another account",
		})
		return
	}

	otpCode, err := generate6DigitOTP()
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to generate OTP", err)
		return
	}

	pending := &models.PendingEmailChange{
		UserID:   user.ID,
		OldEmail: user.Email,
		NewEmail: newEmail,
	}

	if err := a.store.SetPendingEmailChange(ctx, user.ID, pending, otpCode); err != nil {
		logsafe.Printf("[AUTH] Failed to store pending email change for %s: %v", user.ID, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error": "failed to initiate email change request",
		})
		return
	}

	if err := a.dispatcher.Dispatch(newEmail, otpCode); err != nil {
		logsafe.Printf("[AUTH] Email change OTP dispatch error for %s via %s: %v", newEmail, a.dispatcher.Name(), err)
	}

	// Tell the current address while its owner can still stop the change.
	a.notifyEmailChange(ctx, user, newEmail, otp.EmailChangeRequested, clientIP)

	resp := map[string]any{
		"status":  "success",
		"message": "Verification OTP sent to new email address.",
	}

	if a.isLocal {
		logsafe.Printf("[AUTH] Email change OTP generated: new_email=%s code=%s dispatcher=%s",
			newEmail, otpCode, a.dispatcher.Name())
		resp["dev_otp"] = otpCode
	} else {
		logsafe.Printf("[AUTH] Email change OTP generated: new_email=%s dispatcher=%s",
			newEmail, a.dispatcher.Name())
	}

	writeJSON(w, http.StatusOK, resp)
}

// ---------------------------------------------------------------------------
// POST /auth/email-change/confirm
// ---------------------------------------------------------------------------

// ConfirmEmailChange verifies the OTP sent to the new email address, updates the user's
// email address in MongoDB, deletes the pending change record, and returns an updated user
// object and fresh JWT token. Every session that existed before the change is revoked
// (SEC-07c); only the returned token is valid afterwards.
func (a *Auth) ConfirmEmailChange(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{
			"error": "method not allowed, use POST",
		})
		return
	}

	claims, err := a.authenticateUser(r)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "missing or invalid authorization", err)
		return
	}

	ctx := r.Context()
	user := a.store.GetByID(ctx, claims.UserID)
	if user == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "user not found",
		})
		return
	}

	var req models.EmailChangeConfirmRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}

	if strings.TrimSpace(req.OTP) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "otp is required",
		})
		return
	}

	clientIP := a.getClientIP(r)

	// Rate limiting checks
	if denied(w, r, a.limiter.Check(clientIP), "too many attempts from this IP. Please try again in %.0f seconds.") {
		return
	}

	if denied(w, r, a.limiter.Check(user.ID), "too many attempts for this user. Please try again in %.0f seconds.") {
		return
	}

	pending, err := a.store.GetAndConsumePendingEmailChange(ctx, user.ID, req.OTP)
	if err != nil {
		a.limiter.RecordFailure(clientIP)
		a.limiter.RecordFailure(user.ID)
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error": "invalid or expired OTP code",
		})
		return
	}

	// Re-verify that new_email has not been registered in the interim
	existing := a.store.GetByEmail(ctx, pending.NewEmail)
	if existing != nil && existing.ID != user.ID {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "email is already registered to another account",
		})
		return
	}

	a.limiter.Reset(clientIP)
	a.limiter.Reset(user.ID)

	// SEC-07c: an email change is an account-recovery action (e.g. the owner
	// taking an account back), so every existing session is revoked BEFORE
	// the new email is persisted, same pattern as SEC-07b. If revocation
	// fails the change fails closed: the email is NOT changed and the pending
	// change (already consumed above) is put back best effort, so the holder
	// can retry the same code once Redis is back.
	if err := a.revokeAll(r.Context(), user.ID); err != nil {
		detail := "email change aborted: session revocation failed, email unchanged"
		if restoreErr := a.store.SetPendingEmailChange(ctx, user.ID, pending, req.OTP); restoreErr != nil {
			detail += "; pending change could not be restored, user must request a new code"
		}
		a.ship(ctx, "EMAIL_CHANGE_REVOKE_FAILED", "auth-service", user.ID, user.TenantID, detail, clientIP)
		httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "email change temporarily unavailable, please retry", err)
		return
	}

	if err := a.store.UpdateEmail(ctx, user.ID, pending.NewEmail); err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to update email address", err)
		return
	}

	a.reRevokeAfterPersist(ctx, "EMAIL_CHANGE_REREVOKE_FAILED", user.ID, user.TenantID, clientIP, user.ID)
	a.notifyEmailChange(ctx, user, pending.NewEmail, otp.EmailChangeDone, clientIP)

	// The fresh token below must outlive the revocations above. ValidateToken
	// rejects iat <= the stored revocation second (SEC-07 `<=` rule), and
	// both revocations stamped a second no later than now, so mint the token
	// only once the wall clock has moved past that second. This costs at
	// most one second of latency on an infrequent action; minting with an
	// explicit later iat would need a jwtutil change (shared/infra).
	if err := waitForNextSecond(ctx, time.Now()); err != nil {
		httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "email updated, please sign in again", err)
		return
	}

	updatedUser := a.store.GetByID(ctx, user.ID)
	amr := claims.AMR
	if len(amr) == 0 {
		amr = []string{"pwd", "otp"}
	} else {
		hasOtp := false
		for _, m := range amr {
			if m == "otp" {
				hasOtp = true
				break
			}
		}
		if !hasOtp {
			amr = append(amr, "otp")
		}
	}
	token, err := a.generateToken(updatedUser.ID, string(updatedUser.Role), updatedUser.TenantID, updatedUser.Email, amr)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to generate updated token", err)
		return
	}

	logsafe.Printf("[AUTH] Email successfully changed for user_id=%s from=%s to=%s", user.ID, pending.OldEmail, pending.NewEmail)

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "success",
		"message": "Email updated successfully",
		"token":   token,
		"user":    updatedUser,
	})
}

// notifyEmailChange tells the address user had before the change that it is
// about to change or has changed. The change goes on when the notice cannot be
// sent (the mail provider being down must not lock an address in place), but
// the failure is a security event.
func (a *Auth) notifyEmailChange(ctx context.Context, user *models.User, newEmail string, stage otp.EmailChangeStage, clientIP string) {
	n, ok := a.dispatcher.(otp.EmailChangeNotifier)
	if !ok {
		return
	}
	if err := n.NotifyEmailChange(user.Email, newEmail, stage); err != nil {
		logsafe.Printf("[AUTH] Email change notice for user_id=%s via %s failed: %v", user.ID, a.dispatcher.Name(), err)
		a.ship(ctx, "EMAIL_CHANGE_NOTICE_FAILED", "auth-service", user.ID, user.TenantID, "the previous address was not told about the email change", clientIP)
	}
}

// GetInternalOverviewStats returns overview statistics for admin console aggregation.
// GET /auth/internal/overview-stats
func (a *Auth) GetInternalOverviewStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	if !a.requireInternal(w, r) {
		return
	}

	pendingKYC, newToday, new7d, suspended, err := a.store.GetOverviewStats(r.Context())
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to get overview stats", err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]int64{
		"pending_kyb_kye":    pendingKYC,
		"new_accounts_today": newToday,
		"new_accounts_7d":    new7d,
		"suspended_accounts": suspended,
	})
}

// GetUserByPhone looks up a user by phone number for internal service calls.
// GET /auth/internal/user-by-phone?phone=...
func (a *Auth) GetUserByPhone(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	if !a.requireInternal(w, r) {
		return
	}

	phone := strings.TrimSpace(r.URL.Query().Get("phone"))
	if phone == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing phone parameter"})
		return
	}

	user, err := a.store.GetUserByPhone(r.Context(), phone)
	if err == nil && user == nil && !strings.HasPrefix(phone, "+") {
		user, err = a.store.GetUserByPhone(r.Context(), "+"+phone)
	}
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to query user by phone", err)
		return
	}
	if user == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"id":       user.ID,
		"username": user.Username,
		"email":    user.Email,
		"phone":    user.Phone,
		"role":     user.Role,
	})
}

// AudienceLookupRequest holds filters for internal audience resolution.
type AudienceLookupRequest struct {
	Kind     string `json:"kind"` // "user", "role", "tenant", "everyone"
	UserID   string `json:"user_id,omitempty"`
	Email    string `json:"email,omitempty"`
	Phone    string `json:"phone,omitempty"`
	Role     string `json:"role,omitempty"` // "customers", "owners", "couriers"
	TenantID string `json:"tenant_id,omitempty"`
	Page     int    `json:"page"`
	Limit    int    `json:"limit"`
}

// AudienceLookup resolves active user IDs matching audience criteria for admin notification broadcasts.
// POST /auth/internal/audience-lookup
func (a *Auth) AudienceLookup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	if !a.requireInternal(w, r) {
		return
	}

	var req AudienceLookupRequest
	if r.Method == http.MethodPost && r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
			return
		}
	}
	if req.Kind == "" {
		req.Kind = r.URL.Query().Get("kind")
	}
	if req.UserID == "" {
		req.UserID = r.URL.Query().Get("user_id")
	}
	if req.Email == "" {
		req.Email = r.URL.Query().Get("email")
	}
	if req.Phone == "" {
		req.Phone = r.URL.Query().Get("phone")
	}
	if req.Role == "" {
		req.Role = r.URL.Query().Get("role")
	}
	if req.TenantID == "" {
		req.TenantID = r.URL.Query().Get("tenant_id")
	}
	if req.Page <= 0 {
		if pStr := r.URL.Query().Get("page"); pStr != "" {
			if p, err := strconv.Atoi(pStr); err == nil && p > 0 {
				req.Page = p
			}
		}
	}
	if req.Limit <= 0 {
		if lStr := r.URL.Query().Get("limit"); lStr != "" {
			if l, err := strconv.Atoi(lStr); err == nil && l > 0 {
				req.Limit = l
			}
		}
	}

	if req.Kind == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "kind is required (user, role, tenant, everyone)"})
		return
	}

	userIDs, total, err := a.store.AudienceLookup(r.Context(), req.Kind, req.UserID, req.Email, req.Phone, req.Role, req.TenantID, req.Page, req.Limit)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to query audience", err)
		return
	}

	if userIDs == nil {
		userIDs = []string{}
	}

	page := req.Page
	if page < 1 {
		page = 1
	}
	limit := req.Limit
	if limit < 1 {
		limit = 500
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"user_ids": userIDs,
		"total":    total,
		"page":     page,
		"limit":    limit,
	})
}
