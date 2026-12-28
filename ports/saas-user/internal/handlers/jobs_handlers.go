package handlers

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/logsafe"
	"io"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/models"
)

const EmployeeLocationFreshnessWindow = 5 * time.Minute

// CancellationRequestExpiry is the owner-response window for an employee's
// cancellation request (ADR-0027), measured from CancellationRequestedAt.
const CancellationRequestExpiry = 15 * time.Minute

var (
	ErrNoCouriersAvailable         = errors.New("no couriers available")
	ErrEmployeeLocationUnavailable = errors.New("employee location unavailable")
)

// ---------------------------------------------------------------------------
// ADR-0028 v2 booking inputs: recipient, package details, address text
// ---------------------------------------------------------------------------

// validateV2BookingFields normalizes and validates the v2 and ADDR-REQUIRED
// booking inputs (ADR-0028 §2.1/§2.2/§2.7, ADDR-REQUIRED). It mutates the
// request in place — trimming, sanitizing, and dropping empty objects — and
// returns ("" "") on success, or a stable error code + client-safe message for a 400.
// When versionAtLeast210 is true (X-App-Version ≥ 2.1.0), address is required on
// both location and destination (min 5 runes). Max caps for building, floor,
// apartment, and address apply across all versions.
func validateV2BookingFields(req *models.CreateJobRequest, versionAtLeast210 ...bool) (string, string) {
	isV210 := len(versionAtLeast210) > 0 && versionAtLeast210[0]

	// Structured address text on both locations: trimmed, control
	// characters stripped, capped at 250 runes (ADR-0028 §2.2). The caller
	// guarantees req.Destination is non-nil (destination is required).
	req.Location.Address = models.SanitizeAddressText(req.Location.Address)
	req.Location.Building = models.SanitizeAddressText(req.Location.Building)
	req.Location.Floor = models.SanitizeAddressText(req.Location.Floor)
	req.Location.Apartment = models.SanitizeAddressText(req.Location.Apartment)

	req.Destination.Address = models.SanitizeAddressText(req.Destination.Address)
	req.Destination.Building = models.SanitizeAddressText(req.Destination.Building)
	req.Destination.Floor = models.SanitizeAddressText(req.Destination.Floor)
	req.Destination.Apartment = models.SanitizeAddressText(req.Destination.Apartment)

	// Always (any version): enforce max caps for building / floor / apartment.
	if len([]rune(req.Location.Building)) > models.MaxBuildingLength {
		return "building_too_long", "location.building must be at most " +
			fmt.Sprintf("%d", models.MaxBuildingLength) + " characters"
	}
	if len([]rune(req.Destination.Building)) > models.MaxBuildingLength {
		return "building_too_long", "destination.building must be at most " +
			fmt.Sprintf("%d", models.MaxBuildingLength) + " characters"
	}

	if len([]rune(req.Location.Floor)) > models.MaxFloorLength {
		return "floor_too_long", "location.floor must be at most " +
			fmt.Sprintf("%d", models.MaxFloorLength) + " characters"
	}
	if len([]rune(req.Destination.Floor)) > models.MaxFloorLength {
		return "floor_too_long", "destination.floor must be at most " +
			fmt.Sprintf("%d", models.MaxFloorLength) + " characters"
	}

	if len([]rune(req.Location.Apartment)) > models.MaxApartmentLength {
		return "apartment_too_long", "location.apartment must be at most " +
			fmt.Sprintf("%d", models.MaxApartmentLength) + " characters"
	}
	if len([]rune(req.Destination.Apartment)) > models.MaxApartmentLength {
		return "apartment_too_long", "destination.apartment must be at most " +
			fmt.Sprintf("%d", models.MaxApartmentLength) + " characters"
	}

	// Always (any version): enforce max caps for address.
	if len([]rune(req.Location.Address)) > models.MaxAddressLength {
		return "address_too_long", "location.address must be at most " +
			fmt.Sprintf("%d", models.MaxAddressLength) + " characters"
	}
	if len([]rune(req.Destination.Address)) > models.MaxAddressLength {
		return "address_too_long", "destination.address must be at most " +
			fmt.Sprintf("%d", models.MaxAddressLength) + " characters"
	}

	// Only for ≥ 2.1.0: if location.address or destination.address is empty after sanitizing,
	// return 400 address_required and name the field. If under 5 runes, return 400 address_too_short.
	if isV210 {
		if req.Location.Address == "" {
			return "address_required", "location.address is required"
		}
		if len([]rune(req.Location.Address)) < models.MinAddressLength {
			return "address_too_short", "location.address must be at least " +
				fmt.Sprintf("%d", models.MinAddressLength) + " characters"
		}
		if req.Destination.Address == "" {
			return "address_required", "destination.address is required"
		}
		if len([]rune(req.Destination.Address)) < models.MinAddressLength {
			return "address_too_short", "destination.address must be at least " +
				fmt.Sprintf("%d", models.MinAddressLength) + " characters"
		}
	}

	if req.Recipient != nil {
		r := req.Recipient
		r.Name = strings.TrimSpace(r.Name)
		r.Phone = strings.TrimSpace(r.Phone)
		r.Notes = strings.TrimSpace(r.Notes)
		if len([]rune(r.Name)) > models.MaxRecipientNameLength {
			return "recipient_name_too_long", fmt.Sprintf("recipient name must be at most %d characters", models.MaxRecipientNameLength)
		}
		if r.Phone != "" && !models.ValidRecipientPhone(r.Phone) {
			return "recipient_phone_invalid", "recipient phone must be an Egyptian mobile or E.164 number"
		}
		if len([]rune(r.Notes)) > models.MaxRecipientNotesLen {
			return "recipient_notes_too_long", fmt.Sprintf("recipient notes must be at most %d characters", models.MaxRecipientNotesLen)
		}
		// Whitespace-only recipient payloads normalize to absent.
		if r.Name == "" && r.Phone == "" && r.Notes == "" {
			req.Recipient = nil
		}
	}

	if req.PackageDetails != nil {
		p := req.PackageDetails
		p.Size = strings.ToLower(strings.TrimSpace(p.Size))
		p.Notes = strings.TrimSpace(p.Notes)
		if !models.ValidPackageSize(p.Size) {
			return "package_size_invalid", "package size, when provided, must be small, medium, or large"
		}
		if len([]rune(p.Notes)) > models.MaxPackageNotesLen {
			return "package_notes_too_long", fmt.Sprintf("package notes must be at most %d characters", models.MaxPackageNotesLen)
		}
		if p.Size == "" && p.Notes == "" {
			req.PackageDetails = nil
		}
	}

	return "", ""
}

// v2InitialStatusHistory builds the first, server-generated status_history
// entry recorded at booking creation (ADR-0028 §2.3): the job's initial
// status, the customer actor, and a plain creation reason. Never accepted
// from client input.
func v2InitialStatusHistory(status models.JobStatus, at time.Time) []models.JobStatusHistoryEntry {
	return []models.JobStatusHistoryEntry{{
		Status:    status,
		At:        at,
		ActorRole: models.ActorRoleCustomer,
		Reason:    "job created",
	}}
}

// ---------------------------------------------------------------------------
// POST /users/jobs/track — with escrow locking
// ---------------------------------------------------------------------------

func (u *UserService) TrackJob(w http.ResponseWriter, r *http.Request) {
	ip := u.clientIP(r)
	if denied(w, r, u.trackLimiter.Decide(ip), "too many requests, locked out for %.0f seconds") {
		return
	}

	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}
	var req models.CreateJobRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}
	if req.OwnerToken != "" {
		req.OwnerID = req.OwnerToken
	}
	if req.EmployeeToken != "" {
		req.EmployeeID = req.EmployeeToken
	}
	if req.UserToken != "" {
		req.UserID = req.UserToken
	}
	if req.ServiceID == "" || req.UserID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "service_id and user_id are required"})
		return
	}

	if !isValidCoordinate(req.Location.Latitude, req.Location.Longitude) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "invalid_coordinates",
			"message": "Latitude must be between -90 and 90, and Longitude must be between -180 and 180",
		})
		return
	}

	if req.Destination == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "invalid_coordinates",
			"message": "destination is required",
		})
		return
	}

	if !isValidCoordinate(req.Destination.Latitude, req.Destination.Longitude) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "invalid_coordinates",
			"message": "Destination Latitude must be between -90 and 90, and Longitude must be between -180 and 180",
		})
		return
	}

	// Option C: optional landmark notes ride on the locations. Free text,
	// never validated as an address — only trimmed and length-capped.
	// Checked here (before any employee/KYC/escrow work) so an over-long
	// note fails fast with a field-specific error, not a booking failure.
	req.Location.AddressNote = strings.TrimSpace(req.Location.AddressNote)
	req.Destination.AddressNote = strings.TrimSpace(req.Destination.AddressNote)
	if len([]rune(req.Location.AddressNote)) > models.MaxAddressNoteLength ||
		len([]rune(req.Destination.AddressNote)) > models.MaxAddressNoteLength {
		msg := fmt.Sprintf("address note must be at most %d characters", models.MaxAddressNoteLength)
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   msg,
			"code":    "address_note_too_long",
			"message": msg,
		})
		return
	}

	// ADR-0028 and ADDR-REQUIRED: structured address text, recipient, and package details.
	// For app version ≥ 2.1.0, address is required on pickup and destination (min 5 runes).
	// A present-but-invalid value fails fast with a stable field-specific error before any
	// employee/KYC/escrow work, exactly like the address-note gate above.
	if code, msg := validateV2BookingFields(&req, isAtLeastAppVersion210(r)); code != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   msg,
			"code":    code,
			"message": msg,
		})
		return
	}

	// 1. Resolve owner token if provided
	var resolvedOwnerID string
	var hasOwnerToken bool
	if req.OwnerID != "" {
		var err error
		resolvedOwnerID, err = u.resolveTokenWithRole(r.Context(), req.OwnerID, "owner")
		if err != nil {
			if strings.Contains(err.Error(), "role mismatch") {
				writeRoleMismatch(w, r, err)
				return
			}
			httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
			return
		}
		hasOwnerToken = true
	}

	// 2. Verify customer user token
	resolvedUserID, err := u.resolveTokenWithRole(r.Context(), req.UserID, "user", "customer")
	if err != nil {
		if strings.Contains(err.Error(), "role mismatch") {
			writeRoleMismatch(w, r, err)
			return
		}
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
		return
	}
	req.UserID = resolvedUserID

	// ADR-0024: reject bookings against a closed tenant before any
	// employee/KYC/escrow work begins (owner-token path: tenant from JWT).
	if hasOwnerToken {
		if u.rejectIfTenantClosed(w, r, resolvedOwnerID, resolvedUserID) {
			return
		}
	}

	// Idempotency replay check. Deliberately runs only AFTER the caller's
	// identity has been resolved from a signed JWT, and keys are namespaced
	// per user ("idempotency:job:<userID>:<key>") so a known or guessed
	// idempotency key can never disclose another user's job record.
	idempotencyKey := r.Header.Get("Idempotency-Key")
	if idempotencyKey == "" {
		idempotencyKey = r.Header.Get("X-Idempotency-Key")
	}
	if idempotencyKey == "" {
		idempotencyKey = req.IdempotencyKey
	}

	// Atomic reservation closes the concurrent-duplicate race: two requests
	// sharing a key can no longer both miss the replay check and both create
	// funded jobs. The loser replays (200) or receives an explicit in-progress
	// conflict (409).
	replayJobID, conflict := u.reserveIdempotencyKey(resolvedUserID, idempotencyKey)
	if replayJobID != "" {
		existingJob := u.store.GetJob(r.Context(), replayJobID)
		if existingJob != nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"message":         "job tracking record already created (idempotent response)",
				"job":             existingJob,
				"idempotency_key": idempotencyKey,
			})
			return
		}
	}
	if conflict {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error":   "duplicate_request_in_progress",
			"message": "An identical request is still being processed; retry shortly.",
		})
		return
	}

	// From here on, this request holds a pending reservation (when Redis and
	// a key are present). One deferred guard releases it unless a job was
	// actually persisted, so every validation-failure exit below frees the
	// slot for legitimate retries without per-exit bookkeeping.
	jobRecorded := false
	defer func() {
		if idempotencyKey != "" && !jobRecorded {
			u.releaseIdempotencyReservation(resolvedUserID, idempotencyKey)
		}
	}()

	ctx := r.Context()
	var svc *models.Service

	// 3. Securely look up the service from database if owner token was not provided
	if !hasOwnerToken {
		svc = u.store.GetServiceByID(ctx, req.ServiceID)
		if svc == nil || svc.OwnerClosed {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "service not found"})
			return
		}
		resolvedOwnerID = svc.TenantID
	}
	req.OwnerID = resolvedOwnerID

	// ADR-0024: same closed-tenant gate for the service-lookup path
	// (tenant derived from the service record instead of an owner token).
	if !hasOwnerToken {
		if u.rejectIfTenantClosed(w, r, resolvedOwnerID, req.UserID) {
			return
		}
	}

	// ADR-0025: hours gate for the service-lookup path (svc already loaded).
	// Runs before employee verification, payment validation, KYC, dispatch,
	// and escrow work — mirroring the ADR-0024 gate above.
	if !hasOwnerToken {
		if u.rejectIfHoursClosed(w, r, svc, req.UserID) {
			return
		}
	}

	// 4. Verify assigned employee is active, has employee role, and belongs to this owner's tenant
	if req.EmployeeID != "" {
		resolvedEmployeeID, err := u.resolveTokenWithRole(r.Context(), req.EmployeeID, "employee")
		if err != nil {
			if strings.Contains(err.Error(), "role mismatch") {
				writeRoleMismatch(w, r, err)
				return
			}
			httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
			return
		}
		req.EmployeeID = resolvedEmployeeID

		// Verify assigned employee is active, has employee role, and belongs to this owner's tenant
		ok, err := u.verifyEmployeeAssignment(req.EmployeeID, resolvedOwnerID)
		if err != nil {
			if errors.Is(err, ErrServiceUnavailable) {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "auth service unavailable"})
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "employee not found or status lookup failed"})
			return
		}
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "employee is not active, not an employee, or does not belong to this owner's tenant"})
			return
		}
	}

	req.PaymentMethod = strings.ToLower(strings.TrimSpace(req.PaymentMethod))
	if req.PaymentMethod == "" {
		req.PaymentMethod = "cod"
	}
	// PAY-COD-ONLY: with digital payments off, anything but COD is refused
	// before any job is created (no "unfunded" wallet job).
	if req.PaymentMethod != "cod" && !u.digitalPaymentsAvailable() {
		writePaymentMethodUnavailable(w, "only cash on delivery (cod) is available")
		return
	}
	if req.PaymentMethod != "cod" && req.PaymentMethod != "wallet" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "invalid payment_method: must be 'cod' or 'wallet'",
		})
		return
	}

	// 5. Verify owner exists and has approved KYC
	kycStatus, err := u.checkKYC(req.OwnerID)
	if err != nil {
		logsafe.Printf("[KYC BLOCKED/ERROR] Failed KYC check for owner %s: %v", req.OwnerID, err)
		if errors.Is(err, ErrServiceUnavailable) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error":   "service_unavailable",
				"message": "Authentication service is temporarily unavailable. Please try again later.",
			})
			return
		}
		u.ship(ctx, "KYC_BLOCKED_ERROR", req.OwnerID, req.OwnerID, fmt.Sprintf("failed KYC check: %v", err), u.clientIP(r))
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "action blocked: unable to verify owner KYC status",
		})
		return
	}
	if kycStatus != "approved" {
		logsafe.Printf("[KYC BLOCKED] Owner %s attempted to track job, but KYC status is %q", req.OwnerID, kycStatus)
		u.ship(ctx, "KYC_BLOCKED", req.OwnerID, req.OwnerID, fmt.Sprintf("attempted to track job, KYC status is %s", kycStatus), u.clientIP(r))
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "action blocked: owner KYC approval is pending",
		})
		return
	}

	// 6. Look up service if not already loaded (when owner token was provided)
	if svc == nil {
		svc = u.store.GetServiceByID(ctx, req.ServiceID)
		if svc == nil || svc.OwnerClosed {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "service not found"})
			return
		}
	}

	// 7. Security cross-check: the verified owner must own the service being booked
	if hasOwnerToken && resolvedOwnerID != svc.TenantID {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "action blocked: owner ID does not match service tenant"})
		return
	}

	// ADR-0025: hours gate for the owner-token path. svc is only guaranteed
	// loaded here (step 6 above), i.e. after the KYC check — unavoidable
	// without reordering the lookup flow, and still before all dispatch and
	// escrow work. The lookup path above runs strictly earlier.
	if hasOwnerToken {
		if u.rejectIfHoursClosed(w, r, svc, req.UserID) {
			return
		}
	}

	// 8. Auto-dispatch sequential cascade or verify assigned employee location
	if req.EmployeeID == "" {
		// Sequential cascade: find the nearest available candidate courier
		candidate, err := u.findNextAvailableEmployee(ctx, resolvedOwnerID, req.Location, nil)
		if err != nil && !errors.Is(err, ErrNoCouriersAvailable) {
			if errors.Is(err, ErrServiceUnavailable) {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "auth service unavailable"})
				return
			}
			logsafe.Printf("[USER] Error querying couriers for owner %s: %v", resolvedOwnerID, err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to dispatch courier"})
			return
		}

		now := time.Now().UTC()
		var initialStatus models.JobStatus
		var currentOfferedID string
		var offerExpiresAt *time.Time
		var offeredIDs []string

		if candidate == nil || errors.Is(err, ErrNoCouriersAvailable) {
			initialStatus = models.JobStatusUnavailable
		} else {
			initialStatus = models.JobStatusPendingDispatch
			currentOfferedID = candidate.EmployeeID
			exp := now.Add(60 * time.Second)
			offerExpiresAt = &exp
			offeredIDs = []string{candidate.EmployeeID}
		}

		// The bounds are the ones of the direct path and of propose-price. The
		// courier is not known yet, but the fare depends on the trip only, so
		// it can be checked here, before a courier is offered the job. Only
		// transport jobs negotiate; elsewhere the field is ignored.
		var proposedPrice *float64
		var proposedBy string
		negotiates := req.ProposedPrice != nil && svc.Category == "transport"
		// The offered courier sees the fare and the trip before answering.
		// BookedDistance, SuggestedPrice and escrow still wait for acceptance.
		var tp TripPrice
		if negotiates || initialStatus == models.JobStatusPendingDispatch {
			tp = u.priceTrip(ctx, svc, req.Location, *req.Destination)
		}
		if negotiates {
			pp := roundMoney(*req.ProposedPrice)
			if !models.ValidPriceProposal(tp.Price, pp) {
				writeJSON(w, http.StatusBadRequest, map[string]string{
					"error":   "invalid_proposed_price",
					"message": "proposed_price must be between 50% and 150% of the suggested price",
				})
				return
			}
			proposedPrice = &pp
			proposedBy = "customer"
		}

		customerName := u.fetchUserName(ctx, req.UserID)
		job := &models.Job{
			ID:                       generateID(),
			OwnerID:                  req.OwnerID,
			EmployeeID:               "",
			UserID:                   req.UserID,
			CustomerName:             customerName,
			ServiceID:                req.ServiceID,
			Status:                   initialStatus,
			Location:                 req.Location,
			Destination:              *req.Destination,
			PaymentMethod:            req.PaymentMethod,
			BookedDistance:           0,
			AssignedEmployeeLocation: nil,
			ProposedPrice:            proposedPrice,
			ProposedBy:               proposedBy,
			CurrentOfferedEmployeeID: currentOfferedID,
			OfferExpiresAt:           offerExpiresAt,
			OfferedEmployeeIDs:       offeredIDs,
			Recipient:                req.Recipient,
			PackageDetails:           req.PackageDetails,
			StatusHistory:            v2InitialStatusHistory(initialStatus, now),
			CreatedAt:                now,
			UpdatedAt:                now,
		}

		if tp.DistanceSource != "" {
			job.TripPrice = tp.Price
			job.DistanceKM = &tp.DistanceKM
			job.DurationMin = &tp.DurationMin
			job.DistanceSource = tp.DistanceSource
		}

		if err := u.store.CreateJob(ctx, job); err != nil {
			if strings.Contains(err.Error(), "already exists") {
				httpx.WriteSafeError(w, r, http.StatusConflict, httpx.ErrCodeConflict, "job already exists", err)
				return
			}
			httpx.WriteSafeError(w, r, http.StatusConflict, httpx.ErrCodeConflict, "job could not be created", err)
			return
		}

		jobRecorded = true
		u.saveIdempotencyKey(resolvedUserID, idempotencyKey, job.ID)
		u.notifyOwnerJobBooked(job)

		if initialStatus == models.JobStatusPendingDispatch {
			u.sendJobOfferNotification(job, currentOfferedID)
			writeJSON(w, http.StatusCreated, map[string]any{
				"message": "job tracking record created, cascade dispatch in progress",
				"job":     job,
			})
			return
		}

		// Unavailable status response (exhausted cascade / zero couriers)
		u.broadcastJobUnavailable(job)
		writeJSON(w, http.StatusCreated, map[string]any{
			"message": "all couriers are currently busy",
			"job":     job,
		})
		return
	}

	// Direct assignment path: verify pre-assigned employee location
	var empLoc *models.EmployeeLocation
	if u.store != nil {
		empLoc, err = u.store.GetEmployeeLocation(ctx, resolvedOwnerID, req.EmployeeID)
		if err != nil {
			logsafe.Printf("[USER] Failed to query employee location for %s: %v", req.EmployeeID, err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to query employee location"})
			return
		}
	}
	if empLoc == nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error":   "employee_location_unavailable",
			"message": "The assigned employee has no recent location ping.",
		})
		return
	}

	// Calculate ride cost: base_price + (distance × price_per_km) based on trip road distance (pickup to destination).
	tp := u.priceTrip(ctx, svc, req.Location, *req.Destination)
	dist := tp.DistanceKM
	escrowAmount := tp.Price
	distCopy := tp.DistanceKM
	durCopy := tp.DurationMin

	isTransport := svc.Category == "transport"
	now := time.Now().UTC()

	var suggestedPrice float64
	var proposedPrice *float64
	var proposedBy string
	var expiresAt *time.Time

	initialStatus := models.JobStatusPending

	if isTransport {
		suggestedPrice = escrowAmount
		initialStatus = models.JobStatusAwaitingPriceResponse

		if req.ProposedPrice != nil {
			pp := roundMoney(*req.ProposedPrice)
			req.ProposedPrice = &pp
			if !models.ValidPriceProposal(suggestedPrice, pp) {
				writeJSON(w, http.StatusBadRequest, map[string]string{
					"error":   "invalid_proposed_price",
					"message": "proposed_price must be between 50% and 150% of the suggested price",
				})
				return
			}
			proposedPrice = req.ProposedPrice
			proposedBy = "customer"
			exp := now.Add(5 * time.Minute)
			expiresAt = &exp
		}
	}

	assignedLoc := models.Location{
		Latitude:  empLoc.Latitude,
		Longitude: empLoc.Longitude,
	}
	customerName := u.fetchUserName(ctx, req.UserID)
	job := &models.Job{
		ID: generateID(), OwnerID: req.OwnerID, EmployeeID: req.EmployeeID,
		UserID:                   req.UserID,
		CustomerName:             customerName,
		ServiceID:                req.ServiceID,
		Status:                   initialStatus,
		Location:                 req.Location,
		Destination:              *req.Destination,
		PaymentMethod:            req.PaymentMethod,
		BookedDistance:           dist,
		DistanceKM:               &distCopy,
		DurationMin:              &durCopy,
		DistanceSource:           tp.DistanceSource,
		TripPrice:                tp.Price,
		AssignedEmployeeLocation: &assignedLoc,
		Recipient:                req.Recipient,
		PackageDetails:           req.PackageDetails,
		StatusHistory:            v2InitialStatusHistory(initialStatus, now),
		CreatedAt:                now,
		UpdatedAt:                now,
	}

	if isTransport {
		job.SuggestedPrice = suggestedPrice
		job.ProposedPrice = proposedPrice
		job.ProposedBy = proposedBy
		job.PriceProposalExpiresAt = expiresAt
	}

	if err := u.store.CreateJob(ctx, job); err != nil {
		if strings.Contains(err.Error(), "already exists") {
			httpx.WriteSafeError(w, r, http.StatusConflict, httpx.ErrCodeConflict, "job already exists", err)
			return
		}
		httpx.WriteSafeError(w, r, http.StatusConflict, httpx.ErrCodeConflict, "job could not be created", err)
		return
	}

	u.broadcastJobAlert(job, svc)
	u.notifyOwnerJobBooked(job)

	// For transport category jobs, skip escrow locking entirely during TrackJob regardless of payment method.
	if isTransport {
		logsafe.Printf("[USER] Transport Job %s created awaiting price proposal response (suggested=%.2f)", job.ID, suggestedPrice)
		jobRecorded = true
		u.saveIdempotencyKey(resolvedUserID, idempotencyKey, job.ID)
		writeJSON(w, http.StatusCreated, map[string]any{
			"message": "job tracking record created",
			"job":     job,
		})
		return
	}

	// Lock escrow only for non-COD (or skip for COD jobs)
	if req.PaymentMethod == "cod" {
		logsafe.Printf("[USER] Job %s created (COD payment method)", job.ID)
		// Progress to active. The activation entry rides the same atomic
		// update (ADR-0028 §2.3): the pre-assigned courier is the actor and
		// heads to the pickup point immediately (§2.9 sub_status).
		if err := u.store.UpdateJobStatus(ctx, job.ID, models.JobStatusActive, models.JobStatusHistoryEntry{
			Status:    models.JobStatusActive,
			At:        time.Now().UTC(),
			ActorRole: models.ActorRoleEmployee,
			ActorID:   req.EmployeeID,
			SubStatus: models.SubStatusHeadingToPickup,
			Reason:    "direct assignment activated (cod)",
		}); err != nil {
			httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to activate job", err)
			return
		}
		job.Status = models.JobStatusActive
		job.UpdatedAt = time.Now().UTC()

		jobRecorded = true
		u.saveIdempotencyKey(resolvedUserID, idempotencyKey, job.ID)

		writeJSON(w, http.StatusCreated, map[string]any{
			"message":        "job tracking record created",
			"lifecycle_note": "COD, all up to date",
			"job":            job,
		})
		return
	}

	// Lock escrow for this job (e-wallet/bank card flow)
	if err := u.store.LockEscrow(ctx, req.OwnerID, job.ID, escrowAmount); err != nil {
		logsafe.Printf("[USER] Escrow lock failed for job %s: %v", job.ID, err)
		// Job created but unfunded — still report it.
		jobRecorded = true
		u.saveIdempotencyKey(resolvedUserID, idempotencyKey, job.ID)
		writeJSON(w, http.StatusCreated, map[string]any{
			"message": "job created but escrow lock failed — deposit funds first",
			// Generic client-facing warning: the raw store error discloses the
			// owner's exact withdrawable balance to other tenants; details stay
			// in the server log line above.
			"warning": "escrow lock failed — owner must deposit funds before this booking can be funded", "job": job, "escrow_amount": escrowAmount,
		})
		return
	}

	logsafe.Printf("[USER] Job %s created with escrow %.2f locked", job.ID, escrowAmount)

	// Persist the locked escrow amount on the job record
	if err := u.store.UpdateJobLockedEscrow(ctx, job.ID, escrowAmount); err != nil {
		logsafe.Printf("[ERROR] failed to persist locked escrow amount for job %s: %v. Rolling back escrow lock.", job.ID, err)
		// Use context.Background() for rollback/cleanup to ensure it executes even if the request context was cancelled/timed out
		rollbackErr := u.performRollbackEscrow(context.Background(), req.OwnerID, escrowAmount)
		if rollbackErr != nil {
			logsafe.Printf("[CRITICAL ERROR] initial escrow rollback attempt failed for owner %s (job %s): %v. Retrying rollback once...", req.OwnerID, job.ID, rollbackErr)
			// Single retry attempt (Req #3)
			rollbackErr = u.performRollbackEscrow(context.Background(), req.OwnerID, escrowAmount)
		}

		if rollbackErr != nil {
			logsafe.Printf("[CRITICAL ERROR] failed to rollback escrow lock for owner %s (job %s): %v. Marking job for reconciliation instead of deleting.", req.OwnerID, job.ID, rollbackErr)
			note := fmt.Sprintf("Locked escrow amount: %.2f. Escrow lock rollback failed: %v", escrowAmount, rollbackErr)
			if recErr := u.store.UpdateJobReconciliation(context.Background(), job.ID, models.JobStatusEscrowReconciliationRequired, note, rollbackErr.Error(), escrowAmount, models.JobStatusHistoryEntry{
				Status:    models.JobStatusEscrowReconciliationRequired,
				At:        time.Now().UTC(),
				ActorRole: models.ActorRoleSystem,
				Reason:    "escrow persist failed during booking; funds preserved for reconciliation",
			}); recErr != nil {
				logsafe.Printf("[CRITICAL ERROR] failed to set reconciliation status on job %s: %v", job.ID, recErr)
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{
				"error": "failed to persist locked escrow and escrow rollback failed; job preserved for reconciliation",
			})
			return
		}

		if deleteErr := u.store.DeleteJob(context.Background(), job.ID); deleteErr != nil {
			logsafe.Printf("[ERROR] failed to delete job %s after failure: %v", job.ID, deleteErr)
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error": "failed to persist locked escrow, escrow lock rolled back",
		})
		return
	}
	job.LockedEscrowAmount = escrowAmount

	// Progress to active. The activation entry rides the same atomic
	// update (ADR-0028 §2.3); the accepted courier heads to the pickup
	// point immediately (§2.9 sub_status).
	if err := u.store.UpdateJobStatus(ctx, job.ID, models.JobStatusActive, models.JobStatusHistoryEntry{
		Status:    models.JobStatusActive,
		At:        time.Now().UTC(),
		ActorRole: models.ActorRoleEmployee,
		ActorID:   req.EmployeeID,
		SubStatus: models.SubStatusHeadingToPickup,
		Reason:    "direct assignment activated (escrow locked)",
	}); err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to activate job", err)
		return
	}
	job.Status = models.JobStatusActive
	job.UpdatedAt = time.Now().UTC()

	jobRecorded = true
	u.saveIdempotencyKey(resolvedUserID, idempotencyKey, job.ID)

	writeJSON(w, http.StatusCreated, map[string]any{
		"message": "job tracking record created", "lifecycle_note": "escrow locked, all up to date",
		"job": job, "escrow_locked": escrowAmount,
	})
}

