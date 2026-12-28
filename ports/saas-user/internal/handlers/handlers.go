// Package handlers implements HTTP handlers for the user-service.
package handlers

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/logsafe"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/kv"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/kit/svcclient"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/config"
	storage "github.com/omarmaarouf18/weft/ports/saas-user/internal/docstorage"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/models"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/store"
	"os"
)

var ErrServiceUnavailable = errors.New("service_unavailable")

// ErrUpgradeRequired is returned when a tenant's subscription tier is insufficient for a gated feature.
var ErrUpgradeRequired = errors.New("upgrade_required")

// MinLocationUpdateInterval defines the minimum wait time between consecutive location updates per job.
const MinLocationUpdateInterval = 3 * time.Second

// MaxReasonableSpeedKmh defines the maximum plausible speed for location updates in km/h.
const MaxReasonableSpeedKmh = 150.0

// Outcomes of reserveLocation.
const (
	locationReserved = 0
	locationInFlight = 1 // another update of the same job or employee is in progress
	locationTooSoon  = 2 // the last accepted update is younger than MinLocationUpdateInterval
)

// locationInFlightTTL is how long an unreleased reservation blocks a job.
const locationInFlightTTL = 15 * time.Second

// locationLastTTL is how long the time of the last accepted update is kept.
const locationLastTTL = 300 * time.Second

var locationInFlightPolicy = ratelimit.Policy{Limit: 1, Window: locationInFlightTTL, Lockout: locationInFlightTTL}

