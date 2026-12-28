// Package models defines data types for the auth-service.
package models

import (
	"encoding/json"
	"strings"
	"time"
	"unicode"
)

// Role represents the authorization level of a user in the platform.
type Role string

const (
	RoleOwner    Role = "owner"
	RoleUser     Role = "user"
	RoleEmployee Role = "employee"
)

// ValidRoles returns true if the given role string is a known role.
func ValidRole(r Role) bool {
	switch r {
	case RoleOwner, RoleUser, RoleEmployee:
		return true
	}
	return false
}

// KYCStatus represents the Know-Your-Customer verification state for owners.
type KYCStatus string

const (
	KYCPendingApproval KYCStatus = "pending_super_admin_approval"
	KYCApproved        KYCStatus = "approved"
	KYCRejected        KYCStatus = "rejected"
	KYCNone            KYCStatus = ""
)

// PendingSignup represents an unverified signup attempt waiting for 2FA OTP verification.
type PendingSignup struct {
	Email        string    `json:"email"               bson:"email"`
	Username     string    `json:"username"            bson:"username"`
	Password     string    `json:"-"                   bson:"password"` // bcrypt hashed
	Role         Role      `json:"role"                bson:"role"`
	OwnerID      string    `json:"owner_id,omitempty"  bson:"owner_id,omitempty"`
	OTPCode      string    `json:"-"                   bson:"otp_code"` // AES-256-GCM encrypted
	OTPExpiresAt time.Time `json:"-"                   bson:"otp_expires_at"`
	CreatedAt    time.Time `json:"created_at"          bson:"created_at"`
}

// AccountStatus represents the operational active/suspended standing of an account.
type AccountStatus string

const (
	AccountStatusActive    AccountStatus = "active"
	AccountStatusSuspended AccountStatus = "suspended"
)

// Constants for address field constraints (ADDR-REQUIRED).
const (
	MaxAddressLength   = 250
	MaxBuildingLength  = 50
	MaxFloorLength     = 20
	MaxApartmentLength = 20
)

// SanitizeAddressText trims surrounding whitespace and strips control
// characters, leaving visible text intact (ADDR-REQUIRED).
func SanitizeAddressText(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	clean := make([]rune, 0, len(trimmed))
	for _, r := range trimmed {
		if !unicode.IsControl(r) {
			clean = append(clean, r)
		}
	}
	return string(clean)
}

// SavedAddress represents a saved address with coordinates (ADR-0028 §2.8).
type SavedAddress struct {
	ID          string  `json:"id"                     bson:"id"`
	Label       string  `json:"label"                  bson:"label"`                  // e.g. "البيت", "الشغل", "مخزن"
	Address     string  `json:"address"                bson:"address"`                // Street / building
	AddressNote string  `json:"address_note,omitempty" bson:"address_note,omitempty"` // Landmark note
	Building    string  `json:"building,omitempty"     bson:"building,omitempty"`
	Floor       string  `json:"floor,omitempty"        bson:"floor,omitempty"`
	Apartment   string  `json:"apartment,omitempty"    bson:"apartment,omitempty"`
	Latitude    float64 `json:"latitude"               bson:"latitude"`
	Longitude   float64 `json:"longitude"              bson:"longitude"`
}

func (s *SavedAddress) UnmarshalJSON(data []byte) error {
	type rawSavedAddress struct {
		ID          string   `json:"id"`
		Label       string   `json:"label"`
		Address     string   `json:"address"`
		AddressNote string   `json:"address_note"`
		Building    string   `json:"building"`
		Floor       string   `json:"floor"`
		Apartment   string   `json:"apartment"`
		Latitude    *float64 `json:"latitude"`
		Longitude   *float64 `json:"longitude"`
		Lat         *float64 `json:"lat"`
		Lng         *float64 `json:"lng"`
		Lon         *float64 `json:"lon"`
	}
	var raw rawSavedAddress
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	s.ID = raw.ID
	s.Label = raw.Label
	s.Address = raw.Address
	s.AddressNote = raw.AddressNote
	s.Building = raw.Building
	s.Floor = raw.Floor
	s.Apartment = raw.Apartment

	lat := raw.Latitude
	if lat == nil {
		lat = raw.Lat
	}
	if lat != nil {
		s.Latitude = *lat
	}

	lng := raw.Longitude
	if lng == nil {
		lng = raw.Lng
	}
	if lng == nil {
		lng = raw.Lon
	}
	if lng != nil {
		s.Longitude = *lng
	}

	return nil
}