func (u *UserService) performRollbackEscrow(ctx context.Context, tenantID string, amount float64) error {
	if u.rollbackEscrowHook != nil {
		return u.rollbackEscrowHook(ctx, tenantID, amount)
	}
	return u.store.RollbackEscrow(ctx, tenantID, amount)
}

// ---------------------------------------------------------------------------
// POST /users/jobs/complete — escrow release with profit split
// ---------------------------------------------------------------------------

func (u *UserService) CompleteJob(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}
	var req models.CompleteJobRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}
	if req.JobID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "job_id is required"})
		return
	}

	// Authorization check (performed before DB lookup to prevent probing and unauthenticated DB load)
	resolvedRequester := "internal_service"
	// Empty-secret guard (QA audit Q23): an unconfigured token must never
	// authenticate internal callers even if config.Load() is bypassed.
	isInternal := u.isInternal(r)
	if !isInternal {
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
			requesterToken = req.RequesterToken
		}
		if requesterToken == "" {
			requesterToken = req.RequesterID
		}
		if requesterToken == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "requester_id parameter or Authorization header is required"})
			return
		}
		var err error
		resolvedRequester, err = u.resolveTokenWithRole(r.Context(), requesterToken, "owner", "employee", "user", "customer")
		if err != nil {
			if strings.Contains(err.Error(), "role mismatch") {
				writeRoleMismatch(w, r, err)
				return
			}
			httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
			return
		}
		if u.completeJobLimiter != nil {
			if denied(w, r, u.completeJobLimiter.Decide(resolvedRequester), "too many requests; retry in %.0f seconds") {
				return
			}
		}
	}

	ctx := r.Context()
	job := u.store.GetJob(ctx, req.JobID)
	if job == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}

	if !isInternal {
		if resolvedRequester != job.OwnerID && (job.EmployeeID == "" || resolvedRequester != job.EmployeeID) {
			// #nosec G706 //nolint:gosec -- IDs are from verified JWT tokens and database, log injection not possible
			logsafe.Printf("[TENANT SCOPE BLOCKED] User %s attempted to complete job %s owned by owner %s and employee %s", resolvedRequester, job.ID, job.OwnerID, job.EmployeeID)
			u.ship(r.Context(), "TENANT_SCOPE_BLOCKED", resolvedRequester, job.OwnerID, fmt.Sprintf("attempted to complete job %s", job.ID), u.clientIP(r))
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied: you are not authorized to complete this job"})
			return
		}
	}

	if job.Status == models.JobStatusCompleted {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "job already completed"})
		return
	}
	if job.Status == models.JobStatusCancelled {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "job already cancelled"})
		return
	}
	if job.Status != models.JobStatusActive {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "job must be active to be completed"})
		return
	}

	// ADR-0028: the completion actor for status_history. The requester is
	// always the owner or the assigned employee (checked above); internal
	// service-driven completions record as the system actor.
	completionActorRole := models.ActorRoleOwner
	if resolvedRequester == job.EmployeeID {
		completionActorRole = models.ActorRoleEmployee
	}
	if isInternal {
		completionActorRole = models.ActorRoleSystem
		resolvedRequester = ""
	}

	// Recalculate the amount to release.
	svc := u.store.GetServiceByID(ctx, job.ServiceID)
	if svc == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "service not found for job"})
		return
	}
	dist := job.BookedDistance
	if dist == 0 {
		if job.Destination.Latitude != 0 || job.Destination.Longitude != 0 {
			dist = haversineKm(job.Location.Latitude, job.Location.Longitude, job.Destination.Latitude, job.Destination.Longitude)
		} else if job.AssignedEmployeeLocation != nil {
			// LEGACY FALLBACK — added 2026-09-17 alongside the Destination field
			// (commit 2a3712d). Only reachable for jobs created before that commit,
			// which have no Destination recorded. Safe to delete once no job with
			// Destination == zero-value and status other than completed/cancelled
			// remains in the database — check with a one-off query before removing:
			//   db.jobs.count({ "destination.latitude": 0, "destination.longitude": 0,
			//                    status: { $nin: ["completed", "cancelled"] } })
			// Tracked for removal: see AI_CONTEXT.md backlog.
			dist = haversineKm(job.Location.Latitude, job.Location.Longitude, job.AssignedEmployeeLocation.Latitude, job.AssignedEmployeeLocation.Longitude)
		}
	}
	amount := math.Round((svc.TenantBasePrice+(dist*svc.TenantPricePerKM))*100) / 100
	if job.AgreedPrice != nil && *job.AgreedPrice > 0 {
		amount = *job.AgreedPrice
	}

	if job.PaymentMethod != "cod" && job.LockedEscrowAmount == 0 {
		logsafe.Printf("[SECURITY WARNING] LockedEscrowAmount is 0 for non-COD job %s during CompleteJob. Payout aborted.", job.ID)
		u.ship(ctx, "ESCROW_UNRECORDED", resolvedRequester, job.OwnerID, fmt.Sprintf("CompleteJob aborted: LockedEscrowAmount is 0 for non-COD job %s", job.ID), u.clientIP(r))
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "escrow_amount_unrecorded",
			"message": "This job has no recorded locked escrow amount. Payout aborted for security.",
		})
		return
	}

	// Delivery and Shipping GPS Trail Settlement Reconciliation (ADR-0007 Phase 1)
	var distanceReview *models.DistanceReview
	if svc.Category == "delivery" || svc.Category == "shipping" {
		bookedDist := dist
		var actualDist float64
		pts := make([]models.Location, 0, len(job.Waypoints)+1)
		pts = append(pts, job.Location)
		pts = append(pts, job.Waypoints...)

		for i := 0; i < len(pts)-1; i++ {
			actualDist += haversineKm(pts[i+1].Latitude, pts[i+1].Longitude, pts[i].Latitude, pts[i].Longitude)
		}

		// Under-distance review flag: if actual tracked distance < 70% of booked distance
		if bookedDist > 0 && actualDist < 0.70*bookedDist && job.PaymentMethod == "cod" {
			// COD jobs hold no platform money (ADR-0017): the mismatch never
			// blocks completion. It is recorded as an owner review flag and the
			// job completes through the COD path below with the cash recorded
			// (FIX-COD-RECON).
			logsafe.Printf("[SECURITY WARNING] Tracked distance mismatch for COD job %s: actual %.2f km vs booked %.2f km (< 70%% threshold). Completing with distance review flag.", job.ID, actualDist, bookedDist)
			u.ship(ctx, "TRACKED_DISTANCE_MISMATCH", resolvedRequester, job.OwnerID, fmt.Sprintf("tracked distance mismatch for job %s: actual %.2f km vs booked %.2f km", job.ID, actualDist, bookedDist), u.clientIP(r))
			distanceReview = &models.DistanceReview{
				ActualKm:  math.Round(actualDist*100) / 100,
				BookedKm:  math.Round(bookedDist*100) / 100,
				FlaggedAt: time.Now().UTC(),
				Source:    models.DistanceReviewSourceCompleteJob,
			}
		} else if bookedDist > 0 && actualDist < 0.70*bookedDist {
			logsafe.Printf("[SECURITY WARNING] Tracked distance mismatch for job %s: actual %.2f km vs booked %.2f km (< 70%% threshold). Flagging for manual escrow reconciliation.", job.ID, actualDist, bookedDist)
			u.ship(ctx, "TRACKED_DISTANCE_MISMATCH", resolvedRequester, job.OwnerID, fmt.Sprintf("tracked distance mismatch for job %s: actual %.2f km vs booked %.2f km", job.ID, actualDist, bookedDist), u.clientIP(r))

			note := fmt.Sprintf("tracked_distance_mismatch: actual %.2f km vs booked %.2f km", actualDist, bookedDist)
			if recErr := u.store.UpdateJobReconciliation(ctx, job.ID, models.JobStatusEscrowReconciliationRequired, note, "under_distance_mismatch", job.LockedEscrowAmount, models.JobStatusHistoryEntry{
				Status:    models.JobStatusEscrowReconciliationRequired,
				At:        time.Now().UTC(),
				ActorRole: completionActorRole,
				ActorID:   resolvedRequester,
				Reason:    "tracked distance under 70% of booked (ADR-0007); manual review required",
			}); recErr != nil {
				logsafe.Printf("[ERROR] failed to update reconciliation status for job %s: %v", job.ID, recErr)
				httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to flag job for reconciliation", recErr)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"message":             "job flagged for escrow reconciliation review due to tracked distance mismatch",
				"job_id":              job.ID,
				"status":              string(models.JobStatusEscrowReconciliationRequired),
				"reconciliation_note": note,
				"actual_distance_km":  actualDist,
				"booked_distance_km":  bookedDist,
			})
			return
		}

		// Guaranteed floor payout calculation: max(LockedEscrowAmount, A_actual)
		aActual := math.Round((svc.TenantBasePrice+(actualDist*svc.TenantPricePerKM))*100) / 100
		if job.LockedEscrowAmount > 0 {
			amount = math.Max(job.LockedEscrowAmount, aActual)
		} else {
			amount = math.Max(amount, aActual)
		}
	}

	// Handle COD payment method (pure collection logging per ADR-0017, zero wallet balance mutation)
	if job.PaymentMethod == "cod" {
		if !req.CashCollected {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "action blocked: cash collection must be confirmed (cash_collected: true) for COD jobs",
			})
			return
		}

		// Record the cash actually collected at the door (cent-rounded).
		// Previously only a recomputed price estimate was logged — real
		// collections that differed from the estimate were silently lost.
		cashAmount := amount
		if req.ActualCashAmount > 0 {
			cashAmount = math.Round(req.ActualCashAmount*100) / 100
		}

		completeReason := "COD job completed"
		if distanceReview != nil {
			completeReason = "COD job completed; under-distance review flagged (ADR-0007)"
		}
		if err := u.store.CompleteCODJob(ctx, job.ID, cashAmount, distanceReview, models.JobStatusHistoryEntry{
			Status:    models.JobStatusCompleted,
			At:        time.Now().UTC(),
			ActorRole: completionActorRole,
			ActorID:   resolvedRequester,
			Reason:    completeReason,
		}); err != nil {
			if strings.Contains(err.Error(), "not active") {
				httpx.WriteSafeError(w, r, http.StatusConflict, httpx.ErrCodeConflict, "job already completed or not active", err)
				return
			}
			httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to complete COD job", err)
			return
		}

		if job.EmployeeID != "" {
			_ = u.store.ReleaseCourierLock(ctx, job.OwnerID, job.EmployeeID, job.ID)
		}

		logsafe.Printf("[USER] COD Job %s completed: actual_cash_collected=%.2f logged (0%% platform commission)", job.ID, cashAmount)
		u.notifyCustomerJobDelivered(job)
		resp := map[string]any{
			"message":              "COD job completed and collection recorded (0% platform commission)",
			"job_id":               job.ID,
			"total_amount":         cashAmount,
			"cash_amount_recorded": cashAmount,
			"platform_fee":         0.0,
			"platform_fee_pct":     0.0,
		}
		if distanceReview != nil {
			resp["distance_review"] = distanceReview
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	// Release exactly the amount that was locked for THIS job at booking
	// time. Recomputing from current service pricing (above) is only used for
	// COD logging and ADR-0007 reconciliation math: if the owner repriced the
	// service mid-job, a recomputed release would strand the residual
	// (LockedEscrowAmount - amount) in escrow forever on a completed job.
	// Releasing the exact locked amount both prevents drawing down other
	// jobs' escrow (ADR-0002 wallet isolation) and eliminates stranded funds.
	amount = job.LockedEscrowAmount

	// Release escrow with profit splitting (Non-COD flow). The completion
	// entry rides the same atomic update as the status flip (ADR-0028 §2.3);
	// the redundant UpdateJobStatus(completed) below is entry-free.
	if err := u.store.ReleaseEscrowWithSplit(ctx, job.OwnerID, job.ID, amount, models.JobStatusHistoryEntry{
		Status:    models.JobStatusCompleted,
		At:        time.Now().UTC(),
		ActorRole: completionActorRole,
		ActorID:   resolvedRequester,
		Reason:    "job completed; escrow released",
	}); err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "escrow release failed", err)
		return
	}

	if err := u.store.UpdateJobStatus(ctx, job.ID, models.JobStatusCompleted); err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to complete job", err)
		return
	}

	if job.EmployeeID != "" {
		_ = u.store.ReleaseCourierLock(ctx, job.OwnerID, job.EmployeeID, job.ID)
	}

	// The response must reflect the ACTUAL fund movement. ReleaseEscrowWithSplit
	// credits 100% of the released amount (ADR-0017 zero-commission model);
	// deriving a percentage-based fee/net split from mutable platform_config
	// here previously displayed a phantom fee that was never deducted.
	fee := 0.0
	net := amount

	logsafe.Printf("[USER] Job %s completed: released=%.2f fee=0.00 net_to_tenant=%.2f (zero-commission release)", job.ID, amount, net)
	u.notifyCustomerJobDelivered(job)
	writeJSON(w, http.StatusOK, map[string]any{
		"message": "job completed — escrow released (0% platform commission)",
		"job_id":  job.ID, "total_amount": amount,
		"platform_fee": fee, "platform_fee_pct": 0.0,
		"net_to_tenant": net,
	})
}