// reserveLocation claims the update slot of id (a job id, or "emp:"+employee
// id). The in-flight reservation is a one-event rate-limit window, so two
// concurrent callers cannot both get it; the time of the last accepted update
// is read after the reservation, and a too-early update releases it again.
// It returns the outcome and the last update time in milliseconds (0 when
// there is none). An error means the answer is unknown: the caller must
// refuse the update (fail closed).
func (u *UserService) reserveLocation(ctx context.Context, id string, nowMs int64) (code int, lastMs int64, err error) {
	if u.limits == nil || u.kv == nil {
		return 0, 0, errors.New("location throttle has no store")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	res, err := u.limits.Allow(ctx, "loc:inflight:"+id, locationInFlightPolicy)
	if err != nil {
		return 0, 0, err
	}
	if res.Locked {
		return locationInFlight, 0, nil
	}
	raw, found, err := u.kv.Get(ctx, "loc:lastupdate:"+id)
	if err != nil {
		_ = u.limits.Reset(ctx, "loc:inflight:"+id)
		return 0, 0, err
	}
	if found {
		lastMs, _ = strconv.ParseInt(string(raw), 10, 64)
		if lastMs > 0 && nowMs-lastMs < MinLocationUpdateInterval.Milliseconds() {
			_ = u.limits.Reset(ctx, "loc:inflight:"+id)
			return locationTooSoon, lastMs, nil
		}
	}
	return locationReserved, lastMs, nil
}

// commitLocation records the time of an accepted update, then releases the
// reservation. In that order: released first, another update could reserve and
// read the previous time before this one is stored, and pass the minimum
// interval. Best effort: the bookkeeping must not outlive the request.
func (u *UserService) commitLocation(id string, nowMs int64) {
	if u.limits == nil || u.kv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = u.kv.Set(ctx, "loc:lastupdate:"+id, []byte(strconv.FormatInt(nowMs, 10)), locationLastTTL)
	_ = u.limits.Reset(ctx, "loc:inflight:"+id)
}

// releaseLocation drops the reservation of id after a refused update.
func (u *UserService) releaseLocation(id string) {
	if u.limits == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = u.limits.Reset(ctx, "loc:inflight:"+id)
}

// clearLocationThrottleState forgets everything known about id's updates.
func (u *UserService) clearLocationThrottleState(id string) {
	if u.limits == nil || u.kv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = u.limits.Reset(ctx, "loc:inflight:"+id)
	_ = u.kv.Delete(ctx, "loc:lastupdate:"+id)
}

// UserService holds dependencies for the user-service handlers.
type UserService struct {
	store                      *store.MongoDB
	authServiceURL             string
	chatServiceURL             string
	notificationServiceURL     string
	limiter                    *ratelimit.RateLimiter
	trackLimiter               *ratelimit.RateLimiter
	proposePriceLimiter        *ratelimit.RateLimiter
	respondPriceLimiter        *ratelimit.RateLimiter
	cancelJobLimiter           *ratelimit.RateLimiter
	requestCancellationLimiter *ratelimit.RateLimiter
	respondCancellationLimiter *ratelimit.RateLimiter
	rateJobLimiter             *ratelimit.RateLimiter
	depositLimiter             *ratelimit.RateLimiter
	ticketLimiter              *ratelimit.RateLimiter
	ownerJobsLimiter           *ratelimit.RateLimiter
	customerJobsLimiter        *ratelimit.RateLimiter
	ledgerLimiter              *ratelimit.RateLimiter
	ledgerIPLimiter            *ratelimit.RateLimiter
	ratingsLimiter             *ratelimit.RateLimiter
	reconciliationLimiter      *ratelimit.RateLimiter
	completeJobLimiter         *ratelimit.RateLimiter
	resolveReconLimiter        *ratelimit.RateLimiter
	payoutLimiter              *ratelimit.RateLimiter
	subscriptionLimiter        *ratelimit.RateLimiter
	acceptOfferLimiter         *ratelimit.RateLimiter
	declineOfferLimiter        *ratelimit.RateLimiter
	availableEmployeesLimiter  *ratelimit.RateLimiter
	stopCascadeSweeper         chan struct{}

	// Platform services of the kit.
	kv     kv.Store
	limits ratelimit.Store
	tokens *jwt.Manager
	audit  *httpx.Auditor
	log    *slog.Logger

	// Identity of callers: verified mTLS certificate names (ADR 0007).
	gatewayIdentity string
	internalCallers []string
	reviewerCallers []string

	// Peers. legacyToken is sent as X-Internal-Token to peers that are still
	// the original services (migration shim, empty by default).
	authClient         *peerClient
	chatClient         *peerClient
	notificationClient *peerClient

	appEnv                 string
	allowTestPaymentBypass bool
	digitalPaymentsEnabled bool
	storage                storage.Storage
	geo                    *geoState
	// Test hook to block UpdateJobLocation database write for deterministic testing
	updateJobLocationBeforeWriteHook func(ctx context.Context)
	// Test hook to force RollbackEscrow to fail for deterministic testing
	rollbackEscrowHook func(ctx context.Context, tenantID string, amount float64) error
	// Test hook to simulate concurrent job status change before UpdateJobAgreedPrice
	updateJobAgreedPriceBeforeWriteHook func(ctx context.Context)
	// Test hook to simulate generic requireTier error for deterministic testing
	requireTierHook func(ctx context.Context, tenantID string, min models.PlanTier) error
	// Test hook to pause before AcceptJobOffer commit for race condition testing
	acceptJobOfferBeforeCommitHook func(ctx context.Context, jobID string)
}

// Deps is everything NewUserService needs.
type Deps struct {
	Store  *store.MongoDB
	Config *config.Config

	KV     kv.Store
	Limits ratelimit.Store
	Tokens *jwt.Manager
	Audit  *httpx.Auditor
	Log    *slog.Logger

	// GatewayIdentity is the certificate name of the api-gateway: the only
	// caller believed about a client address.
	GatewayIdentity string
	// InternalCallers are the certificate names allowed on the internal
	// routes; ReviewerCallers the ones allowed to relay reviewer requests.
	InternalCallers []string
	ReviewerCallers []string

	// Peers; a nil client answers "service unavailable".
	Auth, Chat, Notification *svcclient.Client
	// LegacyInternalToken is sent as X-Internal-Token to the peers.
	LegacyInternalToken string

	// Storage overrides the photo store (tests); nil builds the encrypted
	// local store from Config.
	Storage storage.Storage
}

// NewUserService creates a new UserService handler group.
func NewUserService(d Deps) *UserService {
	cfg := d.Config
	if cfg == nil {
		cfg = &config.Config{}
	}
	logger := d.Log
	if logger == nil {
		logger = slog.Default()
	}

	newHandlerLimiter := func(limit int, name string) *ratelimit.RateLimiter {
		return ratelimit.NewRateLimiter(d.Limits, limit, 1*time.Minute, name)
	}

	u := &UserService{
		store:                  d.Store,
		authServiceURL:         cfg.AuthServiceURL,
		chatServiceURL:         cfg.ChatServiceURL,
		notificationServiceURL: cfg.NotificationServiceURL,
		// Per-action isolated rate limiters (ADR-0016):
		// - user:track (20/min): Customers and employees tracking or booking jobs; high interactive frequency.
		// - user:propose_price (20/min): Active price negotiation interactions during quote negotiation.
		// - user:respond_price (20/min): Acceptance/counter-proposals during price negotiations.
		// - user:cancel_job (10/min): Sensitive state transition; 10/min prevents abuse while accommodating real retries.
		// - user:rate_job (10/min): Job completion rating submissions; 10/min prevents rating spam.
		// - user:deposit (10/min): Financial deposit attempts; 10/min provides strict financial abuse protection.
		// - user:ticket (10/min): Support/complaint ticket creation budget reservation.
		limiter:                    newHandlerLimiter(20, "user:track"),
		trackLimiter:               newHandlerLimiter(20, "user:track"),
		proposePriceLimiter:        newHandlerLimiter(20, "user:propose_price"),
		respondPriceLimiter:        newHandlerLimiter(20, "user:respond_price"),
		cancelJobLimiter:           newHandlerLimiter(10, "user:cancel_job"),
		requestCancellationLimiter: newHandlerLimiter(10, "user:request_cancellation"),
		respondCancellationLimiter: newHandlerLimiter(10, "user:respond_cancellation"),
		rateJobLimiter:             newHandlerLimiter(10, "user:rate_job"),
		depositLimiter:             newHandlerLimiter(10, "user:deposit"),
		ticketLimiter:              newHandlerLimiter(10, "user:ticket"),
		ownerJobsLimiter:           newHandlerLimiter(60, "user:owner_jobs"),
		customerJobsLimiter:        newHandlerLimiter(60, "user:customer_jobs"),
		ledgerLimiter:              newHandlerLimiter(60, "user:ledger"),
		ledgerIPLimiter:            newHandlerLimiter(60, "user:ledger_ip"),
		ratingsLimiter:             newHandlerLimiter(30, "user:ratings"),
		reconciliationLimiter:      newHandlerLimiter(30, "user:reconciliation"),
		completeJobLimiter:         newHandlerLimiter(30, "user:complete_job"),
		resolveReconLimiter:        newHandlerLimiter(30, "user:reconciliation_resolve"),
		payoutLimiter:              newHandlerLimiter(30, "user:payout"),
		subscriptionLimiter:        newHandlerLimiter(30, "user:subscription"),
		acceptOfferLimiter:         newHandlerLimiter(30, "user:accept_offer"),
		declineOfferLimiter:        newHandlerLimiter(30, "user:decline_offer"),
		availableEmployeesLimiter:  newHandlerLimiter(60, "user:available_employees"),
		stopCascadeSweeper:         make(chan struct{}),
		kv:                         d.KV,
		limits:                     d.Limits,
		tokens:                     d.Tokens,
		audit:                      d.Audit,
		log:                        logger,
		gatewayIdentity:            d.GatewayIdentity,
		internalCallers:            d.InternalCallers,
		reviewerCallers:            d.ReviewerCallers,
		authClient:                 newPeerClient(d.Auth, d.LegacyInternalToken),
		chatClient:                 newPeerClient(d.Chat, d.LegacyInternalToken),
		notificationClient:         newPeerClient(d.Notification, d.LegacyInternalToken),
		appEnv:                     cfg.AppEnv,
		allowTestPaymentBypass:     cfg.AllowTestPaymentBypass,
		digitalPaymentsEnabled:     cfg.DigitalPaymentsEnabled,
		geo:                        newGeoState(cfg, d.Limits),
	}

	encKeyErr := config.ValidateDocumentEncryptionKey(cfg.DocumentEncryptionKey)
	switch {
	case d.Storage != nil:
		u.storage = d.Storage
	case encKeyErr != nil:
		// Fail closed: never store a service photo unencrypted or under a
		// throwaway key that is gone after a restart. u.storage stays nil,
		// so photo upload/read answer 503 photo_storage_unavailable.
		logsafe.Printf("[USER] Service photo storage disabled: %v", encKeyErr)
	default:
		storageBaseDir := cfg.StorageBaseDir
		if storageBaseDir == "" {
			tmp, err := os.MkdirTemp("", "user_photos_*")
			if err == nil {
				storageBaseDir = tmp
			} else {
				storageBaseDir = "./data/service_photos"
			}
		}
		baseURL := cfg.StorageBaseURL
		if baseURL == "" {
			baseURL = "/api/v1"
		}
		secret := cfg.PhotoSigningSecret
		if secret == "" {
			secret = "default-test-secret"
		}
		appEnv := cfg.AppEnv
		if appEnv == "" {
			appEnv = "test"
		}
		userStorage, err := storage.NewLocalStorageWithPath(storageBaseDir, baseURL, "/users/services/photo", secret, cfg.DocumentEncryptionKey, appEnv)
		if err != nil {
			logsafe.Printf("[USER] Primary storage initialization failed (%s): %v; attempting temp dir fallback", storageBaseDir, err)
			tmp, tmpErr := os.MkdirTemp("", "user_photos_*")
			if tmpErr == nil {
				userStorage, err = storage.NewLocalStorageWithPath(tmp, baseURL, "/users/services/photo", secret, cfg.DocumentEncryptionKey, appEnv)
			}
		}
		if err == nil {
			u.storage = userStorage
		} else {
			logsafe.Printf("[USER] Failed to initialize storage: %v", err)
		}
	}

	go u.startCascadeSweeper()
	return u
}

// SetStorage overrides the storage instance for testing.
func (u *UserService) SetStorage(stor storage.Storage) {
	u.storage = stor
}

// Close stops background workers such as the cascade sweeper.
func (u *UserService) Close() {
	if u.stopCascadeSweeper != nil {
		select {
		case <-u.stopCascadeSweeper:
		default:
			close(u.stopCascadeSweeper)
		}
	}
}

// Router is what RegisterRoutes mounts the endpoints on: a *http.ServeMux, or
// the kit's service.
type Router interface {
	Handle(pattern string, h http.Handler)
}

// RegisterRoutes mounts all user-service endpoints on the given router.
func (u *UserService) RegisterRoutes(mux Router) {
	handle := func(pattern string, f http.HandlerFunc) { mux.Handle(pattern, f) }
	handle("/users/services/photo/upload", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			u.UploadServicePhoto(w, r)
		} else {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})
	handle("/users/services/photo", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			u.GetServicePhoto(w, r)
		case http.MethodPost:
			u.UploadServicePhoto(w, r)
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})
	handle("/users/services/", func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/users/services/")
		parts := strings.Split(path, "/")
		if len(parts) >= 2 && (parts[1] == "photo" || parts[1] == "photo/upload") {
			switch r.Method {
			case http.MethodGet:
				u.GetServicePhoto(w, r)
			case http.MethodPost:
				u.UploadServicePhoto(w, r)
			default:
				writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			}
			return
		}
		if len(parts) == 1 && parts[0] != "" && parts[0] != "photo" && parts[0] != "update" {
			if r.Method == http.MethodGet {
				svc := u.store.GetServiceByID(r.Context(), parts[0])
				if svc == nil || svc.OwnerClosed {
					writeJSON(w, http.StatusNotFound, map[string]string{"error": "service not found"})
					return
				}
				if isLocalPath(svc.PhotoURL) {
					svc.PhotoURL = ""
				}
				writeJSON(w, http.StatusOK, map[string]any{
					"count":    1,
					"service":  svc,
					"services": []*models.Service{svc},
				})
				return
			}
		}
		http.NotFound(w, r)
	})
	handle("/users/services", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			u.ListServices(w, r)
		case http.MethodPost:
			u.CreateService(w, r)
		case http.MethodPut, http.MethodPatch:
			u.UpdateService(w, r)
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})
	handle("/users/services/update", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch:
			u.UpdateService(w, r)
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		}
	})
	handle("/users/jobs/track", u.TrackJob)
	handle("/users/jobs/quote", u.QuoteJob)
	handle("/users/jobs/get", u.GetJob)
	handle("/users/jobs/owner", u.GetOwnerJobs)
	handle("/users/jobs/mine", u.GetCustomerJobs)
	handle("/users/jobs/complete", u.CompleteJob)
	handle("/users/jobs/pickup", u.PickupJob)
	handle("/users/jobs/cancel", u.CancelJob)
	handle("/users/jobs/request-cancellation", u.RequestCancellation)
	handle("/users/jobs/respond-cancellation", u.RespondCancellation)
	handle("/users/jobs/propose-price", u.ProposePrice)
	handle("/users/jobs/respond-price", u.RespondPrice)
	handle("/users/employee/jobs/{id}/accept", u.AcceptJobOffer)
	handle("/users/employee/jobs/{id}/decline", u.DeclineJobOffer)
	handle("/users/employee/jobs/accept", u.AcceptJobOffer)
	handle("/users/employee/jobs/decline", u.DeclineJobOffer)
	handle("/users/wallet", u.GetWallet)
	handle("/users/wallet/deposit", u.WalletDeposit)
	handle("/users/wallet/payout/request", u.RequestPayout)
	handle("/users/wallet/payout/requests", u.GetPayoutRequests)
	handle("/users/ledger", u.GetLedger)
	handle("/users/platform/config", u.GetPlatformConfig)
	handle("/users/subscription", u.Subscription)
	handle("/users/subscription/internal", u.InternalSubscriptionCheck)
	handle("/users/internal/account/close", u.CloseAccount)
	handle("/users/internal/account/erase", u.EraseAccount)
	handle("/users/jobs/rate", u.RateJob)
	handle("/users/ratings", u.GetRatings)
	handle("/users/jobs/location/update", u.UpdateJobLocation)
	handle("/users/employee/location", u.UpdateEmployeeLocation)
	handle("/users/employees/available", u.GetAvailableEmployees)
	handle("/users/jobs/reconciliation-queue", u.GetReconciliationQueue)
	handle("/users/jobs/reconciliation-resolve", u.ResolveReconciliation)
	handle("/users/admin/reconciliation/queue", u.AdminGetReconciliationQueue)
	handle("/admin/reconciliation/queue", u.AdminGetReconciliationQueue)
	handle("/users/admin/reconciliation/resolve", u.AdminResolveReconciliation)
	handle("/admin/reconciliation/resolve", u.AdminResolveReconciliation)
	handle("/users/admin/subscriptions", u.AdminListSubscriptions)
	handle("/admin/subscriptions", u.AdminListSubscriptions)
	handle("/users/admin/subscriptions/queue", u.AdminSubscriptionQueue)
	handle("/admin/subscriptions/queue", u.AdminSubscriptionQueue)
	handle("/users/admin/subscriptions/activate", u.AdminActivateSubscription)
	handle("/admin/subscriptions/activate", u.AdminActivateSubscription)
	handle("/users/admin/subscriptions/revoke", u.AdminRevokeSubscription)
	handle("/admin/subscriptions/revoke", u.AdminRevokeSubscription)
	handle("/users/admin/payouts", u.AdminListPayouts)
	handle("/admin/payouts", u.AdminListPayouts)
	handle("/users/admin/payouts/reject", u.AdminRejectPayoutRequest)
	handle("/admin/payouts/reject", u.AdminRejectPayoutRequest)
	handle("/users/admin/overview", u.AdminOverview)
	handle("/admin/overview", u.AdminOverview)
	handle("/users/internal/admin-audit", u.InternalListAdminAudit)
	handle("/users/admin/jobs", u.AdminListJobs)
	handle("/admin/jobs", u.AdminListJobs)
	handle("/users/admin/jobs/{id}", u.AdminJobDetail)
	handle("/admin/jobs/{id}", u.AdminJobDetail)
	handle("/users/admin/jobs/cancel", u.AdminCancelJob)
	handle("/admin/jobs/cancel", u.AdminCancelJob)
	handle("/users/admin/jobs/{id}/cancel", u.AdminCancelJob)
	handle("/admin/jobs/{id}/cancel", u.AdminCancelJob)
	handle("/users/admin/jobs/complete-stuck-cod", u.AdminCompleteStuckCODJob)
	handle("/admin/jobs/complete-stuck-cod", u.AdminCompleteStuckCODJob)
	handle("/users/admin/jobs/{id}/complete-stuck-cod", u.AdminCompleteStuckCODJob)
	handle("/admin/jobs/{id}/complete-stuck-cod", u.AdminCompleteStuckCODJob)
	handle("/users/admin/services", u.AdminListServices)
	handle("/admin/services", u.AdminListServices)
	handle("/users/admin/services/hide", u.AdminHideService)
	handle("/admin/services/hide", u.AdminHideService)
	handle("/users/admin/services/{id}/hide", u.AdminHideService)
	handle("/admin/services/{id}/hide", u.AdminHideService)
	handle("/users/admin/services/unhide", u.AdminUnhideService)
	handle("/admin/services/unhide", u.AdminUnhideService)
	handle("/users/admin/services/{id}/unhide", u.AdminUnhideService)
	handle("/admin/services/{id}/unhide", u.AdminUnhideService)
	handle("/users/admin/services/photo/remove", u.AdminRemoveServicePhoto)
	handle("/admin/services/photo/remove", u.AdminRemoveServicePhoto)
	handle("/users/admin/services/{id}/photo/remove", u.AdminRemoveServicePhoto)
	handle("/admin/services/{id}/photo/remove", u.AdminRemoveServicePhoto)
	handle("/users/geo/autocomplete", u.GeoAutocomplete)
	handle("/users/geo/place", u.GeoPlace)
	handle("/users/geo/reverse", u.GeoReverse)
}