func (s SavedAddress) MarshalJSON() ([]byte, error) {
	type out struct {
		ID          string  `json:"id"`
		Label       string  `json:"label"`
		Address     string  `json:"address"`
		AddressNote string  `json:"address_note,omitempty"`
		Building    string  `json:"building,omitempty"`
		Floor       string  `json:"floor,omitempty"`
		Apartment   string  `json:"apartment,omitempty"`
		Latitude    float64 `json:"latitude"`
		Longitude   float64 `json:"longitude"`
		Lat         float64 `json:"lat"`
		Lng         float64 `json:"lng"`
	}
	return json.Marshal(out{
		ID:          s.ID,
		Label:       s.Label,
		Address:     s.Address,
		AddressNote: s.AddressNote,
		Building:    s.Building,
		Floor:       s.Floor,
		Apartment:   s.Apartment,
		Latitude:    s.Latitude,
		Longitude:   s.Longitude,
		Lat:         s.Latitude,
		Lng:         s.Longitude,
	})
}

// User represents a registered user in the platform.
type User struct {
	ID                string         `json:"id"                        bson:"_id"`
	Email             string         `json:"email"                     bson:"email"`
	Username          string         `json:"username"                  bson:"username"`
	Phone             string         `json:"phone,omitempty"           bson:"phone,omitempty"`
	FrequentAddresses []string       `json:"frequent_addresses,omitempty" bson:"frequent_addresses,omitempty"`
	SavedAddresses    []SavedAddress `json:"saved_addresses,omitempty"    bson:"saved_addresses,omitempty"`
	Password          string         `json:"-"                         bson:"password"`
	Role              Role           `json:"role"                      bson:"role"`
	TenantID          string         `json:"tenant_id,omitempty"       bson:"tenant_id,omitempty"`      // the tenant this user belongs to
	OwnerID           string         `json:"owner_id,omitempty"        bson:"owner_id,omitempty"`       // KYE: tenant binding (employees only)
	IsActive          bool           `json:"is_active"                 bson:"is_active"`                // KYE: owner can freeze employee accounts / backward compat
	AccountStatus     AccountStatus  `json:"account_status"            bson:"account_status,omitempty"` // active / suspended standing (ADR-0022)
	SuspensionReason  string         `json:"suspension_reason,omitempty" bson:"suspension_reason,omitempty"`
	SuspendedAt       *time.Time     `json:"suspended_at,omitempty"    bson:"suspended_at,omitempty"`
	ReactivatedAt     *time.Time     `json:"reactivated_at,omitempty"  bson:"reactivated_at,omitempty"`
	KYCStatus         KYCStatus      `json:"kyc_status,omitempty"      bson:"kyc_status,omitempty"` // KYB status for owners
	KYEStatus         KYCStatus      `json:"kye_status,omitempty"      bson:"kye_status,omitempty"` // KYE status for employees
	IDFrontDoc        string         `json:"id_front_doc,omitempty"       bson:"id_front_doc,omitempty"`
	IDBackDoc         string         `json:"id_back_doc,omitempty"        bson:"id_back_doc,omitempty"`
	SelfieDoc         string         `json:"selfie_doc,omitempty"         bson:"selfie_doc,omitempty"`
	BusinessProofDoc  string         `json:"business_proof_doc,omitempty" bson:"business_proof_doc,omitempty"`
	ReviewerID        string         `json:"reviewer_id,omitempty"        bson:"reviewer_id,omitempty"`
	ReviewedAt        time.Time      `json:"reviewed_at,omitempty"        bson:"reviewed_at,omitempty"`
	RejectionReason   string         `json:"rejection_reason,omitempty"   bson:"rejection_reason,omitempty"`
	OTPCode           string         `json:"-"                         bson:"otp_code,omitempty"`
	OTPExpiresAt      time.Time      `json:"-"                         bson:"otp_expires_at,omitempty"`
	OTPVerified       bool           `json:"otp_verified"              bson:"otp_verified"`
	// Phase-2 possession token (ADR-0026 amendment): SHA-256 hex digest of
	// the server-minted reset token; the raw value is never persisted and
	// never serialized. Single-use, 10-minute independent expiry.
	ResetTokenHash      string        `json:"-" bson:"reset_token_hash,omitempty"`
	ResetTokenExpiresAt time.Time     `json:"-" bson:"reset_token_expires_at,omitempty"`
	CreatedAt           time.Time     `json:"created_at"                bson:"created_at"`
	DeviceTokens        []DeviceToken `json:"device_tokens,omitempty"  bson:"device_tokens,omitempty"`
	TwoFactorEnabled    *bool         `json:"two_factor_enabled,omitempty" bson:"two_factor_enabled,omitempty"`
	// DeleteAfter is set while the account is closed at the user's request:
	// the account is erased after this time, and signing in before it brings
	// the account back.
	DeleteAfter *time.Time `json:"-" bson:"delete_after,omitempty"`
}