// v2PhoneLookup memoizes per-request S2S phone reads for the ADR-0028
// §2.11 contact fields of list rows.
func (u *UserService) v2PhoneLookup(ctx context.Context, cache map[string]string, employeeID string) string {
	if employeeID == "" {
		return ""
	}
	if p, ok := cache[employeeID]; ok {
		return p
	}
	p := u.fetchUserPhone(ctx, employeeID)
	cache[employeeID] = p
	return p
}

// v2CustomerNameLookup memoizes per-request S2S customer name reads for legacy jobs
// in owner job views.
func (u *UserService) v2CustomerNameLookup(ctx context.Context, cache map[string]string, userID string) string {
	if userID == "" {
		return ""
	}
	if name, ok := cache[userID]; ok {
		return name
	}
	name := u.fetchUserName(ctx, userID)
	cache[userID] = name
	return name
}

// v2OwnerDTOWithCourierPhone / v2CustomerDTOWithCourierPhone implement the
// ADR-0028 §2.11 contact window for the job-detail endpoints: CourierPhone
// (the assigned courier's phone via S2S) appears on owner/customer dtos
// only while the job is active; the DTO's omitempty drops it otherwise.
func v2OwnerDTOWithCourierPhone(u *UserService, ctx context.Context, j *models.Job) models.OwnerJobResponse {
	dto := models.NewOwnerJobResponse(j)
	if dto.CustomerName == "" && j.UserID != "" {
		dto.CustomerName = u.fetchUserName(ctx, j.UserID)
	}
	if j.Status == models.JobStatusActive && j.EmployeeID != "" {
		dto.CourierPhone = u.fetchUserPhone(ctx, j.EmployeeID)
	}
	return dto
}

func v2CustomerDTOWithCourierPhone(u *UserService, ctx context.Context, j *models.Job) models.CustomerJobResponse {
	dto := models.NewCustomerJobResponse(j)
	if j.Status == models.JobStatusActive && j.EmployeeID != "" {
		dto.CourierPhone = u.fetchUserPhone(ctx, j.EmployeeID)
	}
	return dto
}

// employeeJobDTO is NewEmployeeJobResponse plus the ADR-0028 §4.1 contact
// fallback: a booking without a recipient ("I am the recipient") names the
// customer instead. The customer's name and phone are added only for the
// assigned courier while the job is active, the same window as
// recipient.phone; an offered courier and finished jobs never get them.
func (u *UserService) employeeJobDTO(ctx context.Context, j *models.Job, courierID string) models.EmployeeJobResponse {
	dto := models.NewEmployeeJobResponse(j, courierID)
	if j == nil || j.Status != models.JobStatusActive || courierID == "" || j.EmployeeID != courierID {
		return dto
	}
	contact := models.JobRecipient{}
	if dto.Recipient != nil {
		contact = *dto.Recipient
	}
	// A named recipient without a phone stays as booked: the customer's
	// number under someone else's name would mislead the courier.
	if contact.Name != "" || contact.Phone != "" {
		return dto
	}
	contact.Name = j.CustomerName
	if contact.Name == "" {
		contact.Name = u.fetchUserName(ctx, j.UserID)
	}
	contact.Phone = u.fetchUserPhone(ctx, j.UserID)
	if contact != (models.JobRecipient{}) {
		dto.Recipient = &contact
	}
	return dto
}

// ---------------------------------------------------------------------------
// GET /users/jobs/get?id=xxx
// ---------------------------------------------------------------------------

func (u *UserService) GetJob(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	// The job ID comes ONLY from `id`. The legacy `user_token` alias must NOT
	// participate in job-ID resolution: clients (e.g. Flutter map hydration)
	// send `?id=<jobID>&user_token=<JWT>`, and preferring user_token looked up
	// the JWT string as a job ID, breaking hydration with 404s.
	id := r.URL.Query().Get("id")
	if id == "" {
		requesterToken := httpx.BearerToken(r)
		if requesterToken == "" {
			// Deprecated fallback: ?requester_token= keeps the shipped mobile
			// app working (removal date TBD). Prefer Authorization: Bearer.
			requesterToken = r.URL.Query().Get("requester_token")
		}
		if requesterToken == "" {
			requesterToken = r.URL.Query().Get("requester_id")
		}
		if requesterToken == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id or requester_id parameter is required"})
			return
		}
		resolvedRequester, err := u.resolveTokenWithRole(r.Context(), requesterToken, "employee")
		if err != nil {
			if strings.Contains(err.Error(), "role mismatch") {
				writeRoleMismatch(w, r, err)
				return
			}
			httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
			return
		}
		// Check if a client-supplied employee_id query param exists, and validate it matches resolvedRequester
		clientEmployeeID := r.URL.Query().Get("employee_id")
		if clientEmployeeID != "" && clientEmployeeID != resolvedRequester {
			// #nosec G706 //nolint:gosec -- employee ID is sanitized, resolvedRequester is from verified JWT claims, log injection not possible
			logsafe.Printf("[IDOR DETECTED] Requester %s tried to query jobs for employee %s", resolvedRequester, strings.ReplaceAll(strings.ReplaceAll(clientEmployeeID, "\n", " "), "\r", " "))
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied: you are not authorized to view jobs for this employee"})
			return
		}
		jobs, err := u.store.GetJobsByEmployee(r.Context(), resolvedRequester)
		if err != nil {
			httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal server error", err)
			return
		}
		filtered := make([]models.EmployeeJobResponse, 0, len(jobs))
		for _, j := range jobs {
			if j.Status == models.JobStatusPendingDispatch {
				if u.checkCascadeOfferExpiry(r.Context(), j) {
					refreshed := u.store.GetJob(r.Context(), j.ID)
					if refreshed != nil && refreshed.Status == models.JobStatusPendingDispatch && refreshed.CurrentOfferedEmployeeID == resolvedRequester {
						filtered = append(filtered, u.employeeJobDTO(r.Context(), refreshed, resolvedRequester))
					}
					continue
				}
			}
			filtered = append(filtered, u.employeeJobDTO(r.Context(), j, resolvedRequester))
		}
		writeJSON(w, http.StatusOK, filtered)
		return
	}
	// 1. Internal caller check: a service whose verified mTLS certificate name
	// is in INTERNAL_CALLERS (the gateway never is). Chat reads jobs this way.
	isInternal := u.isInternal(r)

	var (
		resolvedRequester string
		requesterRole     string
	)
	if !isInternal {
		// External client check: require requester authorization BEFORE querying DB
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
			requesterToken = r.URL.Query().Get("user_token")
		}
		if requesterToken == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "requester_id parameter or Authorization header is required"})
			return
		}
		claims, err := u.resolveClaims(r.Context(), requesterToken)
		if err != nil {
			if strings.Contains(err.Error(), "role mismatch") {
				writeRoleMismatch(w, r, err)
				return
			}
			httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
			return
		}
		if claims.Role != "owner" && claims.Role != "employee" && claims.Role != "user" && claims.Role != "customer" {
			writeRoleMismatch(w, r, fmt.Errorf("role mismatch: claim role %q not in allowed roles [owner employee user customer]", claims.Role))
			return
		}
		resolvedRequester = claims.UserID
		requesterRole = claims.Role
	}

	ctx := r.Context()
	job := u.store.GetJob(ctx, id)
	if job == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}

	u.checkLazyPriceProposalExpiry(ctx, job)
	if u.checkCascadeOfferExpiry(ctx, job) {
		job = u.store.GetJob(ctx, id)
	}
	if u.checkLazyCancellationRequestExpiry(ctx, job) {
		job = u.store.GetJob(ctx, id)
	}

	if isInternal {
		writeJSON(w, http.StatusOK, job)
		return
	}

	isOfferedCourier := job.Status == models.JobStatusPendingDispatch && job.CurrentOfferedEmployeeID != "" && resolvedRequester == job.CurrentOfferedEmployeeID
	isAuthorized := resolvedRequester == job.OwnerID || resolvedRequester == job.UserID || (job.EmployeeID != "" && resolvedRequester == job.EmployeeID) || isOfferedCourier

	if !isAuthorized {
		// #nosec G706 //nolint:gosec -- IDs are from verified JWT tokens and database, log injection not possible
		logsafe.Printf("[TENANT SCOPE BLOCKED] User %s attempted to access job %s owned by owner %s, employee %s, user %s", resolvedRequester, job.ID, job.OwnerID, job.EmployeeID, job.UserID)
		u.ship(r.Context(), "TENANT_SCOPE_BLOCKED", resolvedRequester, job.OwnerID, fmt.Sprintf("attempted to access job %s", job.ID), u.clientIP(r))
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied: you are not authorized to view this job"})
		return
	}

	if requesterRole == "owner" && resolvedRequester == job.OwnerID {
		writeJSON(w, http.StatusOK, v2OwnerDTOWithCourierPhone(u, ctx, job))
		return
	}
	if (requesterRole == "user" || requesterRole == "customer") && resolvedRequester == job.UserID {
		writeJSON(w, http.StatusOK, v2CustomerDTOWithCourierPhone(u, ctx, job))
		return
	}
	if requesterRole == "employee" && ((job.EmployeeID != "" && resolvedRequester == job.EmployeeID) || isOfferedCourier) {
		writeJSON(w, http.StatusOK, u.employeeJobDTO(ctx, job, resolvedRequester))
		return
	}

	// Fallback to relationship matching if token role did not strictly disambiguate
	if resolvedRequester == job.OwnerID {
		writeJSON(w, http.StatusOK, v2OwnerDTOWithCourierPhone(u, ctx, job))
		return
	}
	if resolvedRequester == job.UserID {
		writeJSON(w, http.StatusOK, v2CustomerDTOWithCourierPhone(u, ctx, job))
		return
	}
	if (job.EmployeeID != "" && resolvedRequester == job.EmployeeID) || isOfferedCourier {
		writeJSON(w, http.StatusOK, u.employeeJobDTO(ctx, job, resolvedRequester))
		return
	}
}

// ---------------------------------------------------------------------------
// GET /users/jobs/owner
// ---------------------------------------------------------------------------

func (u *UserService) GetOwnerJobs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	requesterToken := r.Header.Get("Authorization")
	if strings.HasPrefix(requesterToken, "Bearer ") {
		requesterToken = strings.TrimPrefix(requesterToken, "Bearer ")
	}
	if requesterToken == "" {
		requesterToken = r.URL.Query().Get("owner_token")
	}
	if requesterToken == "" {
		requesterToken = r.URL.Query().Get("requester_token")
	}
	if requesterToken == "" {
		requesterToken = r.URL.Query().Get("requester_id")
	}
	if requesterToken == "" {
		requesterToken = r.URL.Query().Get("owner_id")
	}
	if requesterToken == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "owner token required"})
		return
	}

	claims, err := u.resolveClaims(r.Context(), requesterToken)
	if err != nil {
		if strings.Contains(err.Error(), "role mismatch") {
			writeRoleMismatch(w, r, err)
			return
		}
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
		return
	}
	resolvedOwnerID := claims.UserID

	// Enforce IDOR matching if client explicitly provided an owner_id parameter
	clientOwnerID := r.URL.Query().Get("owner_id")
	if clientOwnerID != "" && clientOwnerID != resolvedOwnerID {
		// #nosec G706 //nolint:gosec -- IDs are sanitized from claims/query, log injection not possible
		logsafe.Printf("[IDOR DETECTED] Requester %s tried to query owner jobs for %s", resolvedOwnerID, strings.ReplaceAll(strings.ReplaceAll(clientOwnerID, "\n", " "), "\r", " "))
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied: you are not authorized to view jobs for this owner"})
		return
	}

	// Verify owner role
	if claims.Role != "owner" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied: owner role required"})
		return
	}

	// Identity-based rate limiting (60 req/min)
	rateKey := "jobs_owner:" + resolvedOwnerID
	if denied(w, r, u.ownerJobsLimiter.Decide(rateKey), "too many requests, locked out for %.0f seconds") {
		return
	}

	jobs, err := u.store.GetJobsByOwner(r.Context(), resolvedOwnerID)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal server error", err)
		return
	}

	activeOnly := r.URL.Query().Get("active_only") == "true" || r.URL.Query().Get("filter") == "active"
	resps := make([]models.OwnerJobResponse, 0, len(jobs))
	now := time.Now()
	phoneCache := map[string]string{}
	nameCache := map[string]string{}
	for _, j := range jobs {
		if activeOnly {
			isActiveStatus := j.Status == models.JobStatusActive
			isRecentlyUpdated := !j.UpdatedAt.IsZero() && now.Sub(j.UpdatedAt) <= 15*time.Minute
			if !isActiveStatus && !isRecentlyUpdated {
				continue
			}
		}
		dto := models.NewOwnerJobResponse(j)
		if dto.CustomerName == "" && j.UserID != "" {
			dto.CustomerName = u.v2CustomerNameLookup(r.Context(), nameCache, j.UserID)
		}
		if j.Status == models.JobStatusActive && j.EmployeeID != "" {
			dto.CourierPhone = u.v2PhoneLookup(r.Context(), phoneCache, j.EmployeeID)
		}
		resps = append(resps, dto)
	}
	writeJSON(w, http.StatusOK, resps)
}

// ---------------------------------------------------------------------------
// GET /users/jobs/mine
// ---------------------------------------------------------------------------

func (u *UserService) GetCustomerJobs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	requesterToken := r.Header.Get("Authorization")
	if strings.HasPrefix(requesterToken, "Bearer ") {
		requesterToken = strings.TrimPrefix(requesterToken, "Bearer ")
	}
	if requesterToken == "" {
		requesterToken = r.URL.Query().Get("customer_token")
	}
	if requesterToken == "" {
		requesterToken = r.URL.Query().Get("user_token")
	}
	if requesterToken == "" {
		requesterToken = r.URL.Query().Get("requester_token")
	}
	if requesterToken == "" {
		requesterToken = r.URL.Query().Get("requester_id")
	}
	if requesterToken == "" {
		requesterToken = r.URL.Query().Get("user_id")
	}
	if requesterToken == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "user token required"})
		return
	}

	claims, err := u.resolveClaims(r.Context(), requesterToken)
	if err != nil {
		if strings.Contains(err.Error(), "role mismatch") {
			writeRoleMismatch(w, r, err)
			return
		}
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
		return
	}
	resolvedCustomerID := claims.UserID

	// Enforce IDOR matching if client explicitly provided a user_id parameter
	clientUserID := r.URL.Query().Get("user_id")
	if clientUserID != "" && clientUserID != resolvedCustomerID {
		// #nosec G706 //nolint:gosec -- IDs are sanitized from claims/query, log injection not possible
		logsafe.Printf("[IDOR DETECTED] Requester %s tried to query customer jobs for %s", resolvedCustomerID, strings.ReplaceAll(strings.ReplaceAll(clientUserID, "\n", " "), "\r", " "))
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied: you are not authorized to view jobs for this user"})
		return
	}

	// Verify customer role. JWTs are issued with either "user" or "customer"
	// for customer identities depending on flow; accept both aliases.
	if claims.Role != "user" && claims.Role != "customer" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied: customer role required"})
		return
	}

	// Identity-based rate limiting (60 req/min)
	rateKey := "jobs_customer:" + resolvedCustomerID
	if denied(w, r, u.customerJobsLimiter.Decide(rateKey), "too many requests, locked out for %.0f seconds") {
		return
	}

	jobs, err := u.store.GetJobsByCustomer(r.Context(), resolvedCustomerID)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal server error", err)
		return
	}

	resps := make([]models.CustomerJobResponse, 0, len(jobs))
	phoneCache := map[string]string{}
	for _, j := range jobs {
		dto := models.NewCustomerJobResponse(j)
		if j.Status == models.JobStatusActive && j.EmployeeID != "" {
			dto.CourierPhone = u.v2PhoneLookup(r.Context(), phoneCache, j.EmployeeID)
		}
		resps = append(resps, dto)
	}
	writeJSON(w, http.StatusOK, resps)
}