// ---------------------------------------------------------------------------
// Shared Package-Level Helpers
// ---------------------------------------------------------------------------

func jobSlot(userID, key string) string { return "idempotency:job:" + userID + ":" + key }

// saveIdempotencyKey records the completed job ID for a per-user idempotency
// key. Idempotency bookkeeping is deliberately NOT tied to the inbound request
// context: a client disconnect between job creation and key-set previously
// cancelled the write, dropping the key and causing client retries to
// double-book funded jobs.
func (u *UserService) saveIdempotencyKey(userID, key, jobID string) {
	if key == "" {
		return
	}
	if err := u.save(jobSlot(userID, key), jobID); err != nil {
		u.logf("[ERROR] failed to store idempotency key %s: %v", key, err)
	}
}

// reserveIdempotencyKey atomically claims the per-user idempotency slot,
// closing the concurrent-duplicate race where two requests could both miss
// the replay check and both create funded jobs. It returns:
//   - replayJobID != "" : a completed request already exists under this key,
//     so serve its job as an idempotent replay.
//   - conflict == true  : another identical request holds a pending
//     reservation: reject with 409 instead of double-booking.
func (u *UserService) reserveIdempotencyKey(userID, key string) (replayJobID string, conflict bool) {
	if key == "" {
		return "", false
	}
	return u.reserve(jobSlot(userID, key))
}