// Is2FAEnabled returns whether two-factor authentication is enabled for this user.
// Defaults to true for RoleOwner and RoleUser to preserve backwards compatibility and security.
func (u *User) Is2FAEnabled() bool {
	if u == nil || u.TwoFactorEnabled == nil {
		return true
	}
	return *u.TwoFactorEnabled
}

// EffectiveAccountStatus returns the resolved operational standing of the user.
func (u *User) EffectiveAccountStatus() AccountStatus {
	if u == nil {
		return AccountStatusActive
	}
	if u.AccountStatus == AccountStatusSuspended || !u.IsActive {
		return AccountStatusSuspended
	}
	return AccountStatusActive
}

// DeviceToken represents a registered push notification token for a client device.
type DeviceToken struct {
	Token    string `json:"token"               bson:"token"`
	Platform string `json:"platform"            bson:"platform"` // "android" | "ios" | "web"
	// Locale is the app language on this device ("ar" | "en", PUSH-L10N).
	// Empty for tokens registered by apps that send none: notification-service
	// then keeps the sender's English push text.
	Locale    string    `json:"locale,omitempty"    bson:"locale,omitempty"`
	UpdatedAt time.Time `json:"updated_at"          bson:"updated_at"`
}

// DeviceLocales are the app languages a device token may carry.
var DeviceLocales = []string{"ar", "en"}

// NormalizeDeviceLocale returns the device-token locale for raw ("ar",
// "en", also "ar_EG" / "en-US", any case) and whether it is accepted.
// Empty stays empty (a legacy app that sends no locale).
func NormalizeDeviceLocale(raw string) (string, bool) {
	l := strings.ToLower(strings.TrimSpace(raw))
	if l == "" {
		return "", true
	}
	if i := strings.IndexAny(l, "-_"); i > 0 {
		l = l[:i]
	}
	for _, ok := range DeviceLocales {
		if l == ok {
			return l, true
		}
	}
	return "", false
}

// DeviceTokenRequest is the expected JSON body for POST /auth/device-token.
type DeviceTokenRequest struct {
	Token    string `json:"token"`
	Platform string `json:"platform,omitempty"` // "android" | "ios" | "web"
	Action   string `json:"action,omitempty"`   // "register" | "unregister"
	Locale   string `json:"locale,omitempty"`   // "ar" | "en"; absent = legacy (English push text)
}