// ---------------------------------------------------------------------------
// POST /users/jobs/location/update
// ---------------------------------------------------------------------------

func (u *UserService) UpdateJobLocation(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}

	var req struct {
		JobID          string  `json:"job_id"`
		RequesterID    string  `json:"requester_id"`
		RequesterToken string  `json:"requester_token"`
		Latitude       float64 `json:"latitude"`
		Longitude      float64 `json:"longitude"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}

	if req.RequesterToken != "" {
		req.RequesterID = req.RequesterToken
	}

	if req.JobID == "" || req.RequesterID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "job_id and requester_id are required"})
		return
	}

	// Authentication MUST precede the throttle reservation: reserving the
	// per-job Redis slot before verifying the caller let any unauthenticated
	// party holding a job ID continuously claim the reservation window,
	// starving the assigned employee's legitimate updates with 429s.
	resolvedRequester, err := u.resolveTokenWithRole(r.Context(), req.RequesterID, "employee", "owner")
	if err != nil {
		if strings.Contains(err.Error(), "role mismatch") {
			writeRoleMismatch(w, r, err)
			return
		}
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
		return
	}

	// --- ATOMIC THROTTLE RESERVATION (ENTRY GUARD) ---
	now := time.Now()
	nowMs := now.UnixNano() / int64(time.Millisecond)

	clearInFlight := func() { u.releaseLocation(req.JobID) }

	var lastTime time.Time
	var exists bool

	code, lastUpdateMs, err := u.reserveLocation(r.Context(), req.JobID, nowMs)
	if err != nil {
		logsafe.Printf("[SECURITY CRITICAL] limiter error in UpdateJobLocation throttle check (FAIL CLOSED): %v for job %s", err, req.JobID)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":   "internal_error",
			"message": "failed to process location update throttle check",
		})
		return
	}
	switch code {
	case locationInFlight:
		writeJSON(w, http.StatusTooManyRequests, map[string]string{
			"error":   "too_many_requests",
			"message": "Location update is already in progress for this job.",
		})
		return
	case locationTooSoon:
		writeJSON(w, http.StatusTooManyRequests, map[string]string{
			"error":   "too_many_requests",
			"message": fmt.Sprintf("Too many location updates. Minimum interval is %.0f seconds.", MinLocationUpdateInterval.Seconds()),
		})
		return
	}
	if lastUpdateMs > 0 {
		exists = true
		lastTime = time.Unix(0, lastUpdateMs*int64(time.Millisecond))
	}

	if !isValidCoordinate(req.Latitude, req.Longitude) {
		clearInFlight()
		logsafe.Printf("[SECURITY WARNING] Invalid coordinates detected for job %s: lat=%.6f, lon=%.6f", req.JobID, req.Latitude, req.Longitude)
		ctx := r.Context()
		var ownerID string
		if job := u.store.GetJob(ctx, req.JobID); job != nil {
			ownerID = job.OwnerID
		}
		u.ship(ctx, "INVALID_COORDINATES_DETECTED", resolvedRequester, ownerID, fmt.Sprintf("location update rejected for job %s: coordinates out of range (lat=%.6f, lon=%.6f)", req.JobID, req.Latitude, req.Longitude), u.clientIP(r))
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "invalid_coordinates",
			"message": "Latitude must be between -90 and 90, and Longitude must be between -180 and 180",
		})
		return
	}

	ctx := r.Context()
	job := u.store.GetJob(ctx, req.JobID)
	if job == nil {
		clearInFlight()
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}

	if job.EmployeeID == "" || resolvedRequester != job.EmployeeID {
		clearInFlight()
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied: only the assigned employee can push location updates"})
		return
	}

	if job.Status != models.JobStatusActive {
		clearInFlight()
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "action blocked: job is not active"})
		return
	}

	// Membership tier gating
	if err := u.requireTier(ctx, job.OwnerID, models.PlanPaid); err != nil {
		clearInFlight()
		if errors.Is(err, ErrUpgradeRequired) {
			u.ship(ctx, "UPGRADE_REQUIRED", resolvedRequester, job.OwnerID, fmt.Sprintf("location update rejected for job %s, paid subscription required", job.ID), u.clientIP(r))
			writeJSON(w, http.StatusPaymentRequired, map[string]string{
				"error":   "upgrade_required",
				"message": "Live location tracking requires a paid subscription.",
			})
			return
		}
		logsafe.Printf("[USER] Subscription verification failed for owner %s: %v", job.OwnerID, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":   "internal_error",
			"message": "could not verify subscription status",
		})
		return
	}

	// Shared rejection helper for implausible speed check failures
	rejectImplausibleSpeed := func(speed float64, checkType string) {
		clearInFlight()

		logsafe.Printf("[SECURITY WARNING] Implausible %s speed detected for job %s: %.2f km/h", checkType, job.ID, speed)
		u.ship(ctx, "IMPLAUSIBLE_SPEED_DETECTED", resolvedRequester, job.OwnerID, fmt.Sprintf("location update rejected for job %s: %s speed %.2f km/h exceeds limit", job.ID, checkType, speed), u.clientIP(r))
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "implausible_speed",
			"message": "Location update rejected: implausible speed detected.",
		})
	}

	// 1. Per-step speed/plausibility check
	prevLat := job.Location.Latitude
	prevLon := job.Location.Longitude
	if job.CurrentLocation != nil {
		prevLat = job.CurrentLocation.Latitude
		prevLon = job.CurrentLocation.Longitude
	}

	dist := haversineKm(req.Latitude, req.Longitude, prevLat, prevLon)
	if !exists {
		lastTime = job.CreatedAt
	}
	timeDiff := now.Sub(lastTime)
	hours := timeDiff.Hours()
	if hours > 0 && dist > 0.001 {
		speed := dist / hours
		if speed > MaxReasonableSpeedKmh {
			rejectImplausibleSpeed(speed, "step")
			return
		}
	}

	// 2. Cumulative route speed check (sum of Haversine distances across all waypoints)
	var cumDist float64
	pts := make([]models.Location, 0, len(job.Waypoints)+2)
	pts = append(pts, job.Location)
	pts = append(pts, job.Waypoints...)
	pts = append(pts, models.Location{Latitude: req.Latitude, Longitude: req.Longitude})

	for i := 0; i < len(pts)-1; i++ {
		cumDist += haversineKm(pts[i+1].Latitude, pts[i+1].Longitude, pts[i].Latitude, pts[i].Longitude)
	}

	totalTimeDiff := now.Sub(job.CreatedAt)
	totalHours := totalTimeDiff.Hours()
	if totalHours > 0 && cumDist > 0.001 {
		cumSpeed := cumDist / totalHours
		if cumSpeed > MaxReasonableSpeedKmh {
			rejectImplausibleSpeed(cumSpeed, "cumulative")
			return
		}
	}

	// Call the test hook if configured
	if u.updateJobLocationBeforeWriteHook != nil {
		u.updateJobLocationBeforeWriteHook(ctx)
	}

	// Update in the store
	if err := u.store.UpdateJobLocation(ctx, req.JobID, req.Latitude, req.Longitude); err != nil {
		clearInFlight()

		logsafe.Printf("[USER] Failed to update location for job %s: %v", req.JobID, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":   "internal_error",
			"message": "failed to update location",
		})
		return
	}

	_ = u.store.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
		TenantID:   job.OwnerID,
		EmployeeID: job.EmployeeID,
		Latitude:   req.Latitude,
		Longitude:  req.Longitude,
		UpdatedAt:  now,
	})

	// Commit the real timestamp and release the reservation
	u.commitLocation(job.ID, nowMs)

	// Call chat-service to broadcast to BOTH job and fleet channels
	go func() {
		channels := []string{"job:" + job.ID}
		if job.OwnerID != "" {
			channels = append(channels, "fleet:"+job.OwnerID)
		}

		broadcastURL := fmt.Sprintf("%s/chat/internal/broadcast-location", u.chatServiceURL)
		for _, ch := range channels {
			payload := map[string]any{
				"channel":     ch,
				"latitude":    req.Latitude,
				"longitude":   req.Longitude,
				"employee_id": job.EmployeeID,
			}
			bodyBytes, err := json.Marshal(payload)
			if err != nil {
				logsafe.Printf("[USER] Location broadcast error (marshal) for channel %s: %v", ch, err)
				continue
			}

			// #nosec G704 //nolint:gosec -- broadcastURL is constructed from internal service config
			broadcastReq, err := http.NewRequest("POST", broadcastURL, bytes.NewReader(bodyBytes))
			if err != nil {
				logsafe.Printf("[USER] Location broadcast error (request build) for channel %s: %v", ch, err)
				continue
			}
			broadcastReq.Header.Set("Content-Type", "application/json")

			resp, err := u.chatClient.Do(broadcastReq)
			if err != nil {
				logsafe.Printf("[USER] Location broadcast error (call chat-service) for channel %s: %v", ch, err)
				continue
			}
			_ = resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				logsafe.Printf("[USER] Location broadcast failed for channel %s with status %d", ch, resp.StatusCode)
			}
		}
	}()

	writeJSON(w, http.StatusOK, map[string]string{"status": "success", "message": "location updated"})
}

// ---------------------------------------------------------------------------
// POST /users/employee/location — Employee standalone availability location ping
// ---------------------------------------------------------------------------

func (u *UserService) UpdateEmployeeLocation(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}

	var req models.EmployeeLocationPingRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}

	tokenStr := req.RequesterToken
	if tokenStr == "" {
		tokenStr = req.RequesterID
	}
	if tokenStr == "" {
		authHeader := r.Header.Get("Authorization")
		if strings.HasPrefix(authHeader, "Bearer ") {
			tokenStr = strings.TrimPrefix(authHeader, "Bearer ")
		}
	}
	if tokenStr == "" {
		tokenStr = r.Header.Get("X-Requester-Token")
	}

	if tokenStr == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing employee token"})
		return
	}

	claims, err := u.resolveClaims(r.Context(), tokenStr)
	if err != nil {
		if strings.Contains(err.Error(), "role mismatch") {
			writeRoleMismatch(w, r, err)
			return
		}
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
		return
	}

	if claims.Role != "employee" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "only employees can report availability location"})
		return
	}

	employeeID := claims.UserID
	tenantID := claims.TenantID
	if tenantID == "" {
		tenantID = employeeID
	}

	// F-04: Verify employee assignment and ensure the tenant owner is active and not suspended
	validAssignment, err := u.verifyEmployeeAssignment(employeeID, tenantID)
	if err != nil {
		if errors.Is(err, ErrServiceUnavailable) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error":   "service_unavailable",
				"message": "Authentication service is temporarily unavailable. Please try again later.",
			})
			return
		}
		httpx.WriteSafeError(w, r, http.StatusForbidden, httpx.ErrCodeUnauthorized, "employee verification failed", err)
		return
	}
	if !validAssignment {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "employee is not assigned to an active tenant or tenant is suspended"})
		return
	}

	if !isValidCoordinate(req.Latitude, req.Longitude) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "invalid_coordinates",
			"message": "Latitude must be between -90 and 90, and Longitude must be between -180 and 180",
		})
		return
	}

	now := time.Now().UTC()
	nowMs := now.UnixNano() / int64(time.Millisecond)

	clearInFlight := func() { u.releaseLocation("emp:" + employeeID) }

	var lastTime time.Time
	var exists bool

	code, lastUpdateMs, err := u.reserveLocation(r.Context(), "emp:"+employeeID, nowMs)
	if err != nil {
		logsafe.Printf("[SECURITY CRITICAL] limiter error in UpdateEmployeeLocation throttle check: %v for emp %s", err, employeeID)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":   "internal_error",
			"message": "failed to process location update throttle check",
		})
		return
	}
	switch code {
	case locationInFlight:
		writeJSON(w, http.StatusTooManyRequests, map[string]string{
			"error":   "too_many_requests",
			"message": "Location update is already in progress.",
		})
		return
	case locationTooSoon:
		writeJSON(w, http.StatusTooManyRequests, map[string]string{
			"error":   "too_many_requests",
			"message": fmt.Sprintf("Too many location updates. Minimum interval is %.0f seconds.", MinLocationUpdateInterval.Seconds()),
		})
		return
	}
	if lastUpdateMs > 0 {
		exists = true
		lastTime = time.Unix(0, lastUpdateMs*int64(time.Millisecond))
	}

	// Speed plausibility check against previous known location
	prevLoc, err := u.store.GetEmployeeLocation(r.Context(), tenantID, employeeID)
	if err != nil {
		clearInFlight()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to query prior location"})
		return
	}

	if prevLoc != nil {
		dist := haversineKm(req.Latitude, req.Longitude, prevLoc.Latitude, prevLoc.Longitude)
		checkTime := prevLoc.UpdatedAt
		if exists && lastTime.After(checkTime) {
			checkTime = lastTime
		}
		timeDiff := now.Sub(checkTime)
		hours := timeDiff.Hours()
		if hours > 0 && dist > 0.001 {
			speed := dist / hours
			if speed > MaxReasonableSpeedKmh {
				clearInFlight()
				logsafe.Printf("[SECURITY WARNING] Implausible employee speed detected for %s: %.2f km/h", employeeID, speed)
				writeJSON(w, http.StatusBadRequest, map[string]string{
					"error":   "implausible_speed",
					"message": "Location update rejected: implausible speed detected.",
				})
				return
			}
		}
	}

	locRecord := &models.EmployeeLocation{
		TenantID:   tenantID,
		EmployeeID: employeeID,
		Latitude:   req.Latitude,
		Longitude:  req.Longitude,
		UpdatedAt:  now,
	}

	if err := u.store.UpsertEmployeeLocation(r.Context(), locRecord); err != nil {
		clearInFlight()
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to persist location", err)
		return
	}

	u.commitLocation("emp:"+employeeID, nowMs)

	// Call chat-service to broadcast to fleet channel so owners see available employees in real-time
	go func() {
		channel := "fleet:" + tenantID
		broadcastURL := fmt.Sprintf("%s/chat/internal/broadcast-location", u.chatServiceURL)
		payload := map[string]any{
			"channel":     channel,
			"latitude":    req.Latitude,
			"longitude":   req.Longitude,
			"employee_id": employeeID,
		}
		bodyBytes, err := json.Marshal(payload)
		if err != nil {
			logsafe.Printf("[USER] Employee location broadcast error (marshal) for channel %s: %v", channel, err)
			return
		}

		// #nosec G704 //nolint:gosec -- broadcastURL is constructed from internal service config
		broadcastReq, err := http.NewRequest("POST", broadcastURL, bytes.NewReader(bodyBytes))
		if err != nil {
			logsafe.Printf("[USER] Employee location broadcast error (request build) for channel %s: %v", channel, err)
			return
		}
		broadcastReq.Header.Set("Content-Type", "application/json")

		resp, err := u.chatClient.Do(broadcastReq)
		if err != nil {
			logsafe.Printf("[USER] Employee location broadcast error (call chat-service) for channel %s: %v", channel, err)
			return
		}
		_ = resp.Body.Close()
	}()

	writeJSON(w, http.StatusOK, map[string]any{
		"status":    "success",
		"message":   "employee location updated",
		"latitude":  req.Latitude,
		"longitude": req.Longitude,
	})
}

// GetAvailableEmployees returns active, available employees reporting within EmployeeLocationFreshnessWindow.
// GET /users/employees/available
func (u *UserService) GetAvailableEmployees(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use GET"})
		return
	}

	clientIP := u.clientIP(r)
	if u.availableEmployeesLimiter != nil {
		if denied(w, r, u.availableEmployeesLimiter.Decide(clientIP), "too many requests. Please try again in %.0f seconds.") {
			return
		}
	}

	isInternal := u.isInternal(r)

	var targetTenantID string
	// A customer may name any tenant, so a customer only learns roughly where
	// couriers are, never which courier.
	coarse := false

	if isInternal {
		targetTenantID = r.URL.Query().Get("tenant_id")
		if targetTenantID == "" {
			targetTenantID = r.URL.Query().Get("owner_id")
		}
		if targetTenantID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id is required"})
			return
		}
	} else {
		tokenStr := ""
		authHeader := r.Header.Get("Authorization")
		if strings.HasPrefix(authHeader, "Bearer ") {
			tokenStr = strings.TrimPrefix(authHeader, "Bearer ")
		} else if strings.HasPrefix(authHeader, "bearer ") {
			tokenStr = strings.TrimPrefix(authHeader, "bearer ")
		}
		if tokenStr == "" {
			tokenStr = r.URL.Query().Get("owner_token")
		}
		if tokenStr == "" {
			tokenStr = r.URL.Query().Get("requester_token")
		}
		if tokenStr == "" {
			tokenStr = r.URL.Query().Get("token")
		}
		if tokenStr == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authorization token required"})
			return
		}

		claims, err := u.resolveClaims(r.Context(), tokenStr)
		if err != nil {
			if strings.Contains(err.Error(), "role mismatch") {
				writeRoleMismatch(w, r, err)
				return
			}
			httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
			return
		}

		switch claims.Role {
		case "owner":
			ownerTenantID := claims.TenantID
			if ownerTenantID == "" {
				ownerTenantID = claims.UserID
			}
			clientTenantID := r.URL.Query().Get("tenant_id")
			if clientTenantID == "" {
				clientTenantID = r.URL.Query().Get("owner_id")
			}
			if clientTenantID != "" && clientTenantID != ownerTenantID {
				// #nosec G706 //nolint:gosec -- IDs are sanitized from claims/query, log injection not possible
				logsafe.Printf("[IDOR DETECTED] Owner %s attempted to view available employees for tenant %s", ownerTenantID, strings.ReplaceAll(strings.ReplaceAll(clientTenantID, "\n", " "), "\r", " "))
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied: you are not authorized to view employees for this tenant"})
				return
			}
			targetTenantID = ownerTenantID

		case "employee":
			empTenantID := claims.TenantID
			if empTenantID == "" {
				empTenantID = claims.UserID
			}
			targetTenantID = empTenantID

		case "user", "customer":
			clientTenantID := r.URL.Query().Get("tenant_id")
			if clientTenantID == "" {
				clientTenantID = r.URL.Query().Get("owner_id")
			}
			if clientTenantID == "" {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id is required"})
				return
			}
			targetTenantID = clientTenantID
			coarse = true

		default:
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied: invalid role"})
			return
		}
	}

	ctx := r.Context()
	locations, err := u.store.GetFreshEmployeeLocations(ctx, targetTenantID, EmployeeLocationFreshnessWindow)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to query employee locations", err)
		return
	}
	if locations == nil {
		locations = []models.EmployeeLocation{}
	}
	if coarse {
		locations = coarseLocations(locations)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"count":     len(locations),
		"tenant_id": targetTenantID,
		"employees": locations,
	})
}

// coarseLocations is what a customer sees of a tenant's available couriers:
// the same list shape without courier and job ids, positions rounded to 0.01
// degree (about 1 km) and times to the minute. The result is ordered by
// position, so the order does not tell couriers apart between two calls.
func coarseLocations(in []models.EmployeeLocation) []models.EmployeeLocation {
	round := func(deg float64) float64 { return math.Round(deg*100) / 100 }
	out := make([]models.EmployeeLocation, len(in))
	for i, l := range in {
		out[i] = models.EmployeeLocation{
			TenantID: l.TenantID, Latitude: round(l.Latitude), Longitude: round(l.Longitude),
			UpdatedAt: l.UpdatedAt.Truncate(time.Minute),
		}
	}
	slices.SortFunc(out, func(a, b models.EmployeeLocation) int {
		return cmp.Or(cmp.Compare(a.Latitude, b.Latitude), cmp.Compare(a.Longitude, b.Longitude), a.UpdatedAt.Compare(b.UpdatedAt))
	})
	return out
}

type jobOfferActionRequest struct {
	JobID          string `json:"job_id"`
	RequesterID    string `json:"requester_id,omitempty"`
	RequesterToken string `json:"requester_token,omitempty"`
	EmployeeToken  string `json:"employee_token,omitempty"`
}

// AcceptJobOffer handles courier acceptance of an active sequential dispatch offer.
func (u *UserService) AcceptJobOffer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}

	requesterToken := r.Header.Get("Authorization")
	if strings.HasPrefix(requesterToken, "Bearer ") {
		requesterToken = strings.TrimPrefix(requesterToken, "Bearer ")
	}
	if requesterToken == "" {
		requesterToken = r.URL.Query().Get("requester_token")
	}
	if requesterToken == "" {
		requesterToken = r.URL.Query().Get("employee_token")
	}

	var req jobOfferActionRequest
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
	}
	if requesterToken == "" {
		requesterToken = req.RequesterToken
	}
	if requesterToken == "" {
		requesterToken = req.EmployeeToken
	}
	if requesterToken == "" {
		requesterToken = req.RequesterID
	}
	if requesterToken == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "employee token is required"})
		return
	}

	callerID, err := u.resolveTokenWithRole(r.Context(), requesterToken, "employee")
	if err != nil {
		if strings.Contains(err.Error(), "role mismatch") {
			writeRoleMismatch(w, r, err)
			return
		}
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
		return
	}

	jobID := r.PathValue("id")
	if jobID == "" {
		p := strings.TrimPrefix(r.URL.Path, "/users/employee/jobs/")
		if strings.HasSuffix(p, "/accept") {
			jobID = strings.TrimSuffix(p, "/accept")
		}
	}
	if jobID == "" {
		jobID = req.JobID
	}
	if jobID == "" {
		jobID = r.URL.Query().Get("id")
	}
	if jobID == "" {
		jobID = r.URL.Query().Get("job_id")
	}
	if jobID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "job_id is required"})
		return
	}

	ctx := r.Context()
	job := u.store.GetJob(ctx, jobID)
	if job == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}

	if job.Status != models.JobStatusPendingDispatch {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error":   "job_state_changed",
			"message": "job is no longer in pending_dispatch",
		})
		return
	}

	if job.CurrentOfferedEmployeeID != callerID {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error":   "access_denied",
			"message": "this job offer is not addressed to you",
		})
		return
	}

	now := time.Now().UTC()
	// Deterministic boundary check: accept after expiry fails and cascades
	if job.OfferExpiresAt != nil && !now.Before(*job.OfferExpiresAt) {
		_ = u.advanceCascade(ctx, job, "offer expired; re-offering to next courier", models.ActorRoleSystem, "")
		writeJSON(w, http.StatusConflict, map[string]string{
			"error":   "offer_expired",
			"message": "the 60-second offer window has expired",
		})
		return
	}

	empLoc, err := u.store.GetEmployeeLocation(ctx, job.OwnerID, callerID)
	if err != nil || empLoc == nil || now.Sub(empLoc.UpdatedAt) > EmployeeLocationFreshnessWindow {
		_ = u.advanceCascade(ctx, job, "courier location stale; re-offering to next courier", models.ActorRoleSystem, "")
		writeJSON(w, http.StatusConflict, map[string]string{
			"error":   "location_stale",
			"message": "courier location is stale (> 5 minutes without a ping); offer invalidated",
		})
		return
	}

	existingJobs, err := u.store.GetJobsByEmployee(ctx, callerID)
	if err == nil {
		for _, ej := range existingJobs {
			if ej.ID != job.ID && (ej.Status == models.JobStatusActive || ej.Status == models.JobStatusAwaitingPriceResponse || ej.Status == models.JobStatusEscrowReconciliationRequired) {
				_ = u.advanceCascade(ctx, job, "courier busy with another job; re-offering", models.ActorRoleSystem, "")
				writeJSON(w, http.StatusConflict, map[string]string{
					"error":   "courier_busy",
					"message": "courier already has an active job; offer invalidated",
				})
				return
			}
		}
	}

	// F-02: Atomically acquire courier-busy lock to prevent concurrent double-accepts
	acquired, err := u.store.TryAcquireCourierLock(ctx, job.OwnerID, callerID, job.ID)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to acquire courier lock", err)
		return
	}
	if !acquired {
		_ = u.advanceCascade(ctx, job, "courier busy; re-offering", models.ActorRoleSystem, "")
		writeJSON(w, http.StatusConflict, map[string]string{
			"error":   "courier_busy",
			"message": "courier already has an active job; offer invalidated",
		})
		return
	}

	svc := u.store.GetServiceByID(ctx, job.ServiceID)
	if svc == nil {
		_ = u.store.ReleaseCourierLock(ctx, job.OwnerID, callerID, job.ID)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "service not found"})
		return
	}

	tp := u.priceTrip(ctx, svc, job.Location, job.Destination)
	dist := tp.DistanceKM
	finalPrice := tp.Price
	distCopy := tp.DistanceKM
	durCopy := tp.DurationMin
	assignedLoc := models.Location{Latitude: empLoc.Latitude, Longitude: empLoc.Longitude}

	isTransport := svc.Category == "transport"
	var nextStatus models.JobStatus
	var suggestedPrice *float64
	var escrowToLock float64

	if isTransport {
		nextStatus = models.JobStatusAwaitingPriceResponse
		sp := finalPrice
		suggestedPrice = &sp
	} else {
		nextStatus = models.JobStatusActive
		if job.PaymentMethod != "cod" {
			escrowToLock = finalPrice
		}
	}

	if escrowToLock > 0 {
		if err := u.store.LockEscrow(ctx, job.OwnerID, job.ID, escrowToLock); err != nil {
			// #nosec G706 //nolint:gosec -- job.ID is system-generated UUID, log injection not possible
			logsafe.Printf("[USER] Escrow lock failed on accept for job %s: %v", job.ID, err)
			_ = u.store.ReleaseCourierLock(ctx, job.OwnerID, callerID, job.ID)
			// F-05: Atomically cancel job and notify customer to stop cascade
			_ = u.store.CancelJobOnEscrowFailure(ctx, job.ID, "owner_escrow_lock_failed", models.JobStatusHistoryEntry{
				Status:    models.JobStatusCancelled,
				At:        now,
				ActorRole: models.ActorRoleSystem,
				Reason:    "escrow lock failed on accept; job cancelled and cascade stopped",
			})
			job.Status = models.JobStatusCancelled
			job.CancellationReason = "owner_escrow_lock_failed"
			job.CurrentOfferedEmployeeID = ""
			job.OfferExpiresAt = nil
			u.notifyCustomerEscrowLockFailed(job)

			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":   "escrow_lock_failed",
				"message": "owner has insufficient funds to lock escrow for this booking",
			})
			return
		}
	}

	if u.acceptJobOfferBeforeCommitHook != nil {
		u.acceptJobOfferBeforeCommitHook(ctx, job.ID)
	}

	// The acceptance entry rides the same atomic claim update (ADR-0028 §2.3).
	acceptEntry := models.JobStatusHistoryEntry{
		Status:    nextStatus,
		At:        now,
		ActorRole: models.ActorRoleEmployee,
		ActorID:   callerID,
		Reason:    "offer accepted",
	}
	if isTransport {
		acceptEntry.Reason = "offer accepted; awaiting price agreement"
	} else {
		// Delivery activation carries the heading sub_status (ADR-0028 §2.9).
		acceptEntry.SubStatus = models.SubStatusHeadingToPickup
	}
	// ADR-0028 §2.10: server-side ETA snapshot for the courier -> pickup leg.
	etaToPickup := models.EstimateDurationMinutes(
		haversineKm(empLoc.Latitude, empLoc.Longitude, job.Location.Latitude, job.Location.Longitude))
	if err := u.store.AcceptJobOffer(ctx, job.ID, callerID, nextStatus, dist, tp.DistanceKM, tp.DurationMin, tp.DistanceSource, &assignedLoc, finalPrice, suggestedPrice, escrowToLock, etaToPickup, acceptEntry); err != nil {
		_ = u.store.ReleaseCourierLock(ctx, job.OwnerID, callerID, job.ID)
		if escrowToLock > 0 {
			_ = u.performRollbackEscrow(context.Background(), job.OwnerID, escrowToLock)
		}
		writeJSON(w, http.StatusConflict, map[string]string{
			"error":   "job_state_changed",
			"message": "offer is no longer valid or already claimed",
		})
		return
	}

	job.Status = nextStatus
	job.EmployeeID = callerID
	job.CurrentOfferedEmployeeID = ""
	job.OfferExpiresAt = nil
	job.BookedDistance = dist
	job.DistanceKM = &distCopy
	job.DurationMin = &durCopy
	job.DistanceSource = tp.DistanceSource
	job.TripPrice = finalPrice
	job.AssignedEmployeeLocation = &assignedLoc
	if suggestedPrice != nil {
		job.SuggestedPrice = *suggestedPrice
	}
	if escrowToLock > 0 {
		job.LockedEscrowAmount = escrowToLock
	}
	job.UpdatedAt = now

	u.broadcastCourierAccepted(job, finalPrice, nextStatus == models.JobStatusAwaitingPriceResponse)

	writeJSON(w, http.StatusOK, map[string]any{
		"message": "job offer accepted successfully",
		"job":     job,
	})
}

// POST /users/jobs/pickup (ADR-0028 §2.9): the assigned courier confirms
// the physical pickup mid-job. Valid exactly in the active + heading_to_pickup
// window; moves sub_status to picked_up on the same CAS update that appends
// the $status-agnostic history event and notifies the customer.
func (u *UserService) PickupJob(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}

	var req struct {
		JobID          string `json:"job_id"`
		RequesterToken string `json:"requester_token,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}
	if req.JobID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "job_id is required",
			"code":    "job_id_required",
			"message": "job_id is required",
		})
		return
	}

	requesterToken := r.Header.Get("Authorization")
	if strings.HasPrefix(requesterToken, "Bearer ") || strings.HasPrefix(requesterToken, "bearer ") {
		requesterToken = strings.TrimSpace(requesterToken[7:])
	}
	if requesterToken == "" {
		requesterToken = r.URL.Query().Get("requester_token")
	}
	if requesterToken == "" {
		requesterToken = req.RequesterToken
	}
	if requesterToken == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{
			"error":   "requester token is required",
			"code":    "unauthorized",
			"message": "requester token is required",
		})
		return
	}

	courierID, err := u.resolveTokenWithRole(r.Context(), requesterToken, "employee")
	if err != nil {
		if strings.Contains(err.Error(), "role mismatch") {
			writeRoleMismatch(w, r, err)
			return
		}
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
		return
	}

	ctx := r.Context()
	job := u.store.GetJob(ctx, req.JobID)
	if job == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error":   "job not found",
			"code":    "job_not_found",
			"message": "job not found",
		})
		return
	}

	if job.Status != models.JobStatusActive {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error":   "job is not active",
			"code":    "job_not_active",
			"message": "job is not active",
		})
		return
	}
	if job.EmployeeID != courierID {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error":   "access denied: only the assigned courier can confirm pickup",
			"code":    "access_denied",
			"message": "access denied: only the assigned courier can confirm pickup",
		})
		return
	}
	if job.SubStatus == models.SubStatusPickedUp {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error":   "job already picked up",
			"code":    "already_picked_up",
			"message": "job already picked up",
		})
		return
	}

	now := time.Now().UTC()
	pickupEntry := models.JobStatusHistoryEntry{
		Status:    models.JobStatusActive,
		At:        now,
		ActorRole: models.ActorRoleEmployee,
		ActorID:   courierID,
		SubStatus: models.SubStatusPickedUp,
		Reason:    "package picked up; heading to destination",
	}
	// The pickup ETA re-snapshots for the remaining pickup -> destination
	// leg (ADR-0028 §2.10).
	etaAfterPickup := models.EstimateDurationMinutes(job.BookedDistance)
	if err := u.store.PickupJob(ctx, job.ID, courierID, etaAfterPickup, pickupEntry); err != nil {
		msg := err.Error()
		switch {
		case strings.Contains(msg, "already_picked_up"):
			writeJSON(w, http.StatusConflict, map[string]string{
				"error":   "job already picked up",
				"code":    "already_picked_up",
				"message": "job already picked up",
			})
		case strings.Contains(msg, "access_denied"):
			writeJSON(w, http.StatusForbidden, map[string]string{
				"error":   "access denied: only the assigned courier can confirm pickup",
				"code":    "access_denied",
				"message": "access denied: only the assigned courier can confirm pickup",
			})
		case strings.Contains(msg, "job_not_found"):
			writeJSON(w, http.StatusNotFound, map[string]string{
				"error":   "job not found",
				"code":    "job_not_found",
				"message": "job not found",
			})
		case strings.Contains(msg, "job_state_changed"):
			// Lost the CAS race: the job left the heading_to_pickup window
			// between the read above and the update (BE-GAPS-FIX item 2).
			writeJSON(w, http.StatusConflict, map[string]string{
				"error":   "job state changed during pickup",
				"code":    "job_state_changed",
				"message": "job state changed during pickup",
			})
		default:
			// Anything else (a store failure) stays a generic conflict.
			httpx.WriteSafeError(w, r, http.StatusConflict, httpx.ErrCodeConflict, "job state changed during pickup", err)
		}
		return
	}

	// Fire-and-forget customer notification reusing the shared job-party
	// notification helper.
	// Customer pool roles as for every customer event: notification-service
	// puts customer connections in the "client" pool, so "user" alone was
	// never delivered (BE-GAPS-FIX item 1).
	u.notifyJobEvent(job, job.UserID, []string{"client", "user"}, JobEventPickedUp, "Courier Picked Up", "Your package was picked up and is heading to the destination.", nil)

	refreshed := u.store.GetJob(ctx, job.ID)
	if refreshed == nil {
		writeJSON(w, http.StatusOK, map[string]any{"message": "pickup recorded"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"message": "pickup recorded",
		"job":     u.employeeJobDTO(ctx, refreshed, courierID),
	})
}