// releaseIdempotencyReservation drops a pending reservation after a failure
// path that did NOT persist a job, so legitimate client retries are not
// blocked by a stale pending marker. Safe to call when no reservation exists.
func (u *UserService) releaseIdempotencyReservation(userID, key string) {
	if key == "" {
		return
	}
	u.release(jobSlot(userID, key))
}

// ---------------------------------------------------------------------------
// Payout idempotency (mirrors the TrackJob reservation pattern; QA audit Q1)
// ---------------------------------------------------------------------------

// reservePayoutIdempotencyKey atomically claims the per-owner payout
// idempotency slot via SET NX. Returns:
//   - replayID != "": an identical logical request already completed under
//     this key — serve its stored payout request instead of double-deducting.
//   - conflict == true: another identical request holds a pending
//     reservation — reject with 409.
//
// Redis unavailability degrades to non-idempotent operation (logged),
// matching TrackJob's availability behaviour.
// errCodePaymentMethodUnavailable is the stable error code returned when a
// request needs a non-COD payment method while digital payments are off.
const errCodePaymentMethodUnavailable = "payment_method_unavailable"

// digitalPaymentsAvailable reports whether non-COD payment methods (wallet
// bookings, payouts) are accepted: DIGITAL_PAYMENTS_ENABLED=true, or the
// local/test payment bypass (which config refuses in production).
func (u *UserService) digitalPaymentsAvailable() bool {
	return u.digitalPaymentsEnabled || (u.allowTestPaymentBypass && (u.appEnv == "test" || u.appEnv == "local"))
}