// SignupRequest is the expected JSON body for POST /auth/signup.
type SignupRequest struct {
	Email    string `json:"email"`
	Username string `json:"username"`
	Password string `json:"password"`
	Role     Role   `json:"role"`
	OwnerID  string `json:"owner_id,omitempty"` // required for employees (KYE binding)
}

// LoginRequest is the expected JSON body for POST /auth/login.
type LoginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

// VerifyOTPRequest is the expected JSON body for POST /auth/verify-otp.
type VerifyOTPRequest struct {
	Email string `json:"email"`
	OTP   string `json:"otp"`
}

// ForgotPasswordRequest is the expected JSON body for POST /auth/forgot-password.
type ForgotPasswordRequest struct {
	Email string `json:"email"`
}

// VerifyResetCodeRequest is the expected JSON body for POST /auth/reset-password/verify-code (ADR-0026 phase 1).
type VerifyResetCodeRequest struct {
	Email string `json:"email"`
	OTP   string `json:"otp"`
}

// ResetPasswordRequest is the expected JSON body for POST /auth/reset-password (ADR-0026 phase 2, as amended).
// It carries NO raw OTP code. The email alone is NOT sufficient: the
// caller must present the single-use ResetToken minted by phase 1, proving
// it is the same party that supplied the correct OTP.
type ResetPasswordRequest struct {
	Email       string `json:"email"`
	ResetToken  string `json:"reset_token"`
	NewPassword string `json:"new_password"`
}

// EmailChangeRequest is the expected JSON body for POST /auth/email-change/request.
type EmailChangeRequest struct {
	NewEmail string `json:"new_email"`
	Password string `json:"password"` // current password, required
}

// DeleteAccountRequest is the expected JSON body for DELETE /auth/user.
type DeleteAccountRequest struct {
	Password string `json:"password"` // current password, required
}

// EmailChangeConfirmRequest is the expected JSON body for POST /auth/email-change/confirm.
type EmailChangeConfirmRequest struct {
	OTP string `json:"otp"`
}

// PendingEmailChange represents a pending email change attempt waiting for OTP verification.
type PendingEmailChange struct {
	UserID       string    `json:"user_id"        bson:"user_id"`
	OldEmail     string    `json:"old_email"      bson:"old_email"`
	NewEmail     string    `json:"new_email"      bson:"new_email"`
	OTPCode      string    `json:"-"              bson:"otp_code"` // AES-256-GCM encrypted
	OTPExpiresAt time.Time `json:"-"              bson:"otp_expires_at"`
	CreatedAt    time.Time `json:"created_at"     bson:"created_at"`
}

// LoginResponse is returned on successful credential validation.
type LoginResponse struct {
	Message     string `json:"message"`
	UserID      string `json:"user_id"`
	Role        Role   `json:"role"`
	Requires2FA bool   `json:"requires_2fa"`
	OTPHint     string `json:"otp_hint,omitempty"`
}

// ToggleEmployeeRequest is used by owners to freeze/activate employees.
type ToggleEmployeeRequest struct {
	EmployeeEmail string `json:"employee_email"`
	OwnerEmail    string `json:"owner_email"`
	OwnerPassword string `json:"owner_password"`
	SetActive     bool   `json:"set_active"`
}

// AuditEntry records a single employee action for the Action Server log.
//
// NOTE: routine per-request client IPs are NOT persisted here. Nothing
// operational reads stored IPs (forensic IPs stay in CloudWatch security
// events via ShipSecurityEvent at call time), and the owner UI must never
// receive employee device IPs (A1). Do not re-add IP fields to this struct.
type AuditEntry struct {
	ID         string    `json:"id"          bson:"_id,omitempty"`
	EmployeeID string    `json:"employee_id" bson:"employee_id"`
	TenantID   string    `json:"tenant_id"   bson:"tenant_id"` // the OwnerID this employee belongs to
	Action     string    `json:"action"      bson:"action"`
	Timestamp  time.Time `json:"timestamp"   bson:"timestamp"`
}