// DeclineJobOffer handles courier explicit decline of an active sequential dispatch offer.
func (u *UserService) DeclineJobOffer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}

	requesterToken := r.Header.Get("Authorization")
	if strings.HasPrefix(requesterToken, "Bearer ") {
		requesterToken = strings.TrimPrefix(requesterToken, "Bearer ")
	}
	if requesterToken == "" {
		requesterToken = r.URL.Query().Get("requester_token")
	}
	if requesterToken == "" {
		requesterToken = r.URL.Query().Get("employee_token")
	}

	var req jobOfferActionRequest
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
	}
	if requesterToken == "" {
		requesterToken = req.RequesterToken
	}
	if requesterToken == "" {
		requesterToken = req.EmployeeToken
	}
	if requesterToken == "" {
		requesterToken = req.RequesterID
	}
	if requesterToken == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "employee token is required"})
		return
	}

	callerID, err := u.resolveTokenWithRole(r.Context(), requesterToken, "employee")
	if err != nil {
		if strings.Contains(err.Error(), "role mismatch") {
			writeRoleMismatch(w, r, err)
			return
		}
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
		return
	}

	jobID := r.PathValue("id")
	if jobID == "" {
		p := strings.TrimPrefix(r.URL.Path, "/users/employee/jobs/")
		if strings.HasSuffix(p, "/decline") {
			jobID = strings.TrimSuffix(p, "/decline")
		}
	}
	if jobID == "" {
		jobID = req.JobID
	}
	if jobID == "" {
		jobID = r.URL.Query().Get("id")
	}
	if jobID == "" {
		jobID = r.URL.Query().Get("job_id")
	}
	if jobID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "job_id is required"})
		return
	}

	ctx := r.Context()
	job := u.store.GetJob(ctx, jobID)
	if job == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}

	if job.Status != models.JobStatusPendingDispatch {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error":   "job_state_changed",
			"message": "job is no longer in pending_dispatch",
		})
		return
	}

	if job.CurrentOfferedEmployeeID != callerID {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error":   "access_denied",
			"message": "this job offer is not addressed to you",
		})
		return
	}

	if err := u.advanceCascade(ctx, job, "offer declined; re-offering to next courier", models.ActorRoleEmployee, callerID); err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to advance cascade", err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"message": "job offer declined, cascade advanced",
		"job_id":  job.ID,
		"status":  job.Status,
	})
}

// findNextAvailableEmployee selects the nearest active, available employee for a tenant excluding already-offered candidates.
func (u *UserService) findNextAvailableEmployee(ctx context.Context, tenantID string, customerLoc models.Location, excludedIDs []string) (*models.EmployeeLocation, error) {
	if u.store == nil {
		return nil, ErrNoCouriersAvailable
	}
	locations, err := u.store.GetFreshEmployeeLocations(ctx, tenantID, EmployeeLocationFreshnessWindow)
	if err != nil {
		return nil, fmt.Errorf("failed to query fresh employee locations: %w", err)
	}
	if len(locations) == 0 {
		return nil, ErrNoCouriersAvailable
	}

	excluded := make(map[string]bool, len(excludedIDs))
	for _, id := range excludedIDs {
		excluded[id] = true
	}

	type candidate struct {
		loc  models.EmployeeLocation
		dist float64
	}
	var candidates []candidate

	for i := range locations {
		loc := locations[i]
		if excluded[loc.EmployeeID] {
			continue
		}

		ok, err := u.verifyEmployeeAssignment(loc.EmployeeID, tenantID)
		if err != nil {
			if errors.Is(err, ErrServiceUnavailable) {
				return nil, ErrServiceUnavailable
			}
			continue
		}
		if !ok {
			continue
		}

		// Check if courier holds an ActiveJobID lock from an active/reconciliation job (B-02)
		if loc.ActiveJobID != "" {
			holdingJob := u.store.GetJob(ctx, loc.ActiveJobID)
			if holdingJob != nil && holdingJob.Status != models.JobStatusCompleted && holdingJob.Status != models.JobStatusCancelled && holdingJob.Status != models.JobStatusUnavailable {
				continue
			}
		}

		// Check if courier already has an active job, pending offer (B-01), or reconciliation lock (B-02)
		activeJobs, err := u.store.GetJobsByEmployee(ctx, loc.EmployeeID)
		if err == nil {
			busy := false
			now := time.Now().UTC()
			for _, aj := range activeJobs {
				// Accepted active jobs or negotiation holds
				if aj.Status == models.JobStatusActive || aj.Status == models.JobStatusAwaitingPriceResponse {
					busy = true
					break
				}
				// Jobs locked in escrow reconciliation (B-02)
				if aj.Status == models.JobStatusEscrowReconciliationRequired {
					busy = true
					break
				}
				// Active unexpired pending offer on another job (B-01)
				if aj.Status == models.JobStatusPendingDispatch && aj.CurrentOfferedEmployeeID == loc.EmployeeID {
					if aj.OfferExpiresAt == nil || aj.OfferExpiresAt.After(now) {
						busy = true
						break
					}
				}
			}
			if busy {
				continue
			}
		}

		dist := haversineKm(customerLoc.Latitude, customerLoc.Longitude, loc.Latitude, loc.Longitude)
		candidates = append(candidates, candidate{loc: loc, dist: dist})
	}

	if len(candidates) == 0 {
		return nil, ErrNoCouriersAvailable
	}

	// Deterministic sorting (A-01): sort primarily by distance, breaking ties deterministically by EmployeeID
	sort.Slice(candidates, func(i, j int) bool {
		if math.Abs(candidates[i].dist-candidates[j].dist) > 1e-6 {
			return candidates[i].dist < candidates[j].dist
		}
		return candidates[i].loc.EmployeeID < candidates[j].loc.EmployeeID
	})

	return &candidates[0].loc, nil
}