// writePaymentMethodUnavailable answers 400 payment_method_unavailable.
func writePaymentMethodUnavailable(w http.ResponseWriter, message string) {
	writeJSON(w, http.StatusBadRequest, map[string]string{
		"error":   errCodePaymentMethodUnavailable,
		"code":    errCodePaymentMethodUnavailable,
		"message": message,
	})
}

func payoutSlot(tenantID, key string) string { return "idempotency:payout:" + tenantID + ":" + key }

// reservePayoutIdempotencyKey claims the per-owner payout idempotency slot
// (see reserveIdempotencyKey): replayID is the stored payout request of an
// identical request that already completed; conflict means one is in flight.
func (u *UserService) reservePayoutIdempotencyKey(tenantID, key string) (replayID string, conflict bool) {
	if key == "" {
		return "", false
	}
	return u.reserve(payoutSlot(tenantID, key))
}

func (u *UserService) savePayoutIdempotencyKey(tenantID, key, payoutID string) {
	if key == "" {
		return
	}
	if err := u.save(payoutSlot(tenantID, key), payoutID); err != nil {
		u.logf("[ERROR] failed to store payout idempotency key %s: %v", key, err)
	}
}

func (u *UserService) releasePayoutIdempotencyReservation(tenantID, key string) {
	if key == "" {
		return
	}
	u.release(payoutSlot(tenantID, key))
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	httpx.WriteJSON(w, status, data)
}