// AuditEntryResponse is the client-facing projection of AuditEntry served
// by GET /auth/audit-log (and echoed by POST /auth/employee/action).
// It carries only the fields the owner UI consumes; in particular there
// is no client_ip key.
type AuditEntryResponse struct {
	ID         string    `json:"id"`
	EmployeeID string    `json:"employee_id"`
	TenantID   string    `json:"tenant_id"`
	Action     string    `json:"action"`
	Timestamp  time.Time `json:"timestamp"`
}

// ToResponse projects a stored entry to its client-safe shape.
func (e AuditEntry) ToResponse() AuditEntryResponse {
	return AuditEntryResponse{
		ID:         e.ID,
		EmployeeID: e.EmployeeID,
		TenantID:   e.TenantID,
		Action:     e.Action,
		Timestamp:  e.Timestamp,
	}
}

// Reviewer represents an onboarding reviewer identity.
type Reviewer struct {
	ID    string `json:"id"    bson:"_id"`
	Token string `json:"token" bson:"token"`
	Name  string `json:"name"  bson:"name"`
}

// UpdateProfileRequest is the expected JSON body for PATCH or PUT /auth/user.
type UpdateProfileRequest struct {
	Username          *string         `json:"username,omitempty"`
	Phone             *string         `json:"phone,omitempty"`
	FrequentAddresses *[]string       `json:"frequent_addresses,omitempty"`
	SavedAddresses    *[]SavedAddress `json:"saved_addresses,omitempty"`
	TwoFactorEnabled  *bool           `json:"two_factor_enabled,omitempty"`
	Password          *string         `json:"password,omitempty"`
}

// AccountDirectoryItem represents a single account row in the reviewer directory.
type AccountDirectoryItem struct {
	ID               string        `json:"id"`
	Email            string        `json:"email"`
	Username         string        `json:"username"`
	Role             Role          `json:"role"`
	KYCStatus        KYCStatus     `json:"kyc_status,omitempty"`
	KYEStatus        KYCStatus     `json:"kye_status,omitempty"`
	AccountStatus    AccountStatus `json:"account_status"`
	IsActive         bool          `json:"is_active"`
	SuspensionReason string        `json:"suspension_reason,omitempty"`
	SuspendedAt      *time.Time    `json:"suspended_at,omitempty"`
	ReactivatedAt    *time.Time    `json:"reactivated_at,omitempty"`
	CreatedAt        time.Time     `json:"created_at"`
}

// AccountDirectoryResponse is the paginated response for GET /auth/accounts.
type AccountDirectoryResponse struct {
	Accounts []AccountDirectoryItem `json:"accounts"`
	Total    int                    `json:"total"`
	Page     int                    `json:"page"`
	Limit    int                    `json:"limit"`
}

// SuspendAccountRequest is the expected JSON body for POST /auth/accounts/suspend.
type SuspendAccountRequest struct {
	UserID string `json:"user_id,omitempty"`
	Reason string `json:"reason"`
}

// ReactivateAccountRequest is the expected JSON body for POST /auth/accounts/reactivate.
type ReactivateAccountRequest struct {
	UserID string `json:"user_id,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// RestoreKey is the public half of an Android restore key: the device, or a
// new device set up from its backup, signs in with the private half (saas-core issue
// #63). It is not a passkey, because it works without verifying the user.
type RestoreKey struct {
	CredentialID string     `bson:"_id"` // base64url
	UserID       string     `bson:"user_id"`
	PublicKey    []byte     `bson:"public_key"` // uncompressed P-256 point
	CreatedAt    time.Time  `bson:"created_at"`
	LastUsedAt   *time.Time `bson:"last_used_at,omitempty"`
}