func (u *UserService) sendJobOfferNotification(job *models.Job, employeeID string) {
	if job == nil || employeeID == "" {
		return
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logsafe.Printf("[USER] Recovered from panic in sendJobOfferNotification: %v", r)
			}
		}()

		payload := map[string]any{
			"type":      "job_offer",
			"tenant_id": job.OwnerID,
			"user_id":   employeeID,
			"job_id":    job.ID,
			"title":     "New Job Offer",
			"body":      fmt.Sprintf("You have an incoming job offer for job %s. Respond within 60 seconds.", job.ID),
			"roles":     []string{"employee"},
		}

		bodyBytes, err := json.Marshal(payload)
		if err != nil {
			return
		}

		notificationURL := u.notificationServiceURL
		if notificationURL == "" {
			notificationURL = "http://notification-service:3004"
		}
		url := fmt.Sprintf("%s/notifications/send", notificationURL)
		// #nosec G704 //nolint:gosec -- notificationURL is trusted internal config
		req, err := http.NewRequest("POST", url, bytes.NewReader(bodyBytes))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")

		if u.notificationClient != nil {
			resp, err := u.notificationClient.Do(req)
			if err == nil && resp != nil {
				_ = resp.Body.Close()
			}
		}
	}()
}

func (u *UserService) broadcastCourierAccepted(job *models.Job, finalPrice float64, isNegotiable bool) {
	if job == nil || job.UserID == "" {
		return
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logsafe.Printf("[USER] Recovered from panic in broadcastCourierAccepted: %v", r)
			}
		}()

		title := "Courier Assigned"
		body := fmt.Sprintf("Your courier has accepted! Final fare: %s", formatEGP(finalPrice))
		params := map[string]string{"fare": moneyParam(finalPrice)}
		if isNegotiable {
			body = fmt.Sprintf("Your courier has accepted! Suggested fare: %s. Counter-offer review is now open.", formatEGP(finalPrice))
			params[notifVariantParam] = "negotiable"
		}

		payload := map[string]any{
			"type":      "job_accepted",
			"tenant_id": job.OwnerID,
			"user_id":   job.UserID,
			"job_id":    job.ID,
			"title":     title,
			"body":      body,
			"roles":     []string{"client", "user"},
			"params":    params,
		}

		bodyBytes, err := json.Marshal(payload)
		if err != nil {
			return
		}

		notificationURL := u.notificationServiceURL
		if notificationURL == "" {
			notificationURL = "http://notification-service:3004"
		}
		url := fmt.Sprintf("%s/notifications/send", notificationURL)
		// #nosec G704 //nolint:gosec -- notificationURL is trusted internal config
		req, err := http.NewRequest("POST", url, bytes.NewReader(bodyBytes))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")

		if u.notificationClient != nil {
			resp, err := u.notificationClient.Do(req)
			if err == nil && resp != nil {
				_ = resp.Body.Close()
			}
		}
	}()
}

func (u *UserService) broadcastJobUnavailable(job *models.Job) {
	if job == nil || job.UserID == "" {
		return
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logsafe.Printf("[USER] Recovered from panic in broadcastJobUnavailable: %v", r)
			}
		}()

		payload := map[string]any{
			"type":      "job_unavailable",
			"tenant_id": job.OwnerID,
			"user_id":   job.UserID,
			"job_id":    job.ID,
			"title":     "All Couriers Busy",
			"body":      "All couriers in your area are currently busy. You can retry your booking anytime.",
			"roles":     []string{"client", "user"},
		}

		bodyBytes, err := json.Marshal(payload)
		if err != nil {
			return
		}

		notificationURL := u.notificationServiceURL
		if notificationURL == "" {
			notificationURL = "http://notification-service:3004"
		}
		url := fmt.Sprintf("%s/notifications/send", notificationURL)
		// #nosec G704 //nolint:gosec -- notificationURL is trusted internal config
		req, err := http.NewRequest("POST", url, bytes.NewReader(bodyBytes))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")

		if u.notificationClient != nil {
			resp, err := u.notificationClient.Do(req)
			if err == nil && resp != nil {
				_ = resp.Body.Close()
			}
		}
	}()
}

func (u *UserService) notifyCustomerEscrowLockFailed(job *models.Job) {
	if job == nil || job.UserID == "" {
		return
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logsafe.Printf("[USER] Recovered from panic in notifyCustomerEscrowLockFailed: %v", r)
			}
		}()

		payload := map[string]any{
			"type":      "job_cancelled",
			"tenant_id": job.OwnerID,
			"user_id":   job.UserID,
			"job_id":    job.ID,
			"title":     "Booking Cancelled",
			"body":      "Your booking was cancelled because the service owner could not lock escrow funds.",
			"roles":     []string{"client", "user"},
			"params":    map[string]string{notifVariantParam: "escrow_failed"},
		}

		bodyBytes, err := json.Marshal(payload)
		if err != nil {
			return
		}

		notificationURL := u.notificationServiceURL
		if notificationURL == "" {
			notificationURL = "http://notification-service:3004"
		}
		url := fmt.Sprintf("%s/notifications/send", notificationURL)
		// #nosec G704 //nolint:gosec -- notificationURL is trusted internal config
		req, err := http.NewRequest("POST", url, bytes.NewReader(bodyBytes))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")

		if u.notificationClient != nil {
			resp, err := u.notificationClient.Do(req)
			if err == nil && resp != nil {
				_ = resp.Body.Close()
			}
		}
	}()
}

// advanceCascade re-offers a pending_dispatch job to the next candidate or
// exhausts into unavailable. reason/actorRole/actorID describe WHY the
// cascade advanced and are recorded as a status_history entry on whichever
// atomic update (AdvanceJobOffer or SetJobUnavailable) succeeds —
// ADR-0028 §2.3.
func (u *UserService) advanceCascade(ctx context.Context, job *models.Job, reason string, actorRole string, actorID string) error {
	if job == nil || job.Status != models.JobStatusPendingDispatch {
		return nil
	}

	oldOfferedID := job.CurrentOfferedEmployeeID
	offeredList := make([]string, len(job.OfferedEmployeeIDs))
	copy(offeredList, job.OfferedEmployeeIDs)

	found := false
	for _, id := range offeredList {
		if id == oldOfferedID {
			found = true
			break
		}
	}
	if !found && oldOfferedID != "" {
		offeredList = append(offeredList, oldOfferedID)
	}

	advanceEntry := models.JobStatusHistoryEntry{
		Status:    models.JobStatusPendingDispatch,
		At:        time.Now().UTC(),
		ActorRole: actorRole,
		ActorID:   actorID,
		Reason:    reason,
	}
	unavailableEntry := models.JobStatusHistoryEntry{
		Status:    models.JobStatusUnavailable,
		At:        time.Now().UTC(),
		ActorRole: actorRole,
		ActorID:   actorID,
		Reason:    reason,
	}

	nextCandidate, err := u.findNextAvailableEmployee(ctx, job.OwnerID, job.Location, offeredList)
	if err != nil || nextCandidate == nil {
		if err := u.store.SetJobUnavailable(ctx, job.ID, oldOfferedID, offeredList, unavailableEntry); err != nil {
			return fmt.Errorf("failed to set job unavailable: %w", err)
		}
		job.Status = models.JobStatusUnavailable
		job.CurrentOfferedEmployeeID = ""
		job.OfferExpiresAt = nil
		job.OfferedEmployeeIDs = offeredList
		job.UpdatedAt = time.Now().UTC()
		u.broadcastJobUnavailable(job)
		return nil
	}

	newExpiry := time.Now().UTC().Add(60 * time.Second)
	newOfferedList := append(offeredList, nextCandidate.EmployeeID)
	if err := u.store.AdvanceJobOffer(ctx, job.ID, oldOfferedID, nextCandidate.EmployeeID, &newExpiry, newOfferedList, advanceEntry); err != nil {
		return fmt.Errorf("failed to advance job offer: %w", err)
	}

	job.CurrentOfferedEmployeeID = nextCandidate.EmployeeID
	job.OfferExpiresAt = &newExpiry
	job.OfferedEmployeeIDs = newOfferedList
	job.UpdatedAt = time.Now().UTC()

	u.sendJobOfferNotification(job, nextCandidate.EmployeeID)
	return nil
}

func (u *UserService) checkCascadeOfferExpiry(ctx context.Context, job *models.Job) bool {
	if job == nil || job.Status != models.JobStatusPendingDispatch {
		return false
	}

	now := time.Now().UTC()
	if job.OfferExpiresAt != nil && !now.Before(*job.OfferExpiresAt) {
		_ = u.advanceCascade(ctx, job, "offer expired; re-offering to next courier", models.ActorRoleSystem, "")
		return true
	}

	if job.CurrentOfferedEmployeeID != "" {
		empLoc, err := u.store.GetEmployeeLocation(ctx, job.OwnerID, job.CurrentOfferedEmployeeID)
		if err != nil || empLoc == nil || now.Sub(empLoc.UpdatedAt) > EmployeeLocationFreshnessWindow {
			_ = u.advanceCascade(ctx, job, "courier location stale; re-offering to next courier", models.ActorRoleSystem, "")
			return true
		}
	}

	return false
}

func (u *UserService) startCascadeSweeper() {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-u.stopCascadeSweeper:
			return
		case <-ticker.C:
			u.sweepExpiredOffers()
		}
	}
}

func (u *UserService) sweepExpiredOffers() {
	if u.store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	expiredJobs, err := u.store.GetExpiredDispatchJobs(ctx, time.Now().UTC())
	if err != nil {
		return
	}

	for _, job := range expiredJobs {
		_ = u.advanceCascade(ctx, job, "offer expired; re-offering to next courier", models.ActorRoleSystem, "")
	}
}

func (u *UserService) broadcastJobAlert(job *models.Job, svc *models.Service) {
	if job == nil || job.EmployeeID == "" {
		return
	}

	go func() {
		defer func() {
			if r := recover(); r != nil {
				logsafe.Printf("[USER] Recovered from panic in broadcastJobAlert: %v", r)
			}
		}()

		serviceName := "General Service"
		desc := fmt.Sprintf("Lat: %.4f, Lon: %.4f", job.Location.Latitude, job.Location.Longitude)
		if svc != nil {
			if svc.Name != "" {
				serviceName = svc.Name
			}
			if svc.Category != "" {
				desc = fmt.Sprintf("Category: %s (Lat: %.4f, Lon: %.4f)", svc.Category, job.Location.Latitude, job.Location.Longitude)
			}
		}

		payload := map[string]any{
			"tenant_id":    job.OwnerID,
			"job_id":       job.ID,
			"employee_id":  job.EmployeeID,
			"service_name": serviceName,
			"description":  desc,
		}

		bodyBytes, err := json.Marshal(payload)
		if err != nil {
			logsafe.Printf("[USER] Job alert broadcast error (marshal) for job %s: %v", job.ID, err)
			return
		}

		broadcastURL := fmt.Sprintf("%s/notifications/broadcast/job-alert", u.notificationServiceURL)
		// #nosec G704 //nolint:gosec -- broadcastURL is constructed from internal service config
		req, err := http.NewRequest("POST", broadcastURL, bytes.NewReader(bodyBytes))
		if err != nil {
			logsafe.Printf("[USER] Job alert broadcast error (request build) for job %s: %v", job.ID, err)
			return
		}

		req.Header.Set("Content-Type", "application/json")

		resp, err := u.notificationClient.Do(req)
		if err != nil {
			logsafe.Printf("[USER] Job alert broadcast error (call notification-service) for job %s: %v", job.ID, err)
			return
		}
		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			logsafe.Printf("[USER] Job alert broadcast failed for job %s with status %d", job.ID, resp.StatusCode)
		}
	}()
}

// ---------------------------------------------------------------------------
// POST /users/jobs/cancel
// ---------------------------------------------------------------------------

// cancelExecError carries the exact HTTP status/body a cancellation
// execution failure must produce. Both CancelJob and the
// cancellation-request accept path map through writeCancellationError,
// so the owner/customer responses stay byte-identical to the legacy
// CancelJob behavior while sharing one money-moving implementation.
// cause is the store error behind the failure, if any: it is only logged,
// and body never embeds its text.
type cancelExecError struct {
	status int
	body   map[string]string
	cause  error
}

func (e *cancelExecError) Error() string {
	if e.cause != nil {
		return e.body["error"] + ": " + e.cause.Error()
	}
	return e.body["error"]
}

func (e *cancelExecError) Unwrap() error { return e.cause }

func writeCancellationError(w http.ResponseWriter, r *http.Request, err error) {
	var ce *cancelExecError
	if errors.As(err, &ce) {
		if ce.status == http.StatusInternalServerError {
			// A3: log the failure server-side, return a stable generic.
			// Curated non-5xx bodies pass through below.
			httpx.WriteSafeError(w, r, ce.status, httpx.ErrCodeInternal, "failed to cancel job", ce)
			return
		}
		if ce.cause != nil {
			httpx.WriteSafeError(w, r, ce.status, httpx.ErrCodeConflict, ce.body["error"], ce.cause)
			return
		}
		writeJSON(w, ce.status, ce.body)
		return
	}
	httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to cancel job", err)
}

// executeJobCancellation performs the money + status + courier-lock + audit
// work of cancelling a job. Shared by CancelJob (owner/customer direct path)
// and the cancellation-request accept path (ADR-0027) — one implementation,
// never duplicated. Callers perform their own auth, state, and CAS gating;
// on success the job is cancelled with reason recorded.
func (u *UserService) executeJobCancellation(ctx context.Context, job *models.Job, reason, actorID string, isOwner bool, clientIP string) error {
	// State-specific cancellation rules (moved verbatim from CancelJob).
	switch job.Status {
	case models.JobStatusCompleted:
		return &cancelExecError{status: http.StatusConflict, body: map[string]string{"error": "job already completed"}}
	case models.JobStatusCancelled:
		return &cancelExecError{status: http.StatusConflict, body: map[string]string{"error": "job already cancelled"}}
	case models.JobStatusActive:
		// Active jobs can only be cancelled by the owner
		if !isOwner {
			// FLAGGED: Customers cannot directly cancel active/in-progress jobs. This prevents them from cancelling
			// out from under an employee who is already working. They must go through a complaint ticket.
			return &cancelExecError{status: http.StatusForbidden, body: map[string]string{
				"error": "customer-initiated cancellation of active jobs is not allowed. Please open a complaint ticket.",
			}}
		}
	case models.JobStatusPending, models.JobStatusPendingDispatch:
		// Both owner and customer can cancel pending or pending_dispatch jobs.
	}

	// ADR-0028 §2.3: the cancelling actor rides the same atomic update as the
	// cancel transition (RefundEscrow's status flip or CancelJob directly).
	cancelActorRole := models.ActorRoleCustomer
	if isOwner {
		cancelActorRole = models.ActorRoleOwner
	}
	histActorID := actorID
	if actorID == "" || actorID == "internal_service" {
		cancelActorRole = models.ActorRoleSystem
		histActorID = ""
	}

	// Refund escrow if not COD and not pending_dispatch (escrow is not locked for pending_dispatch jobs until courier acceptance)
	if job.Status != models.JobStatusPendingDispatch && job.PaymentMethod != "cod" {
		svc := u.store.GetServiceByID(ctx, job.ServiceID)
		if svc == nil {
			return &cancelExecError{status: http.StatusInternalServerError, body: map[string]string{"error": "service not found for job"}}
		}
		// Refund exactly the amount locked at booking time — see comment below.
		// (Recomputing a price here is intentionally not done: see ADR/commit
		// history around 2a3712d and the CompleteJob fallback fix for why
		// recomputed distance-based pricing must never silently substitute for
		// the locked escrow amount.)
		var amount float64

		if job.LockedEscrowAmount == 0 {
			// #nosec G706 //nolint:gosec -- job.ID is system-generated UUID, log injection not possible
			logsafe.Printf("[SECURITY WARNING] LockedEscrowAmount is 0 for non-COD job %s during CancelJob. Refund aborted.", job.ID)
			u.ship(ctx, "ESCROW_UNRECORDED", actorID, job.OwnerID, fmt.Sprintf("CancelJob aborted: LockedEscrowAmount is 0 for non-COD job %s", job.ID), clientIP)
			return &cancelExecError{status: http.StatusBadRequest, body: map[string]string{
				"error":   "escrow_amount_unrecorded",
				"message": "This job has no recorded locked escrow amount. Refund aborted for security.",
			}}
		}

		// Refund exactly the amount that was locked for THIS job at booking
		// time. Recomputing from current service pricing (above) would strand
		// the residual (LockedEscrowAmount - amount) in escrow forever on a
		// cancelled job if the owner repriced the service mid-job. Refunding
		// the exact locked amount both prevents drawing down other jobs'
		// escrow (ADR-0002 wallet isolation) and eliminates stranded funds.
		amount = job.LockedEscrowAmount

		if err := u.store.RefundEscrow(ctx, job.OwnerID, job.ID, amount, models.JobStatusHistoryEntry{
			Status:    models.JobStatusCancelled,
			At:        time.Now().UTC(),
			ActorRole: cancelActorRole,
			ActorID:   histActorID,
			Reason:    "job cancelled; escrow refunded",
		}); err != nil {
			return &cancelExecError{status: http.StatusInternalServerError, body: map[string]string{"error": "failed to refund escrow"}, cause: err}
		}
	}

	if job.PaymentMethod == "cod" || job.Status == models.JobStatusPendingDispatch {
		// COD jobs hold no escrow, and pending_dispatch jobs have not locked escrow yet;
		// the non-money cancel applies directly.
		if err := u.store.CancelJob(ctx, job.ID, reason, models.JobStatusHistoryEntry{
			Status:    models.JobStatusCancelled,
			At:        time.Now().UTC(),
			ActorRole: cancelActorRole,
			ActorID:   histActorID,
			Reason:    reason,
		}); err != nil {
			if strings.Contains(err.Error(), "not in a cancellable state") {
				return &cancelExecError{status: http.StatusConflict, body: map[string]string{"error": "job is not in a cancellable state"}, cause: err}
			}
			return &cancelExecError{status: http.StatusInternalServerError, body: map[string]string{"error": "failed to cancel job"}, cause: err}
		}
	} else {
		// Non-COD: RefundEscrow above performed the guarded money transition
		// and flipped the job to cancelled; stamp the caller's reason through
		// the narrow reason-only operation (QA audit Q5).
		if err := u.store.SetCancellationReason(ctx, job.ID, reason); err != nil {
			return &cancelExecError{status: http.StatusInternalServerError, body: map[string]string{"error": "failed to record cancellation reason"}, cause: err}
		}
	}

	if job.EmployeeID != "" {
		_ = u.store.ReleaseCourierLock(ctx, job.OwnerID, job.EmployeeID, job.ID)
	}
	if job.CurrentOfferedEmployeeID != "" {
		_ = u.store.ReleaseCourierLock(ctx, job.OwnerID, job.CurrentOfferedEmployeeID, job.ID)
	}

	// Clear any cancellation-request state: a directly-cancelled job must not
	// keep a stale "pending" request (best-effort; never fails the cancel).
	_ = u.store.ClearCancellationRequest(ctx, job.ID)

	// Audit-log job cancellation
	u.ship(ctx, "JOB_CANCELLED", actorID, job.OwnerID, fmt.Sprintf("cancelled job %s, reason: %s", job.ID, reason), clientIP)
	u.notifyCustomerJobCancelled(job, actorID)

	return nil
}