// denied answers a request a limiter did not allow and reports whether it
// answered. A limited caller gets 429 with limitedMsg, whose one verb takes
// the seconds to wait. A limiter that cannot reach its store denies too, with
// 503 and Retry-After: the caller did nothing wrong.
func denied(w http.ResponseWriter, r *http.Request, d ratelimit.Decision, limitedMsg string) bool {
	if d.Outcome == ratelimit.Limited {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": fmt.Sprintf(limitedMsg, d.Wait.Seconds())})
		return true
	}
	return httpx.WriteDecision(w, r, d)
}

// geoDenied is denied for the routes that use the geo service, whose 429
// carries a code the client knows.
func geoDenied(w http.ResponseWriter, r *http.Request, d ratelimit.Decision) bool {
	if d.Outcome == ratelimit.Limited {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{
			"error": fmt.Sprintf("too many requests, locked out for %.0f seconds", math.Ceil(d.Wait.Seconds())),
			"code":  errCodeGeoRateLimitedClient,
		})
		return true
	}
	return httpx.WriteDecision(w, r, d)
}

func generateID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("fallback-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func parseFloat(s string, fallback float64) float64 {
	if s == "" {
		return fallback
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fallback
	}
	return v
}

// roundMoney rounds a monetary value to cents using half-away-from-zero,
// the single sanctioned boundary treatment for client-supplied money until
// the deferred integer-minor-units migration.
func roundMoney(x float64) float64 {
	return math.Round(x*100) / 100
}

func haversineKm(lat1, lon1, lat2, lon2 float64) float64 {
	const R = 6371.0
	dLat := (lat2 - lat1) * math.Pi / 180
	dLon := (lon2 - lon1) * math.Pi / 180
	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(lat1*math.Pi/180)*math.Cos(lat2*math.Pi/180)*
			math.Sin(dLon/2)*math.Sin(dLon/2)
	return R * 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
}

func (u *UserService) checkKYC(ownerID string) (string, error) {
	url := fmt.Sprintf("%s/auth/user?%s", u.authServiceURL, url.Values{"id": {ownerID}}.Encode())
	// #nosec G704 //nolint:gosec -- authServiceURL is trusted internal config and ownerID is authenticated via JWT claims
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return "", err
	}
	resp, err := u.authClient.Do(req)
	if err != nil {
		return "", ErrServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("owner not found")
	}
	if resp.StatusCode != http.StatusOK {
		return "", ErrServiceUnavailable
	}

	var user struct {
		Role      string `json:"role"`
		KYCStatus string `json:"kyc_status"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&user); err != nil {
		return "", err
	}

	if user.Role != "owner" {
		return "", fmt.Errorf("specified user is not an owner")
	}

	return user.KYCStatus, nil
}

// fetchUserPhone reads a user's phone number from the auth service's
// internal user endpoint (GET /auth/user?id= + X-Internal-Token — the same
// S2S shape verifyEmployeeAssignment uses). It feeds the ADR-0028 §2.11
// contact windows: CourierPhone overlays on owner/customer DTOs only while
// the job is active; any transport failure returns "" and the DTO's
// omitempty drops the field.
func (u *UserService) fetchUserPhone(ctx context.Context, userID string) string {
	if userID == "" || u.authServiceURL == "" {
		return ""
	}
	url := fmt.Sprintf("%s/auth/user?%s", u.authServiceURL, url.Values{"id": {userID}}.Encode())
	// #nosec G704 //nolint:gosec -- authServiceURL is trusted internal config
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return ""
	}
	resp, err := u.authClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var user struct {
		Phone string `json:"phone"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&user); err != nil {
		return ""
	}
	return strings.TrimSpace(user.Phone)
}