func (u *UserService) CancelJob(w http.ResponseWriter, r *http.Request) {
	ip := u.clientIP(r)
	if denied(w, r, u.cancelJobLimiter.Decide(ip), "too many requests, locked out for %.0f seconds") {
		return
	}

	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}

	var req struct {
		JobID          string `json:"job_id"`
		RequesterID    string `json:"requester_id"`
		RequesterToken string `json:"requester_token"`
		Reason         string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}

	if req.RequesterToken != "" {
		req.RequesterID = req.RequesterToken
	}

	if req.JobID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "job_id is required"})
		return
	}

	req.Reason = strings.TrimSpace(req.Reason)
	if req.Reason == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reason is required"})
		return
	}
	if len([]rune(req.Reason)) > 500 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reason cannot exceed 500 characters"})
		return
	}

	// Resolve requester and authenticate BEFORE DB lookup
	var requesterToken string
	// Empty-secret guard (QA audit Q23 follow-up): an unconfigured token must
	// never authenticate internal callers even if config.Load() is bypassed.
	isInternal := u.isInternal(r)
	if isInternal {
		// For internal calls, use the requester_id passed in JSON
		requesterToken = req.RequesterID
	} else {
		// For external/client calls, resolve from header, query param, or body
		requesterToken = r.Header.Get("Authorization")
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
			requesterToken = req.RequesterToken
		}
		if requesterToken == "" {
			requesterToken = req.RequesterID
		}
	}

	if requesterToken == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "requester_id parameter or Authorization header is required"})
		return
	}

	var resolvedRequester string
	if !isInternal {
		var err error
		// ADR-0027: employees no longer cancel directly — they submit a
		// cancellation request (POST /users/jobs/request-cancellation) for
		// owner approval. Owner and customer/user paths are unchanged.
		resolvedRequester, err = u.resolveTokenWithRole(r.Context(), requesterToken, "owner", "user", "customer")
		if err != nil {
			if strings.Contains(err.Error(), "role mismatch") {
				writeRoleMismatch(w, r, err)
				return
			}
			httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
			return
		}
	} else {
		resolvedRequester = requesterToken
	}

	ctx := r.Context()
	job := u.store.GetJob(ctx, req.JobID)
	if job == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}

	// Check if requester is authorized (must be owner or customer/user of the job)
	isOwner := resolvedRequester == job.OwnerID
	isCustomer := resolvedRequester == job.UserID

	if !isOwner && !isCustomer {
		// #nosec G706 //nolint:gosec -- IDs are from verified JWT tokens and database, log injection not possible
		logsafe.Printf("[TENANT SCOPE BLOCKED] User %s attempted to cancel job %s owned by owner %s and user %s", resolvedRequester, job.ID, job.OwnerID, job.UserID)
		u.ship(ctx, "TENANT_SCOPE_BLOCKED", resolvedRequester, job.OwnerID, fmt.Sprintf("attempted to cancel job %s", job.ID), u.clientIP(r))
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied: you are not authorized to cancel this job"})
		return
	}

	// Money + status + lock + audit work lives in the shared implementation
	// (also used by the cancellation-request accept path).
	if err := u.executeJobCancellation(ctx, job, req.Reason, resolvedRequester, isOwner, u.clientIP(r)); err != nil {
		writeCancellationError(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"message": "job cancelled successfully",
		"job_id":  job.ID,
		"status":  models.JobStatusCancelled,
	})
}

// checkLazyCancellationRequestExpiry evaluates the 15-minute owner-response
// window for a pending employee cancellation request (ADR-0027), mirroring
// checkLazyPriceProposalExpiry: no background job, checked whenever the job
// is next read. On expiry the employee's assignment is released and the job
// returns to fresh-dispatch state via advanceCascade — the trip itself is
// NOT cancelled (timeout ≠ approval). Returns true when the job was
// terminally handled (or raced) so callers refresh their read.
func (u *UserService) checkLazyCancellationRequestExpiry(ctx context.Context, job *models.Job) bool {
	if job == nil {
		return false
	}
	if job.CancellationRequestStatus != "pending" {
		return false
	}
	if job.CancellationRequestedAt == nil {
		return false
	}
	if job.Status != models.JobStatusActive && job.Status != models.JobStatusAwaitingPriceResponse {
		return false
	}
	if time.Now().UTC().Before(job.CancellationRequestedAt.Add(CancellationRequestExpiry)) {
		return false
	}

	departedID := job.EmployeeID

	// Money leg first: return locked escrow to the owner wallet. Aborting
	// here on failure changes nothing, so the next read retries cleanly.
	// (RefundEscrow is cancel-coupled and unusable — it would cancel the
	// trip; RollbackEscrow is wallet-only and the record is zeroed below.)
	if job.LockedEscrowAmount > 0 {
		if err := u.performRollbackEscrow(ctx, job.OwnerID, job.LockedEscrowAmount); err != nil {
			// #nosec G706 //nolint:gosec -- job.ID is system-generated UUID, log injection not possible
			logsafe.Printf("[ERROR] Failed to roll back escrow for cancellation-request expiry on job %s: %v", job.ID, err)
			return false
		}
	}

	// Exclude the departed courier from the next cascade round so a
	// DIFFERENT employee is found.
	excluded := make([]string, 0, len(job.OfferedEmployeeIDs)+1)
	for _, id := range job.OfferedEmployeeIDs {
		if id != "" && id != departedID {
			excluded = append(excluded, id)
		}
	}
	if departedID != "" {
		excluded = append(excluded, departedID)
	}

	if err := u.store.ExpireCancellationRequest(ctx, job.ID, excluded, models.JobStatusHistoryEntry{
		Status:    models.JobStatusPendingDispatch,
		At:        time.Now().UTC(),
		ActorRole: models.ActorRoleSystem,
		Reason:    "cancellation request expired; courier unassigned and re-dispatched",
	}); err != nil {
		if strings.Contains(err.Error(), "cancellation_request_state_changed") {
			// Lost a race with an owner response (or a concurrent expiry):
			// the job already moved — caller must refresh, nothing to apply.
			return true
		}
		// #nosec G706 //nolint:gosec -- job.ID is system-generated UUID, log injection not possible
		logsafe.Printf("[ERROR] Failed to persist cancellation-request expiry for job %s: %v", job.ID, err)
		return false
	}

	// Mutate the in-memory copy to match persisted state (price-version pattern).
	now := time.Now().UTC()
	job.Status = models.JobStatusPendingDispatch
	job.EmployeeID = ""
	job.CurrentOfferedEmployeeID = ""
	job.OfferExpiresAt = nil
	job.OfferedEmployeeIDs = excluded
	job.ProposedPrice = nil
	job.ProposedBy = ""
	job.AgreedPrice = nil
	job.PriceProposalExpiresAt = nil
	job.AssignedEmployeeLocation = nil
	job.LockedEscrowAmount = 0
	job.CancellationRequestStatus = "expired"
	job.UpdatedAt = now

	if departedID != "" {
		_ = u.store.ReleaseCourierLock(ctx, job.OwnerID, departedID, job.ID)
	}

	// Re-dispatch through the REAL cascade (finds the next candidate or
	// marks unavailable when exhausted — both handled inside).
	if err := u.advanceCascade(ctx, job, "cancellation request expired; re-dispatching after courier unassignment", models.ActorRoleSystem, ""); err != nil {
		// #nosec G706 //nolint:gosec -- job.ID is system-generated UUID, log injection not possible
		logsafe.Printf("[ERROR] Failed to re-dispatch job %s after cancellation-request expiry: %v", job.ID, err)
	}

	u.notifyOwnerCancellationExpired(job, departedID)
	return true
}

// Stable job lifecycle event types sent as the notification `type` (the
// app routes on it; notification-service mirrors it as `event_type` for
// every notification that carries a job_id). There is no separate
// in-transit step: "picked up" (sub_status picked_up) is the on-the-way
// state, so job_in_transit is not emitted (BE-GAPS-FIX item 1).
const (
	JobEventBooked    = "job_booked"
	JobEventAccepted  = "job_accepted"
	JobEventPickedUp  = "job_picked_up"
	JobEventDelivered = "job_delivered"
	JobEventCancelled = "job_cancelled"
)

// notifyCancellationParty sends a fire-and-forget job notification to one
// recipient in one role pool (see notifyJobEvent).
func (u *UserService) notifyCancellationParty(job *models.Job, userID, role, notifType, title, body string, params map[string]string) {
	u.notifyJobEvent(job, userID, []string{role}, notifType, title, body, params)
}

// notifyOwnerJobBooked tells the owner a customer booked one of their
// services (BE-GAPS-FIX item 1).
func (u *UserService) notifyOwnerJobBooked(job *models.Job) {
	if job == nil {
		return
	}
	u.notifyJobEvent(job, job.OwnerID, []string{"owner"}, JobEventBooked,
		"New Booking", fmt.Sprintf("A customer booked job %s.", job.ID), nil)
}

// notifyCustomerJobDelivered tells the customer the courier completed the
// job (BE-GAPS-FIX item 1).
func (u *UserService) notifyCustomerJobDelivered(job *models.Job) {
	if job == nil {
		return
	}
	u.notifyJobEvent(job, job.UserID, []string{"client", "user"}, JobEventDelivered,
		"Delivered", fmt.Sprintf("Job %s was delivered.", job.ID), nil)
}

// notifyCustomerJobCancelled tells the customer their job was cancelled by
// someone else (owner, approved courier request, system). A customer who
// cancels their own job gets nothing (BE-GAPS-FIX item 1).
func (u *UserService) notifyCustomerJobCancelled(job *models.Job, actorID string) {
	if job == nil || actorID == job.UserID {
		return
	}
	u.notifyJobEvent(job, job.UserID, []string{"client", "user"}, JobEventCancelled,
		"Booking Cancelled", fmt.Sprintf("Job %s was cancelled.", job.ID), nil)
}

// notifyJobEvent sends a fire-and-forget job notification reusing the
// broadcastCourierAccepted POST /notifications/send shape (goroutine +
// panic guard). No new notification system. params are
// the named values of notification-service's AR/EN push templates
// (PUSH-L10N); title and body stay the English text for legacy apps.
func (u *UserService) notifyJobEvent(job *models.Job, userID string, roles []string, notifType, title, body string, params map[string]string) {
	if job == nil || userID == "" {
		return
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logsafe.Printf("[USER] Recovered from panic in notifyJobEvent: %v", r)
			}
		}()

		payload := map[string]any{
			"type":      notifType,
			"tenant_id": job.OwnerID,
			"user_id":   userID,
			"job_id":    job.ID,
			"title":     title,
			"body":      body,
			"roles":     roles,
		}
		if len(params) > 0 {
			payload["params"] = params
		}

		bodyBytes, err := json.Marshal(payload)
		if err != nil {
			return
		}

		notificationURL := u.notificationServiceURL
		if notificationURL == "" {
			notificationURL = "http://notification-service:3004"
		}
		url := fmt.Sprintf("%s/notifications/send", notificationURL)
		// #nosec G704 //nolint:gosec -- notificationURL is trusted internal config
		req, err := http.NewRequest("POST", url, bytes.NewReader(bodyBytes))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")

		if u.notificationClient != nil {
			resp, err := u.notificationClient.Do(req)
			if err == nil && resp != nil {
				_ = resp.Body.Close()
			}
		}
	}()
}

func (u *UserService) notifyOwnerCancellationRequested(job *models.Job, employeeID, reason string) {
	u.notifyCancellationParty(job, job.OwnerID, "owner", "cancellation_requested",
		"Cancellation Requested",
		fmt.Sprintf("Courier %s requested cancellation of job %s: %s. Respond within 15 minutes.", employeeID, job.ID, reason),
		map[string]string{"reason": reason})
}

func (u *UserService) notifyEmployeeCancellationResolved(job *models.Job, employeeID, decision string) {
	// Callers pass "approved" / "declined" (RespondCancellation); the
	// approved text used to compare with "accept" and was never sent.
	approved := decision == "approved" || decision == "accept"
	body := fmt.Sprintf("Your cancellation request for job %s was declined by the business owner. You remain assigned.", job.ID)
	variant := "decline"
	if approved {
		body = fmt.Sprintf("Your cancellation request for job %s was approved by the business owner. The job has been cancelled.", job.ID)
		variant = "accept"
	}
	u.notifyCancellationParty(job, employeeID, "employee", "cancellation_resolved",
		"Cancellation Request "+decision, body, map[string]string{notifVariantParam: variant})
}

func (u *UserService) notifyOwnerCancellationExpired(job *models.Job, departedID string) {
	u.notifyCancellationParty(job, job.OwnerID, "owner", "cancellation_request_expired",
		"Cancellation Request Expired",
		fmt.Sprintf("The cancellation request window lapsed with no response; courier %s was unassigned and job %s returned to dispatch.", departedID, job.ID), nil)
}

// ---------------------------------------------------------------------------
// POST /users/jobs/request-cancellation (ADR-0027)
// ---------------------------------------------------------------------------

func (u *UserService) RequestCancellation(w http.ResponseWriter, r *http.Request) {
	ip := u.clientIP(r)
	if denied(w, r, u.requestCancellationLimiter.Decide(ip), "too many requests, locked out for %.0f seconds") {
		return
	}

	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}

	var req struct {
		JobID          string `json:"job_id"`
		RequesterID    string `json:"requester_id"`
		RequesterToken string `json:"requester_token"`
		Reason         string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}

	if req.JobID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "job_id is required"})
		return
	}

	// Same reason validation as CancelJob: required, non-empty, ≤500 runes.
	req.Reason = strings.TrimSpace(req.Reason)
	if req.Reason == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reason is required"})
		return
	}
	if len([]rune(req.Reason)) > 500 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reason cannot exceed 500 characters"})
		return
	}

	// Resolve requester: employee role only (internal-service branch mirrors CancelJob).
	var resolvedRequester string
	isInternal := u.isInternal(r)
	if isInternal {
		resolvedRequester = req.RequesterID
		if resolvedRequester == "" {
			resolvedRequester = req.RequesterToken
		}
	} else {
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
			requesterToken = req.RequesterToken
		}
		if requesterToken == "" {
			requesterToken = req.RequesterID
		}
		if requesterToken == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "requester_id parameter or Authorization header is required"})
			return
		}
		var err error
		resolvedRequester, err = u.resolveTokenWithRole(r.Context(), requesterToken, "employee")
		if err != nil {
			if strings.Contains(err.Error(), "role mismatch") {
				writeRoleMismatch(w, r, err)
				return
			}
			httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
			return
		}
	}
	if resolvedRequester == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "requester_id parameter or Authorization header is required"})
		return
	}

	ctx := r.Context()
	job := u.store.GetJob(ctx, req.JobID)
	if job == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}

	// Evaluate lazy expiries first (price + cancellation), then refresh the
	// read so all checks below run on current state (GetJob pattern).
	lazyFired := u.checkLazyPriceProposalExpiry(ctx, job)
	if u.checkLazyCancellationRequestExpiry(ctx, job) {
		lazyFired = true
	}
	if lazyFired {
		job = u.store.GetJob(ctx, req.JobID)
		if job == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
			return
		}
	}

	// Only the ASSIGNED employee may request (offered-but-unaccepted
	// couriers already have the decline path).
	if job.EmployeeID == "" || resolvedRequester != job.EmployeeID {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied: only the assigned employee can request cancellation"})
		return
	}

	// Assignable statuses only (mirrors CancelJob's state-rule style).
	switch job.Status {
	case models.JobStatusCompleted:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "job already completed"})
		return
	case models.JobStatusCancelled:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "job already cancelled"})
		return
	case models.JobStatusActive, models.JobStatusAwaitingPriceResponse:
		// Requestable.
	default:
		writeJSON(w, http.StatusConflict, map[string]string{
			"error":   "job_state_changed",
			"message": "job is not in an assignable state",
		})
		return
	}

	if job.CancellationRequestStatus == "pending" {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error":   "cancellation_request_pending",
			"message": "a cancellation request is already pending for this job",
		})
		return
	}

	now := time.Now().UTC()
	// The request event is status-agnostic (the job keeps its live status
	// when a request is submitted) — recorded with a "$status" pipeline ref
	// (ADR-0028 §2.3).
	submitReason := "cancellation request submitted"
	if strings.TrimSpace(req.Reason) != "" {
		submitReason = "cancellation request submitted; reason: " + strings.TrimSpace(req.Reason)
	}
	if err := u.store.SubmitCancellationRequest(ctx, job.ID, req.Reason, now, models.JobStatusHistoryEntry{
		Status:    "",
		At:        now,
		ActorRole: models.ActorRoleEmployee,
		ActorID:   resolvedRequester,
		Reason:    submitReason,
	}); err != nil {
		if strings.Contains(err.Error(), "cancellation_request_state_changed") {
			// Lost a race: re-read to tell already-pending apart from moved state.
			if refreshed := u.store.GetJob(ctx, job.ID); refreshed != nil {
				if refreshed.CancellationRequestStatus == "pending" {
					writeJSON(w, http.StatusConflict, map[string]string{
						"error":   "cancellation_request_pending",
						"message": "a cancellation request is already pending for this job",
					})
					return
				}
			}
			writeJSON(w, http.StatusConflict, map[string]string{
				"error":   "job_state_changed",
				"message": "job status changed while submitting the cancellation request",
			})
			return
		}
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to submit cancellation request", err)
		return
	}

	u.notifyOwnerCancellationRequested(job, resolvedRequester, req.Reason)

	writeJSON(w, http.StatusOK, map[string]any{
		"message":                     "cancellation request submitted for owner approval",
		"job_id":                      job.ID,
		"cancellation_request_status": "pending",
	})
}

// ---------------------------------------------------------------------------
// POST /users/jobs/respond-cancellation (ADR-0027)
// ---------------------------------------------------------------------------