// fetchUserName retrieves a user's display name or username via internal S2S call.
func (u *UserService) fetchUserName(ctx context.Context, userID string) string {
	if userID == "" || u.authServiceURL == "" {
		return ""
	}
	url := fmt.Sprintf("%s/auth/user?%s", u.authServiceURL, url.Values{"id": {userID}}.Encode())
	// #nosec G704 //nolint:gosec -- authServiceURL is trusted internal config
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return ""
	}
	resp, err := u.authClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var user struct {
		Username    string `json:"username"`
		DisplayName string `json:"display_name"`
		Name        string `json:"name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&user); err != nil {
		return ""
	}
	name := user.DisplayName
	if name == "" {
		name = user.Username
	}
	if name == "" {
		name = user.Name
	}
	return strings.TrimSpace(name)
}

func (u *UserService) verifyEmployeeAssignment(employeeID, ownerID string) (bool, error) {
	employeeURL := fmt.Sprintf("%s/auth/user?%s", u.authServiceURL, url.Values{"id": {employeeID}}.Encode())
	// #nosec G704 //nolint:gosec -- authServiceURL is trusted internal config
	req, err := http.NewRequest("GET", employeeURL, nil)
	if err != nil {
		return false, err
	}
	resp, err := u.authClient.Do(req)
	if err != nil {
		return false, ErrServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return false, fmt.Errorf("employee not found")
	}
	if resp.StatusCode != http.StatusOK {
		return false, ErrServiceUnavailable
	}

	var user struct {
		Role          string `json:"role"`
		TenantID      string `json:"tenant_id"`
		IsActive      bool   `json:"is_active"`
		AccountStatus string `json:"account_status"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&user); err != nil {
		return false, err
	}

	if user.Role != "employee" || user.TenantID != ownerID || !user.IsActive || user.AccountStatus == "suspended" {
		return false, nil
	}

	// F-04: Check that the tenant owner is also active and not suspended
	ownerURL := fmt.Sprintf("%s/auth/user?%s", u.authServiceURL, url.Values{"id": {ownerID}}.Encode())
	// #nosec G704 //nolint:gosec -- authServiceURL is trusted internal config
	ownerReq, err := http.NewRequest("GET", ownerURL, nil)
	if err != nil {
		return false, err
	}
	ownerResp, err := u.authClient.Do(ownerReq)
	if err != nil {
		return false, ErrServiceUnavailable
	}
	defer ownerResp.Body.Close()

	if ownerResp.StatusCode != http.StatusOK {
		return false, nil
	}

	var owner struct {
		Role          string `json:"role"`
		IsActive      bool   `json:"is_active"`
		AccountStatus string `json:"account_status"`
	}
	if err := json.NewDecoder(ownerResp.Body).Decode(&owner); err != nil {
		return false, err
	}

	if !owner.IsActive || owner.AccountStatus == "suspended" {
		return false, nil
	}

	return true, nil
}

// fetchUserRole resolves a user's role via the auth-service by raw ID.
// Used by GetRatings to classify unresolved raw-ID targets (QA audit Q24):
// business reputation (owner/employee) is public-by-design for the ADR-0014
// directory, while customer rating histories stay private.
func (u *UserService) fetchUserRole(ctx context.Context, userID string) (string, error) {
	// Nil-safe like the limiter fields: hand-built harnesses without an auth
	// client fail closed instead of panicking.
	if u.authClient == nil {
		return "", ErrServiceUnavailable
	}
	url := fmt.Sprintf("%s/auth/user?%s", u.authServiceURL, url.Values{"id": {userID}}.Encode())
	// #nosec G704 //nolint:gosec -- sink marker: authServiceURL is trusted internal config and the query value is encoded with url.Values before reaching this request (QA audit Q24 target-role classification)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return "", err
	}
	resp, err := u.authClient.Do(req)
	if err != nil {
		return "", ErrServiceUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("user not found")
	}
	if resp.StatusCode != http.StatusOK {
		return "", ErrServiceUnavailable
	}
	var user struct {
		Role string `json:"role"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&user); err != nil {
		return "", err
	}
	return user.Role, nil
}

// requireTier enforces that a tenant has at least the minimum subscription tier.
// Per ADR-0024 the PlanPaid check delegates to Subscription.IsClosed, so a
// paid tier with a past ExpiresAt is rejected exactly like a wrong tier.
func (u *UserService) requireTier(ctx context.Context, tenantID string, min models.PlanTier) error {
	if u.requireTierHook != nil {
		if err := u.requireTierHook(ctx, tenantID, min); err != nil {
			return err
		}
	}
	if u.store == nil {
		return nil
	}
	sub := u.store.GetSubscription(ctx, tenantID)

	if min == models.PlanPaid {
		if sub.IsClosed(time.Now().UTC()) {
			return ErrUpgradeRequired
		}
	}
	return nil
}

// enforcePaidTier verifies that the tenant has models.PlanPaid.
// If not, it ships an UPGRADE_REQUIRED security event and writes an HTTP 402 Payment Required response.
// Returns true if the tenant has PlanPaid, false if rejected (response already written).
func (u *UserService) enforcePaidTier(w http.ResponseWriter, r *http.Request, tenantID, actorID, actionName, featureDescription string) bool {
	if err := u.requireTier(r.Context(), tenantID, models.PlanPaid); err != nil {
		if errors.Is(err, ErrUpgradeRequired) {
			u.ship(r.Context(), "UPGRADE_REQUIRED", actorID, tenantID, fmt.Sprintf("%s rejected for owner %s, paid subscription required", actionName, tenantID), u.clientIP(r))
			writeJSON(w, http.StatusPaymentRequired, map[string]string{
				"error":   "upgrade_required",
				"message": featureDescription + " requires a paid subscription.",
			})
			return false
		}
		// #nosec G706 //nolint:gosec -- tenantID is logged for failure diagnostics
		logsafe.Printf("[USER] Subscription verification failed for owner %s: %v", tenantID, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":   "internal_error",
			"message": "could not verify subscription status",
		})
		return false
	}
	return true
}

// rejectIfTenantClosed enforces ADR-0024 on customer-initiated paths (TrackJob).
// If the tenant is closed (missing/unpaid/expired subscription per
// Subscription.IsClosed), it ships a BOOKING_ATTEMPT_CLOSED_BUSINESS audit
// event and writes an HTTP 402 with customer-safe copy that deliberately
// avoids subscription-tier language, then returns true.
// Returns false when the tenant is open (no response written).
func (u *UserService) rejectIfTenantClosed(w http.ResponseWriter, r *http.Request, tenantID, actorID string) bool {
	if err := u.requireTier(r.Context(), tenantID, models.PlanPaid); err != nil {
		if errors.Is(err, ErrUpgradeRequired) {
			// #nosec G706 //nolint:gosec -- tenantID/actorID are resolved from verified JWT/service record for audit diagnostics
			logsafe.Printf("[USER] Booking rejected: tenant %s is closed (actor %s)", tenantID, actorID)
			u.ship(r.Context(), "BOOKING_ATTEMPT_CLOSED_BUSINESS", actorID, tenantID, "customer attempted to book a closed business (missing/unpaid/expired subscription)", u.clientIP(r))
			writeJSON(w, http.StatusPaymentRequired, map[string]string{
				"error":   "service_unavailable",
				"message": "This business is temporarily closed and cannot accept new bookings right now.",
			})
			return true
		}
		// #nosec G706 //nolint:gosec -- tenantID is logged for failure diagnostics
		logsafe.Printf("[USER] Subscription verification failed for owner %s: %v", tenantID, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":   "internal_error",
			"message": "could not verify subscription status",
		})
		return true
	}
	return false
}

// rejectIfHoursClosed enforces ADR-0025 on TrackJob: when the target service
// carries a complete structured schedule that evaluates as closed right now,
// the booking is rejected with 402 outside_working_hours (distinct from
// ADR-0024's service_unavailable so clients can tell the two 402s apart).
// Unknown/incomplete schedules always evaluate as open, so legacy services
// pass through unchanged. No audit event is shipped here — unlike
// subscription closure (an anomaly worth reviewing), off-hours booking
// attempts are routine twice-daily occurrences; a plain server log suffices.
// Returns true when rejected (response written), false when open.
func (u *UserService) rejectIfHoursClosed(w http.ResponseWriter, r *http.Request, svc *models.Service, actorID string) bool {
	isOpen, reopens := models.EvaluateServiceSchedule(*svc, time.Now().UTC())
	if isOpen {
		return false
	}
	msg := "This business is out of service right now."
	if reopens != nil {
		msg += " Reopens at " + reopens.Format(time.RFC3339) + "."
	}
	// #nosec G706 //nolint:gosec -- IDs are resolved from verified JWT/service record for failure diagnostics
	logsafe.Printf("[USER] Booking rejected: service %s is out of service (actor %s)", svc.ID, actorID)
	writeJSON(w, http.StatusPaymentRequired, map[string]string{
		"error":   "outside_working_hours",
		"message": msg,
	})
	return true
}

// InternalSubscriptionCheck allows internal services (e.g., auth-service) to verify
// whether a tenant has an active PlanPaid subscription.
func (u *UserService) InternalSubscriptionCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if !u.isInternal(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized: internal caller required"})
		return
	}
	tenantID := r.URL.Query().Get("tenant_id")
	if tenantID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id query parameter is required"})
		return
	}
	err := u.requireTier(r.Context(), tenantID, models.PlanPaid)
	if err != nil {
		if errors.Is(err, ErrUpgradeRequired) {
			writeJSON(w, http.StatusPaymentRequired, map[string]any{
				"error":   "upgrade_required",
				"tier":    "free",
				"message": "paid subscription required",
			})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":   "internal_error",
			"message": "could not verify subscription status",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tier":    "paid",
		"is_paid": true,
	})
}