func (u *UserService) RespondCancellation(w http.ResponseWriter, r *http.Request) {
	ip := u.clientIP(r)
	if denied(w, r, u.respondCancellationLimiter.Decide(ip), "too many requests, locked out for %.0f seconds") {
		return
	}

	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}

	var req struct {
		JobID          string `json:"job_id"`
		Decision       string `json:"decision"` // "accept" or "decline" (RespondPrice vocabulary)
		RequesterID    string `json:"requester_id,omitempty"`
		RequesterToken string `json:"requester_token,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}
	if req.JobID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "job_id is required"})
		return
	}

	decision := strings.ToLower(strings.TrimSpace(req.Decision))
	if decision != "accept" && decision != "decline" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "invalid_decision",
			"message": "decision must be 'accept' or 'decline'",
		})
		return
	}

	// Resolve requester: owner role only (internal-service branch mirrors CancelJob).
	var resolvedRequester string
	isInternal := u.isInternal(r)
	if isInternal {
		resolvedRequester = req.RequesterID
		if resolvedRequester == "" {
			resolvedRequester = req.RequesterToken
		}
	} else {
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
			requesterToken = req.RequesterToken
		}
		if requesterToken == "" {
			requesterToken = req.RequesterID
		}
		if requesterToken == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "requester token is required"})
			return
		}
		var err error
		resolvedRequester, err = u.resolveTokenWithRole(r.Context(), requesterToken, "owner")
		if err != nil {
			if strings.Contains(err.Error(), "role mismatch") {
				writeRoleMismatch(w, r, err)
				return
			}
			httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
			return
		}
	}
	if resolvedRequester == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "requester token is required"})
		return
	}

	ctx := r.Context()
	job := u.store.GetJob(ctx, req.JobID)
	if job == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}

	// Evaluate lazy expiries first: if OUR request just expired, this
	// response is late by definition — fall through to the expired no-op.
	lazyFired := u.checkLazyPriceProposalExpiry(ctx, job)
	if u.checkLazyCancellationRequestExpiry(ctx, job) {
		lazyFired = true
	}
	if lazyFired {
		job = u.store.GetJob(ctx, req.JobID)
		if job == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
			return
		}
	}

	if resolvedRequester != job.OwnerID {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied: only the job owner can respond to a cancellation request"})
		return
	}

	// CAS gate on pending: a late response landing after lazy expiry (or a
	// racing second response) misses instead of re-applying. A rejection is
	// status-agnostic (job status unchanged) — "$status" ref entry; an
	// approval carries no entry here because executeJobCancellation's atomic
	// cancel update contributes the real cancelled entry (no double entries).
	newStatus := "rejected"
	if decision == "accept" {
		newStatus = "approved"
	}
	var respondEntry []models.JobStatusHistoryEntry
	if decision != "accept" {
		rejectEntry := models.JobStatusHistoryEntry{
			Status:    "", // "$status" ref: request rejection leaves the status unchanged
			At:        time.Now().UTC(),
			ActorRole: models.ActorRoleOwner,
			ActorID:   resolvedRequester,
			Reason:    "cancellation request rejected; courier stays assigned",
		}
		respondEntry = []models.JobStatusHistoryEntry{rejectEntry}
	}
	if err := u.store.CASCancellationRequestStatus(ctx, job.ID, newStatus, respondEntry...); err != nil {
		if strings.Contains(err.Error(), "cancellation_request_state_changed") {
			if refreshed := u.store.GetJob(ctx, job.ID); refreshed != nil {
				if refreshed.CancellationRequestStatus == "expired" {
					writeJSON(w, http.StatusConflict, map[string]string{
						"error":   "cancellation_request_expired",
						"message": "this cancellation request already expired and was auto-resolved",
					})
					return
				}
			}
			writeJSON(w, http.StatusConflict, map[string]string{
				"error":   "job_state_changed",
				"message": "cancellation request was already resolved",
			})
			return
		}
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to resolve cancellation request", err)
		return
	}

	employeeID := job.EmployeeID

	if decision == "decline" {
		u.notifyEmployeeCancellationResolved(job, employeeID, "declined")
		writeJSON(w, http.StatusOK, map[string]any{
			"message":                     "cancellation request declined; job continues with the assigned employee",
			"job_id":                      job.ID,
			"cancellation_request_status": "rejected",
		})
		return
	}

	// Accept: execute the real cancellation through the SHARED implementation
	// (refund/escrow path, reason, locks, audit) with the employee's
	// original reason — never duplicated here. Owner-authorized by construction.
	if err := u.executeJobCancellation(ctx, job, job.CancellationRequestReason, resolvedRequester, true, u.clientIP(r)); err != nil {
		// Best-effort revert of the CAS gate so the request is not stuck
		// approved on a non-cancelled job; the cancel failure itself is
		// what the caller sees.
		if rerr := u.store.ReopenCancellationRequest(ctx, job.ID); rerr != nil {
			logsafe.Printf("[ERROR] Failed to reopen cancellation request for job %s after cancellation failure: %v", job.ID, rerr)
		}
		writeCancellationError(w, r, err)
		return
	}

	u.notifyEmployeeCancellationResolved(job, employeeID, "approved")
	writeJSON(w, http.StatusOK, map[string]any{
		"message": "cancellation request approved; job cancelled",
		"job_id":  job.ID,
		"status":  models.JobStatusCancelled,
	})
}

func (u *UserService) checkLazyPriceProposalExpiry(ctx context.Context, job *models.Job) bool {
	if job == nil {
		return false
	}
	if job.Status == models.JobStatusCancelled && job.CancellationReason == "price_proposal_expired" {
		return true
	}
	if job.Status != models.JobStatusAwaitingPriceResponse {
		return false
	}
	if job.PriceProposalExpiresAt != nil && time.Now().UTC().After(*job.PriceProposalExpiresAt) {
		job.Status = models.JobStatusCancelled
		job.CancellationReason = "price_proposal_expired"
		job.UpdatedAt = time.Now().UTC()
		if err := u.store.UpdateJobCancellation(ctx, job.ID, models.JobStatusCancelled, "price_proposal_expired", models.JobStatusHistoryEntry{
			Status:    models.JobStatusCancelled,
			At:        time.Now().UTC(),
			ActorRole: models.ActorRoleSystem,
			Reason:    "price proposal expired",
		}); err != nil {
			// #nosec G706 //nolint:gosec -- job.ID is system-generated UUID, log injection not possible
			logsafe.Printf("[ERROR] Failed to persist lazy price proposal cancellation for job %s: %v", job.ID, err)
		}
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// POST /users/jobs/propose-price
// ---------------------------------------------------------------------------

type proposePriceRequest struct {
	JobID          string  `json:"job_id"`
	ProposedPrice  float64 `json:"proposed_price"`
	RequesterID    string  `json:"requester_id,omitempty"`
	RequesterToken string  `json:"requester_token,omitempty"`
}

func (u *UserService) ProposePrice(w http.ResponseWriter, r *http.Request) {
	ip := u.clientIP(r)
	if denied(w, r, u.proposePriceLimiter.Decide(ip), "too many requests, locked out for %.0f seconds") {
		return
	}

	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}

	var req proposePriceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}
	if req.JobID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "job_id is required"})
		return
	}

	requesterToken := r.Header.Get("Authorization")
	if strings.HasPrefix(requesterToken, "Bearer ") {
		requesterToken = strings.TrimPrefix(requesterToken, "Bearer ")
	}
	if requesterToken == "" {
		requesterToken = r.URL.Query().Get("requester_token")
	}
	if requesterToken == "" {
		requesterToken = r.URL.Query().Get("requester_id")
	}
	if requesterToken == "" {
		requesterToken = req.RequesterToken
	}
	if requesterToken == "" {
		requesterToken = req.RequesterID
	}
	if requesterToken == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "requester token is required"})
		return
	}

	// Dynamic in-job price negotiation is strictly between customer and employee (Part B #5).
	resolvedRequester, err := u.resolveTokenWithRole(r.Context(), requesterToken, "employee", "user", "customer")
	if err != nil {
		if strings.Contains(err.Error(), "role mismatch") {
			writeRoleMismatch(w, r, err)
			return
		}
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
		return
	}

	ctx := r.Context()
	job := u.store.GetJob(ctx, req.JobID)
	if job == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}

	if resolvedRequester != job.UserID && (job.EmployeeID == "" || resolvedRequester != job.EmployeeID) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied: only the assigned customer or employee can propose a price"})
		return
	}

	svc := u.store.GetServiceByID(ctx, job.ServiceID)
	if svc == nil || svc.Category != "transport" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "invalid_category",
			"message": "price negotiation is only supported for transport category jobs",
		})
		return
	}

	if u.checkLazyPriceProposalExpiry(ctx, job) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "proposal_expired",
			"message": "price proposal window has expired",
		})
		return
	}

	if job.Status != models.JobStatusAwaitingPriceResponse {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "invalid_job_status",
			"message": "job is not awaiting a price proposal",
		})
		return
	}

	// Early-exit check for non-racing callers. Note: The authoritative correctness guarantee
	// against concurrent double-proposals is enforced atomically by store.UpdateJobPriceProposal below,
	// whose CAS filter {_id, status, proposed_price: nil} ensures only one concurrent write succeeds.
	if job.ProposedPrice != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "proposal_already_submitted",
			"message": "a price proposal has already been submitted for this job",
		})
		return
	}

	proposerRole := "customer"
	if resolvedRequester == job.EmployeeID {
		proposerRole = "employee"
	}

	if !models.ValidPriceProposal(job.SuggestedPrice, req.ProposedPrice) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "invalid_proposed_price",
			"message": "proposed price must be between 50% and 150% of the suggested price",
		})
		return
	}

	req.ProposedPrice = roundMoney(req.ProposedPrice)
	if !models.ValidPriceProposal(job.SuggestedPrice, req.ProposedPrice) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "invalid_proposed_price",
			"message": "proposed price must be between 50% and 150% of the suggested price",
		})
		return
	}

	now := time.Now().UTC()
	exp := now.Add(5 * time.Minute)
	job.ProposedPrice = &req.ProposedPrice
	job.ProposedBy = proposerRole
	job.PriceProposalExpiresAt = &exp
	job.UpdatedAt = now

	if err := u.store.UpdateJobPriceProposal(ctx, job.ID, &req.ProposedPrice, proposerRole, &exp, models.JobStatusHistoryEntry{
		Status:    models.JobStatusAwaitingPriceResponse,
		At:        now,
		ActorRole: proposerRole,
		ActorID:   resolvedRequester,
		Reason:    fmt.Sprintf("price proposed: %.2f", req.ProposedPrice),
	}); err != nil {
		if strings.Contains(err.Error(), "job_state_changed") {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error":   "job_state_changed",
				"message": "job status has changed or a price proposal has already been submitted",
			})
			return
		}
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to persist price proposal", err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"message": "price proposal submitted successfully",
		"job":     job,
	})
}

// ---------------------------------------------------------------------------
// POST /users/jobs/respond-price
// ---------------------------------------------------------------------------

// DESIGN NOTE: Accept with no prior proposal (employee accepting SuggestedPrice directly).
// If the customer creates a transport job without an initial price proposal, the baseline P_system stands
// as the implied offer. Allowing the employee to call respond-price directly with decision: "accept" sets
// AgreedPrice = SuggestedPrice and activates the job. Forcing a propose-price call first with the exact
// same P_system would add an unnecessary round-trip for standard, un-negotiated rides.

type respondPriceRequest struct {
	JobID          string `json:"job_id"`
	Decision       string `json:"decision"` // "accept" or "decline"
	RequesterID    string `json:"requester_id,omitempty"`
	RequesterToken string `json:"requester_token,omitempty"`
}

func (u *UserService) RespondPrice(w http.ResponseWriter, r *http.Request) {
	ip := u.clientIP(r)
	if denied(w, r, u.respondPriceLimiter.Decide(ip), "too many requests, locked out for %.0f seconds") {
		return
	}

	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}

	var req respondPriceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteSafeError(w, r, http.StatusBadRequest, httpx.ErrCodeInvalidJSON, "invalid request body", err)
		return
	}
	if req.JobID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "job_id is required"})
		return
	}

	decision := strings.ToLower(strings.TrimSpace(req.Decision))
	if decision != "accept" && decision != "decline" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "invalid_decision",
			"message": "decision must be 'accept' or 'decline'",
		})
		return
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
		requesterToken = req.RequesterToken
	}
	if requesterToken == "" {
		requesterToken = req.RequesterID
	}
	if requesterToken == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "requester token is required"})
		return
	}

	// Dynamic in-job price negotiation is strictly between customer and employee (Part B #5).
	resolvedRequester, err := u.resolveTokenWithRole(r.Context(), requesterToken, "employee", "user", "customer")
	if err != nil {
		if strings.Contains(err.Error(), "role mismatch") {
			writeRoleMismatch(w, r, err)
			return
		}
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeInvalidToken, "invalid or expired token", err)
		return
	}

	ctx := r.Context()
	job := u.store.GetJob(ctx, req.JobID)
	if job == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}

	if resolvedRequester != job.UserID && (job.EmployeeID == "" || resolvedRequester != job.EmployeeID) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access denied: only the assigned customer or employee can respond to a price proposal"})
		return
	}

	svc := u.store.GetServiceByID(ctx, job.ServiceID)
	if svc == nil || svc.Category != "transport" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "invalid_category",
			"message": "price negotiation is only supported for transport category jobs",
		})
		return
	}

	if u.checkLazyPriceProposalExpiry(ctx, job) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "proposal_expired",
			"message": "price proposal window has expired",
		})
		return
	}

	// ADR-0028: the responding side (customer vs employee) becomes the
	// status_history actor for accept/decline transitions.
	responderRole := models.ActorRoleCustomer
	responderID := resolvedRequester
	if resolvedRequester == job.EmployeeID {
		responderRole = models.ActorRoleEmployee
	}

	if job.Status != models.JobStatusAwaitingPriceResponse {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "invalid_job_status",
			"message": "job is not awaiting a price proposal response",
		})
		return
	}

	if job.ProposedPrice != nil {
		isCustomer := resolvedRequester == job.UserID
		isEmployee := resolvedRequester == job.EmployeeID
		if (job.ProposedBy == "customer" && isCustomer) || (job.ProposedBy == "employee" && isEmployee) {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":   "cannot_respond_to_own_proposal",
				"message": "you cannot accept or decline your own price proposal",
			})
			return
		}
	} else {
		if resolvedRequester == job.UserID {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":   "cannot_respond_to_own_proposal",
				"message": "no active proposal from driver to respond to",
			})
			return
		}
	}

	now := time.Now().UTC()
	if decision == "accept" {
		activePrice := job.SuggestedPrice
		if job.ProposedPrice != nil {
			activePrice = *job.ProposedPrice
		}
		activePrice = roundMoney(activePrice)
		// Jobs stored before bookings checked the proposal can carry any
		// amount; none of them may be agreed.
		if !models.ValidAmount(activePrice) || (job.ProposedPrice != nil && activePrice == 0) {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":   "invalid_proposed_price",
				"message": "the proposed price is not a valid amount; decline it",
			})
			return
		}

		// Lock escrow for non-COD negotiable transport jobs
		if job.PaymentMethod != "cod" {
			if err := u.store.LockEscrow(ctx, job.OwnerID, job.ID, activePrice); err != nil {
				logsafe.Printf("[USER] Escrow lock failed for negotiable transport job %s: %v", job.ID, err)
				writeJSON(w, http.StatusBadRequest, map[string]any{
					"error":   "escrow_lock_failed",
					"message": "price proposal acceptance failed — insufficient wallet funds for escrow lock",
					// Generic client-facing warning: raw store error would disclose
					// the owner's exact wallet balance cross-tenant; details are logged.
					"warning":       "escrow lock failed — owner must deposit funds before accepting this price",
					"job":           job,
					"escrow_amount": activePrice,
				})
				return
			}

			// Persist the locked escrow amount on the job record
			if err := u.store.UpdateJobLockedEscrow(ctx, job.ID, activePrice); err != nil {
				logsafe.Printf("[ERROR] failed to persist locked escrow amount for job %s: %v. Rolling back escrow lock.", job.ID, err)
				rollbackErr := u.performRollbackEscrow(context.Background(), job.OwnerID, activePrice)
				if rollbackErr != nil {
					logsafe.Printf("[CRITICAL ERROR] initial escrow rollback attempt failed for owner %s (job %s): %v. Retrying rollback once...", job.OwnerID, job.ID, rollbackErr)
					rollbackErr = u.performRollbackEscrow(context.Background(), job.OwnerID, activePrice)
				}

				if rollbackErr != nil {
					logsafe.Printf("[CRITICAL ERROR] failed to rollback escrow lock for owner %s (job %s): %v. Marking job for reconciliation instead of completing.", job.OwnerID, job.ID, rollbackErr)
					note := fmt.Sprintf("Locked escrow amount: %.2f. Escrow lock rollback failed: %v", activePrice, rollbackErr)
					if recErr := u.store.UpdateJobReconciliation(context.Background(), job.ID, models.JobStatusEscrowReconciliationRequired, note, rollbackErr.Error(), activePrice, models.JobStatusHistoryEntry{
						Status:    models.JobStatusEscrowReconciliationRequired,
						At:        time.Now().UTC(),
						ActorRole: models.ActorRoleSystem,
						Reason:    "escrow rollback persistence failed during price agreement; flagged for reconciliation",
					}); recErr != nil {
						logsafe.Printf("[CRITICAL ERROR] failed to set reconciliation status on job %s: %v", job.ID, recErr)
					}
					writeJSON(w, http.StatusInternalServerError, map[string]string{
						"error": "failed to persist locked escrow and escrow rollback failed; job preserved for reconciliation",
					})
					return
				}

				writeJSON(w, http.StatusInternalServerError, map[string]string{
					"error": "failed to persist locked escrow, escrow lock rolled back",
				})
				return
			}
			job.LockedEscrowAmount = activePrice
		}

		job.AgreedPrice = &activePrice
		job.Status = models.JobStatusActive
		job.UpdatedAt = now

		if u.updateJobAgreedPriceBeforeWriteHook != nil {
			u.updateJobAgreedPriceBeforeWriteHook(ctx)
		}

		if err := u.store.UpdateJobAgreedPrice(ctx, job.ID, &activePrice, models.JobStatusActive, models.JobStatusHistoryEntry{
			Status:    models.JobStatusActive,
			At:        now,
			ActorRole: responderRole,
			ActorID:   responderID,
			SubStatus: models.SubStatusHeadingToPickup,
			Reason:    "price agreed",
		}); err != nil {
			if strings.Contains(err.Error(), "job_state_changed") {
				if job.PaymentMethod != "cod" {
					logsafe.Printf("[USER] Job state changed concurrently for job %s during RespondPrice accept. Rolling back escrow lock.", job.ID)
					rollbackErr := u.performRollbackEscrow(context.Background(), job.OwnerID, activePrice)
					if rollbackErr != nil {
						logsafe.Printf("[CRITICAL ERROR] initial escrow rollback attempt failed on job_state_changed for owner %s (job %s): %v. Retrying rollback once...", job.OwnerID, job.ID, rollbackErr)
						rollbackErr = u.performRollbackEscrow(context.Background(), job.OwnerID, activePrice)
					}
					if rollbackErr != nil {
						logsafe.Printf("[CRITICAL ERROR] failed to rollback escrow lock on job_state_changed for owner %s (job %s): %v. Marking job for reconciliation.", job.OwnerID, job.ID, rollbackErr)
						note := fmt.Sprintf("Job state changed concurrently during RespondPrice accept. Locked escrow amount: %.2f. Escrow lock rollback failed: %v", activePrice, rollbackErr)
						if recErr := u.store.UpdateJobReconciliation(context.Background(), job.ID, models.JobStatusEscrowReconciliationRequired, note, rollbackErr.Error(), activePrice, models.JobStatusHistoryEntry{
							Status:    models.JobStatusEscrowReconciliationRequired,
							At:        time.Now().UTC(),
							ActorRole: models.ActorRoleSystem,
							Reason:    "escrow rollback persistence failed during price agreement; flagged for reconciliation",
						}); recErr != nil {
							logsafe.Printf("[CRITICAL ERROR] failed to set reconciliation status on job %s: %v", job.ID, recErr)
						}
					}
				}
				writeJSON(w, http.StatusConflict, map[string]string{
					"error":   "job_state_changed",
					"message": "job status is no longer awaiting price response",
				})
				return
			}
			httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to accept price proposal", err)
			return
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"message": "price proposal accepted — job is now active",
			"job":     job,
		})
		return
	}

	job.Status = models.JobStatusCancelled
	job.CancellationReason = "price_disagreement"
	job.UpdatedAt = now

	if err := u.store.UpdateJobCancellation(ctx, job.ID, models.JobStatusCancelled, "price_disagreement", models.JobStatusHistoryEntry{
		Status:    models.JobStatusCancelled,
		At:        now,
		ActorRole: responderRole,
		ActorID:   responderID,
		Reason:    "price declined",
	}); err != nil {
		if strings.Contains(err.Error(), "job_state_changed") {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error":   "job_state_changed",
				"message": "job status is no longer awaiting price response",
			})
			return
		}
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to decline price proposal", err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"message": "price proposal declined — job cancelled",
		"job":     job,
	})
}
