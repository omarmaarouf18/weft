// Package store provides a MongoDB-backed persistent data store for the auth-service.
// Replaces the previous in-memory implementation with production-grade database persistence.
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/logsafe"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/models"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/otpcrypto"
)

// MongoDB is a persistent store backed by MongoDB for user registration states
// and the employee action audit log.
type MongoDB struct {
	db                  *mongo.Database
	users               *mongo.Collection
	auditLog            *mongo.Collection
	reviewers           *mongo.Collection
	pendingSignups      *mongo.Collection
	pendingEmailChanges *mongo.Collection
	restoreKeys         *mongo.Collection
	cipher              *otpcrypto.Cipher // AES-256-GCM for OTP encryption at rest
}

// NewMongoDB wraps db (the service's database, opened by the mongo driver),
// ensures all required indexes exist, and keeps the AES-256-GCM cipher that
// encrypts OTPs at rest.
func NewMongoDB(ctx context.Context, db *mongo.Database, otpCipher *otpcrypto.Cipher) (*MongoDB, error) {
	s := &MongoDB{
		db:                  db,
		users:               db.Collection("users"),
		auditLog:            db.Collection("audit_log"),
		reviewers:           db.Collection("reviewers"),
		pendingSignups:      db.Collection("pending_signups"),
		pendingEmailChanges: db.Collection("pending_email_changes"),
		restoreKeys:         db.Collection("restore_keys"),
		cipher:              otpCipher,
	}

	if err := s.ensureIndexes(ctx); err != nil {
		return nil, fmt.Errorf("store: failed to create indexes: %w", err)
	}
	if err := s.ensureAdminAuditIndexes(ctx); err != nil {
		return nil, err
	}
	if err := s.ensureRestoreKeyIndexes(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// DropDatabase drops the associated database (primarily for integration tests).
func (s *MongoDB) DropDatabase(ctx context.Context) error {
	return s.db.Drop(ctx)
}

// DatabaseForTesting returns the internal database instance for test setup.
func (s *MongoDB) DatabaseForTesting() *mongo.Database {
	return s.db
}

// UpdateKYCStatus updates a user's KYC status (primarily for integration tests).
func (s *MongoDB) UpdateKYCStatus(ctx context.Context, userID string, status models.KYCStatus) error {
	_, err := s.users.UpdateOne(ctx, bson.M{"_id": userID}, bson.M{"$set": bson.M{"kyc_status": status}})
	return err
}

// UpdateUser applies an update query directly to the user record.
func (s *MongoDB) UpdateUser(ctx context.Context, userID string, update bson.M) error {
	_, err := s.users.UpdateOne(ctx, bson.M{"_id": userID}, update)
	return err
}

// UpdateUserConditional performs an UpdateOne matching both _id and statusField equal to expectedStatus.
// Returns (true, nil) if a document was matched and updated, (false, nil) if MatchedCount == 0 (race condition / status changed),
// or (false, err) on database error.
func (s *MongoDB) UpdateUserConditional(ctx context.Context, userID string, statusField string, expectedStatus models.KYCStatus, update bson.M) (bool, error) {
	filter := bson.M{
		"_id":       userID,
		statusField: expectedStatus,
	}
	res, err := s.users.UpdateOne(ctx, filter, update)
	if err != nil {
		return false, err
	}
	return res.MatchedCount > 0, nil
}

// GetPendingKYBKYE returns all users with pending KYB or KYE approval status.
func (s *MongoDB) GetPendingKYBKYE(ctx context.Context) ([]*models.User, error) {
	filter := bson.M{
		"$or": []bson.M{
			{"kyc_status": models.KYCPendingApproval},
			{"kye_status": models.KYCPendingApproval},
		},
	}
	cursor, err := s.users.Find(ctx, filter)
	if err != nil {
		return nil, err
	}
	var results []*models.User
	if err := cursor.All(ctx, &results); err != nil {
		return nil, err
	}
	return results, nil
}

// ListAccounts returns a paginated list of users matching search, role, and status filters, along with total count.
func (s *MongoDB) ListAccounts(ctx context.Context, search, role, status string, page, limit int) ([]*models.User, int, error) {
	if page < 1 {
		page = 1
	}
	if limit < 1 {
		limit = 20
	} else if limit > 100 {
		limit = 100
	}

	var andClauses []bson.M
	if role != "" {
		andClauses = append(andClauses, bson.M{"role": models.Role(role)})
	}
	if status == "suspended" {
		andClauses = append(andClauses, bson.M{"$or": []bson.M{
			{"account_status": models.AccountStatusSuspended},
			{"is_active": false},
		}})
	} else if status == "active" {
		andClauses = append(andClauses, bson.M{
			"account_status": bson.M{"$ne": models.AccountStatusSuspended},
			"is_active":      bson.M{"$ne": false},
		})
	}
	if strings.TrimSpace(search) != "" {
		trimmed := strings.TrimSpace(search)
		escaped := regexp.QuoteMeta(trimmed)
		andClauses = append(andClauses, bson.M{"$or": []bson.M{
			{"username": bson.M{"$regex": escaped, "$options": "i"}},
			{"email": bson.M{"$regex": escaped, "$options": "i"}},
			{"_id": trimmed},
		}})
	}

	filter := bson.M{}
	if len(andClauses) == 1 {
		filter = andClauses[0]
	} else if len(andClauses) > 1 {
		filter = bson.M{"$and": andClauses}
	}

	total, err := s.users.CountDocuments(ctx, filter)
	if err != nil {
		return nil, 0, err
	}

	findOpts := options.Find().
		SetSort(bson.D{{Key: "created_at", Value: -1}}).
		SetSkip(int64((page - 1) * limit)).
		SetLimit(int64(limit))

	cursor, err := s.users.Find(ctx, filter, findOpts)
	if err != nil {
		return nil, 0, err
	}
	defer cursor.Close(ctx)

	var results []*models.User
	if err := cursor.All(ctx, &results); err != nil {
		return nil, 0, err
	}
	if results == nil {
		results = []*models.User{}
	}
	return results, int(total), nil
}

// SuspendUser performs an atomic CAS update transitioning an account to suspended status.
// Returns (true, nil) if successfully suspended, (false, nil) if already suspended / matched 0, or (false, err) on error.
func (s *MongoDB) SuspendUser(ctx context.Context, userID, reason, reviewerID string) (bool, error) {
	now := time.Now().UTC()
	filter := bson.M{
		"_id": userID,
		"$or": []bson.M{
			{"account_status": bson.M{"$ne": models.AccountStatusSuspended}},
			{"is_active": true},
		},
	}
	update := bson.M{
		"$set": bson.M{
			"account_status":    models.AccountStatusSuspended,
			"is_active":         false,
			"suspension_reason": reason,
			"suspended_at":      now,
		},
	}
	res, err := s.users.UpdateOne(ctx, filter, update)
	if err != nil {
		return false, err
	}
	return res.MatchedCount > 0, nil
}

// ReactivateUser performs an atomic CAS update transitioning an account from suspended to active status.
// Returns (true, nil) if successfully reactivated, (false, nil) if already active / matched 0, or (false, err) on error.
func (s *MongoDB) ReactivateUser(ctx context.Context, userID, reason, reviewerID string) (bool, error) {
	now := time.Now().UTC()
	filter := bson.M{
		"_id": userID,
		"$or": []bson.M{
			{"account_status": models.AccountStatusSuspended},
			{"is_active": false},
		},
	}
	update := bson.M{
		"$set": bson.M{
			"account_status":    models.AccountStatusActive,
			"is_active":         true,
			"suspension_reason": "",
			"reactivated_at":    now,
		},
	}
	res, err := s.users.UpdateOne(ctx, filter, update)
	if err != nil {
		return false, err
	}
	return res.MatchedCount > 0, nil
}

// ensureIndexes creates unique and query-optimized indexes on all collections.
func (s *MongoDB) ensureIndexes(ctx context.Context) error {
	// Users: unique email index.
	_, err := s.users.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "email", Value: 1}},
		Options: options.Index().SetUnique(true),
	})
	if err != nil {
		return fmt.Errorf("users email index: %w", err)
	}

	// Pending email changes: unique user_id index.
	_, err = s.pendingEmailChanges.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "user_id", Value: 1}},
		Options: options.Index().SetUnique(true),
	})
	if err != nil {
		return fmt.Errorf("pending email changes user_id index: %w", err)
	}

	// Check for case-insensitive duplicate usernames before creating unique index
	dupPipeline := mongo.Pipeline{
		{{Key: "$group", Value: bson.D{
			{Key: "_id", Value: bson.D{{Key: "$toLower", Value: "$username"}}},
			{Key: "count", Value: bson.D{{Key: "$sum", Value: 1}}},
			{Key: "usernames", Value: bson.D{{Key: "$push", Value: "$username"}}},
		}}},
		{{Key: "$match", Value: bson.D{
			{Key: "count", Value: bson.D{{Key: "$gt", Value: 1}}},
			{Key: "_id", Value: bson.D{{Key: "$ne", Value: nil}}}, // skip empty/null usernames
		}}},
	}

	cursor, err := s.users.Aggregate(ctx, dupPipeline)
	if err == nil {
		defer cursor.Close(ctx)
		var duplicates []struct {
			ID        string   `bson:"_id"`
			Count     int      `bson:"count"`
			Usernames []string `bson:"usernames"`
		}
		if err := cursor.All(ctx, &duplicates); err == nil && len(duplicates) > 0 {
			var conflicts []string
			for _, dup := range duplicates {
				conflicts = append(conflicts, fmt.Sprintf("%q (matches: %v)", dup.ID, dup.Usernames))
			}
			logsafe.Printf("[MIGRATION ERROR] Cannot enable case-insensitive username uniqueness because duplicate usernames exist: %v. Please resolve these manually.", conflicts)
			return fmt.Errorf("case-insensitive duplicate usernames exist in database: %v", conflicts)
		}
	}

	// Drop old case-sensitive username index if it exists to prevent options conflict
	_ = s.users.Indexes().DropOne(ctx, "username_1")

	// Users: unique case-insensitive username index.
	_, err = s.users.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "username", Value: 1}},
		Options: options.Index().SetUnique(true).SetCollation(&options.Collation{
			Locale:   "en",
			Strength: 2, // Case-insensitive
		}),
	})
	if err != nil {
		return fmt.Errorf("users username unique index: %w", err)
	}

	// Users: owner_id index for employee lookups.
	_, err = s.users.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "owner_id", Value: 1}},
	})
	if err != nil {
		return fmt.Errorf("users owner_id index: %w", err)
	}

	// Users: role index.
	_, err = s.users.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "role", Value: 1}},
	})
	if err != nil {
		return fmt.Errorf("users role index: %w", err)
	}

	// Users: tenant_id index.
	_, err = s.users.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "tenant_id", Value: 1}},
	})
	if err != nil {
		return fmt.Errorf("users tenant_id index: %w", err)
	}

	// Users: phone sparse unique index (only users with phone set).
	_, err = s.users.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "phone", Value: 1}},
		Options: options.Index().SetUnique(true).SetSparse(true),
	})
	if err != nil {
		return fmt.Errorf("users phone index: %w", err)
	}

	// Users: closed accounts waiting to be erased.
	_, err = s.users.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "delete_after", Value: 1}},
		Options: options.Index().SetSparse(true),
	})
	if err != nil {
		return fmt.Errorf("users delete_after index: %w", err)
	}

	// Audit log: tenant_id index for filtered queries.
	_, err = s.auditLog.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "tenant_id", Value: 1}},
	})
	if err != nil {
		return fmt.Errorf("audit_log tenant_id index: %w", err)
	}

	// Audit log: one tenant's entries, newest first (GetAuditLog pages).
	_, err = s.auditLog.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "tenant_id", Value: 1}, {Key: "timestamp", Value: -1}, {Key: "_id", Value: -1}},
	})
	if err != nil {
		return fmt.Errorf("audit_log tenant_id+timestamp index: %w", err)
	}

	// Audit log: timestamp index for chronological ordering.
	_, err = s.auditLog.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "timestamp", Value: -1}},
	})
	if err != nil {
		return fmt.Errorf("audit_log timestamp index: %w", err)
	}

	// Reviewers: unique token index
	_, err = s.reviewers.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "token", Value: 1}},
		Options: options.Index().SetUnique(true),
	})
	if err != nil {
		return fmt.Errorf("reviewers token index: %w", err)
	}

	// Pending signups: unique email index.
	_, err = s.pendingSignups.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "email", Value: 1}},
		Options: options.Index().SetUnique(true),
	})
	if err != nil {
		return fmt.Errorf("pending_signups email index: %w", err)
	}

	logsafe.Printf("[AUTH-STORE] All indexes ensured")
	return nil
}

// ---------------------------------------------------------------------------
// User CRUD
// ---------------------------------------------------------------------------

// CreateUser stores a new user. Returns an error if the email already exists
// (enforced by the unique index on email).
func (s *MongoDB) CreateUser(ctx context.Context, user *models.User) error {
	_, err := s.users.InsertOne(ctx, user)
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			if strings.Contains(err.Error(), "username") {
				return fmt.Errorf("username already taken")
			}
			return fmt.Errorf("email already registered")
		}
		return fmt.Errorf("store: insert user: %w", err)
	}
	return nil
}

// DeleteUser deletes a user by ID.
func (s *MongoDB) DeleteUser(ctx context.Context, id string) error {
	_, err := s.users.DeleteOne(ctx, bson.M{"_id": id})
	if err != nil {
		return fmt.Errorf("store: delete user: %w", err)
	}
	return nil
}

// ScheduleDeletion closes the account until deleteAfter and forgets its
// devices, so that nothing is pushed to them meanwhile.
func (s *MongoDB) ScheduleDeletion(ctx context.Context, id string, deleteAfter time.Time) error {
	res, err := s.users.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{
		"delete_after":  deleteAfter,
		"device_tokens": []models.DeviceToken{},
	}})
	if err != nil {
		return fmt.Errorf("store: schedule deletion: %w", err)
	}
	if res.MatchedCount == 0 {
		return errors.New("store: schedule deletion: user not found")
	}
	return nil
}

// CancelDeletion reopens an account whose waiting time is not over at now. It
// reports false when it is over: AccountsDueForDeletion may already have
// returned the account, and an erase must not run on a reopened one.
func (s *MongoDB) CancelDeletion(ctx context.Context, id string, now time.Time) (bool, error) {
	res, err := s.users.UpdateOne(ctx,
		bson.M{"_id": id, "delete_after": bson.M{"$gt": now}},
		bson.M{"$unset": bson.M{"delete_after": ""}})
	if err != nil {
		return false, fmt.Errorf("store: cancel deletion: %w", err)
	}
	return res.MatchedCount > 0, nil
}

// AccountsDueForDeletion returns the closed accounts whose waiting time is
// over at now, longest due first.
func (s *MongoDB) AccountsDueForDeletion(ctx context.Context, now time.Time) ([]*models.User, error) {
	cur, err := s.users.Find(ctx, bson.M{"delete_after": bson.M{"$lte": now}}, options.Find().SetSort(bson.D{{Key: "delete_after", Value: 1}}))
	if err != nil {
		return nil, fmt.Errorf("store: accounts due for deletion: %w", err)
	}
	var due []*models.User
	if err := cur.All(ctx, &due); err != nil {
		return nil, fmt.Errorf("store: accounts due for deletion: %w", err)
	}
	return due, nil
}

// DeleteAccounts removes the user records and what hangs off them. The user
// records go last: while they exist, a failed account deletion can be retried.
func (s *MongoDB) DeleteAccounts(ctx context.Context, ids []string) error {
	if _, err := s.pendingEmailChanges.DeleteMany(ctx, bson.M{"user_id": bson.M{"$in": ids}}); err != nil {
		return fmt.Errorf("store: delete pending email changes: %w", err)
	}
	if _, err := s.users.DeleteMany(ctx, bson.M{"_id": bson.M{"$in": ids}}); err != nil {
		return fmt.Errorf("store: delete accounts: %w", err)
	}
	return nil
}

// GetByEmail retrieves a user by email. Returns nil if not found.
func (s *MongoDB) GetByEmail(ctx context.Context, email string) *models.User {
	var user models.User
	err := s.users.FindOne(ctx, bson.M{"email": email}).Decode(&user)
	if err != nil {
		return nil
	}
	return &user
}

// GetByUsername retrieves a user by username (case-insensitive search matching index).
func (s *MongoDB) GetByUsername(ctx context.Context, username string) *models.User {
	var user models.User
	opts := options.FindOne().SetCollation(&options.Collation{
		Locale:   "en",
		Strength: 2,
	})
	err := s.users.FindOne(ctx, bson.M{"username": username}, opts).Decode(&user)
	if err != nil {
		return nil
	}
	return &user
}

// GetByID retrieves a user by ID (_id). Returns nil if not found.
func (s *MongoDB) GetByID(ctx context.Context, id string) *models.User {
	var user models.User
	err := s.users.FindOne(ctx, bson.M{"_id": id}).Decode(&user)
	if err != nil {
		return nil
	}
	return &user
}

// ---------------------------------------------------------------------------
// OTP operations — AES-256-GCM encrypted at rest
// ---------------------------------------------------------------------------

// SetOTP encrypts the OTP code via AES-256-GCM and stores the ciphertext
// in MongoDB. The plaintext OTP never touches the database.
func (s *MongoDB) SetOTP(ctx context.Context, email, otp string) error {
	encrypted, err := s.cipher.Encrypt(otp)
	if err != nil {
		return fmt.Errorf("store: OTP encryption failed: %w", err)
	}

	expiresAt := time.Now().Add(5 * time.Minute)

	result, err := s.users.UpdateOne(ctx,
		bson.M{"email": email},
		bson.M{"$set": bson.M{
			"otp_code":       encrypted,
			"otp_verified":   false,
			"otp_expires_at": expiresAt,
			// A fresh code invalidates any previously issued phase-2 reset
			// token (rotation on resend): the old token's holder must
			// re-verify, never ride out the old token's window.
			"reset_token_hash":       "",
			"reset_token_expires_at": time.Time{},
		}},
	)
	if err != nil {
		return fmt.Errorf("store: set OTP: %w", err)
	}
	if result.MatchedCount == 0 {
		return fmt.Errorf("user %q not found", email)
	}
	return nil
}

// VerifyOTP decrypts the stored OTP ciphertext and compares it against
// the plaintext code submitted by the user. This ensures the /verify
// endpoint functions identically to the production flow.
func (s *MongoDB) VerifyOTP(ctx context.Context, email, otp string) error {
	return s.consumeOTP(ctx, email, otp, nil)
}

// ResetTokenTTL is the independent lifetime of a phase-2 password-reset
// token, measured from successful phase-1 verification — NOT from code send
// time (otp_expires_at is the wrong clock for this: it would let a verified
// but abandoned reset stay exploitable for the remainder of the original
// send-to-expiry window).
const ResetTokenTTL = 10 * time.Minute

// VerifyOTPAndIssueResetToken validates the phase-1 code exactly like
// VerifyOTP, and — in the SAME atomic FindOneAndUpdate — mints a
// single-use phase-2 reset token: 32 crypto/rand bytes (base64url),
// stored as a SHA-256 hex digest (raw value never persisted, same
// principle as the OTP ciphertext), expiring ResetTokenTTL after
// verification. The atomic consume means the ciphertext race protection
// (resend supersede / racing verifier) extends to the token fields for
// free: no second write, no window where the code is consumed but the
// token is missing. Returns the RAW token for the one response that may
// carry it; callers must never log or persist it.
func (s *MongoDB) VerifyOTPAndIssueResetToken(ctx context.Context, email, otp string) (string, error) {
	var entropy [32]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return "", fmt.Errorf("store: reset token entropy failed: %w", err)
	}
	raw := base64.RawURLEncoding.EncodeToString(entropy[:])
	if err := s.consumeOTP(ctx, email, otp, bson.M{
		"reset_token_hash":       hashToken(raw),
		"reset_token_expires_at": time.Now().Add(ResetTokenTTL),
	}); err != nil {
		return "", err
	}
	return raw, nil
}

// VerifyResetToken checks a presented phase-2 token against the stored
// digest and its independent expiry. Unknown email, no token issued,
// wrong token, and expired token ALL return an error the caller maps to
// the same generic response (no oracle). The presented digest is computed
// unconditionally, before the user lookup branches.
func (s *MongoDB) VerifyResetToken(ctx context.Context, email, token string) (*models.User, error) {
	presented := hashToken(token)
	user := s.GetByEmail(ctx, email)
	if user == nil {
		return nil, fmt.Errorf("no reset token for %q", email)
	}
	if user.ResetTokenHash == "" {
		return nil, fmt.Errorf("no reset token for %q", email)
	}
	if subtle.ConstantTimeCompare([]byte(presented), []byte(user.ResetTokenHash)) != 1 {
		return nil, fmt.Errorf("invalid reset token")
	}
	if user.ResetTokenExpiresAt.IsZero() || user.ResetTokenExpiresAt.Before(time.Now()) {
		return nil, fmt.Errorf("reset token expired")
	}
	return user, nil
}

// consumeOTP holds the shared verify-and-consume core: fetch, decrypt,
// constant-time compare, then atomically consume ONLY if the stored
// ciphertext is still exactly what was validated. extraSet, when non-nil,
// is merged into the same atomic update (phase-2 token minting).
func (s *MongoDB) consumeOTP(ctx context.Context, email, otp string, extraSet bson.M) error {
	// Fetch the user to get the encrypted OTP.
	user := s.GetByEmail(ctx, email)
	if user == nil {
		return fmt.Errorf("user %q not found", email)
	}
	if user.OTPCode == "" {
		return fmt.Errorf("no OTP pending for %q", email)
	}

	// Check if OTP has expired
	if !user.OTPExpiresAt.IsZero() && user.OTPExpiresAt.Before(time.Now()) {
		// Clear the expired code
		_, _ = s.users.UpdateOne(ctx,
			bson.M{"email": email},
			bson.M{"$set": bson.M{"otp_code": ""}},
		)
		return fmt.Errorf("OTP has expired")
	}

	// Decrypt the stored OTP and compare against the submitted plaintext.
	decrypted, err := s.cipher.Decrypt(user.OTPCode)
	if err != nil {
		return fmt.Errorf("store: OTP decryption failed: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(decrypted), []byte(otp)) != 1 {
		return fmt.Errorf("invalid OTP")
	}

	// Consume atomically ONLY if the stored ciphertext is still exactly what
	// we just validated. AES-GCM encrypts each issued code under a fresh
	// random nonce, so the ciphertext doubles as an opaque one-time handle:
	//   - a concurrent SetOTP (resend) replaces it -> this consume misses,
	//     correctly rejecting the superseded code;
	//   - a competing verifier clears it first -> this consume misses too,
	//     so one code can never yield two successes (QA audit Q7).
	// Any extraSet fields (e.g. the phase-2 reset token) ride in this same
	// write, inheriting the race protection with no second round trip.
	setFields := bson.M{"otp_verified": true, "otp_code": ""}
	for k, v := range extraSet {
		setFields[k] = v
	}
	res := s.users.FindOneAndUpdate(ctx,
		bson.M{"email": email, "otp_code": user.OTPCode},
		bson.M{"$set": setFields},
	)
	if res.Err() != nil {
		if errors.Is(res.Err(), mongo.ErrNoDocuments) {
			// Superseded by a resend or already consumed by a racing verify;
			// same generic rejection as a wrong code (anti-enumeration).
			return fmt.Errorf("invalid OTP")
		}
		return fmt.Errorf("store: verify OTP: %w", res.Err())
	}
	return nil
}

// ---------------------------------------------------------------------------
// Pending Signup Operations (Pre-Confirmation Accounts)
// ---------------------------------------------------------------------------

// SetPendingSignup encrypts the OTP code via AES-256-GCM and stores the pending signup
// payload in MongoDB under the pending_signups collection. If a pending signup already
// exists for this email, it is overwritten.
func (s *MongoDB) SetPendingSignup(ctx context.Context, email string, pending *models.PendingSignup, otp string) error {
	encrypted, err := s.cipher.Encrypt(otp)
	if err != nil {
		return fmt.Errorf("store: OTP encryption failed: %w", err)
	}

	pending.Email = email
	pending.OTPCode = encrypted
	pending.OTPExpiresAt = time.Now().Add(5 * time.Minute)
	if pending.CreatedAt.IsZero() {
		pending.CreatedAt = time.Now().UTC()
	}

	opts := options.Replace().SetUpsert(true)
	_, err = s.pendingSignups.ReplaceOne(ctx, bson.M{"email": email}, pending, opts)
	if err != nil {
		return fmt.Errorf("store: set pending signup: %w", err)
	}
	return nil
}

// GetPendingSignup retrieves an unverified pending signup payload by email. Returns nil if not found.
func (s *MongoDB) GetPendingSignup(ctx context.Context, email string) *models.PendingSignup {
	var pending models.PendingSignup
	err := s.pendingSignups.FindOne(ctx, bson.M{"email": email}).Decode(&pending)
	if err != nil {
		return nil
	}
	return &pending
}

// GetAndConsumePendingSignup validates the submitted OTP against the pending signup record.
// On success, it atomically deletes the pending signup from MongoDB to prevent replay attacks,
// and returns the pending signup payload.
func (s *MongoDB) GetAndConsumePendingSignup(ctx context.Context, email, otp string) (*models.PendingSignup, error) {
	var pending models.PendingSignup
	err := s.pendingSignups.FindOne(ctx, bson.M{"email": email}).Decode(&pending)
	if err != nil {
		return nil, fmt.Errorf("pending signup for %q not found", email)
	}

	if !pending.OTPExpiresAt.IsZero() && pending.OTPExpiresAt.Before(time.Now()) {
		_, _ = s.pendingSignups.DeleteOne(ctx, bson.M{"email": email})
		return nil, fmt.Errorf("OTP has expired")
	}

	decrypted, err := s.cipher.Decrypt(pending.OTPCode)
	if err != nil {
		return nil, fmt.Errorf("store: OTP decryption failed: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(decrypted), []byte(otp)) != 1 {
		return nil, fmt.Errorf("invalid OTP")
	}

	// Atomic deletion with CAS on exact OTPCode ciphertext to prevent race conditions
	var consumed models.PendingSignup
	res := s.pendingSignups.FindOneAndDelete(ctx, bson.M{
		"email":    email,
		"otp_code": pending.OTPCode,
	})
	if err := res.Decode(&consumed); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, fmt.Errorf("OTP has already been consumed")
		}
		return nil, fmt.Errorf("failed to consume pending signup: %w", err)
	}

	return &consumed, nil
}

// ---------------------------------------------------------------------------
// Pending Email Change Operations
// ---------------------------------------------------------------------------

// SetPendingEmailChange encrypts the OTP code via AES-256-GCM and stores the pending email change
// payload in MongoDB under the pending_email_changes collection. If a pending request already
// exists for this userID, it is overwritten.
func (s *MongoDB) SetPendingEmailChange(ctx context.Context, userID string, pending *models.PendingEmailChange, otp string) error {
	encrypted, err := s.cipher.Encrypt(otp)
	if err != nil {
		return fmt.Errorf("store: OTP encryption failed: %w", err)
	}

	pending.UserID = userID
	pending.OTPCode = encrypted
	if pending.OTPExpiresAt.IsZero() {
		pending.OTPExpiresAt = time.Now().Add(5 * time.Minute)
	}
	if pending.CreatedAt.IsZero() {
		pending.CreatedAt = time.Now().UTC()
	}

	opts := options.Replace().SetUpsert(true)
	_, err = s.pendingEmailChanges.ReplaceOne(ctx, bson.M{"user_id": userID}, pending, opts)
	if err != nil {
		return fmt.Errorf("store: set pending email change: %w", err)
	}
	return nil
}

// GetPendingEmailChange retrieves an unverified pending email change payload by userID. Returns nil if not found.
func (s *MongoDB) GetPendingEmailChange(ctx context.Context, userID string) *models.PendingEmailChange {
	var pending models.PendingEmailChange
	err := s.pendingEmailChanges.FindOne(ctx, bson.M{"user_id": userID}).Decode(&pending)
	if err != nil {
		return nil
	}
	return &pending
}

// GetAndConsumePendingEmailChange validates the submitted OTP against the pending email change record.
// It uses an atomic FindOneAndDelete operation to retrieve and remove the record in a single
// round trip, guaranteeing single-use consumption and preventing concurrent replay races.
func (s *MongoDB) GetAndConsumePendingEmailChange(ctx context.Context, userID, otp string) (*models.PendingEmailChange, error) {
	var pending models.PendingEmailChange
	err := s.pendingEmailChanges.FindOneAndDelete(ctx, bson.M{"user_id": userID}).Decode(&pending)
	if err != nil {
		return nil, fmt.Errorf("pending email change for user %q not found", userID)
	}

	if !pending.OTPExpiresAt.IsZero() && pending.OTPExpiresAt.Before(time.Now()) {
		return nil, fmt.Errorf("OTP has expired")
	}

	decrypted, err := s.cipher.Decrypt(pending.OTPCode)
	if err != nil {
		return nil, fmt.Errorf("store: OTP decryption failed: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(decrypted), []byte(otp)) != 1 {
		return nil, fmt.Errorf("invalid OTP")
	}

	return &pending, nil
}

// UpdateEmail updates a user's email address in MongoDB.
func (s *MongoDB) UpdateEmail(ctx context.Context, userID, newEmail string) error {
	res, err := s.users.UpdateOne(ctx, bson.M{"_id": userID}, bson.M{"$set": bson.M{"email": newEmail}})
	if err != nil {
		return fmt.Errorf("store: update email: %w", err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("user %q not found", userID)
	}
	return nil
}

// StartOTPCleanup periodically sweeps MongoDB and invalidates expired OTPs and pending signups.
func (s *MongoDB) StartOTPCleanup(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			now := time.Now()
			_, err := s.users.UpdateMany(ctx,
				bson.M{
					"otp_code":       bson.M{"$ne": ""},
					"otp_expires_at": bson.M{"$lt": now},
				},
				bson.M{"$set": bson.M{"otp_code": ""}},
			)
			if err != nil {
				logsafe.Printf("[AUTH-STORE] Failed to sweep expired OTPs: %v", err)
			}

			_, err = s.pendingSignups.DeleteMany(ctx, bson.M{
				"otp_expires_at": bson.M{"$lt": now},
			})
			if err != nil {
				logsafe.Printf("[AUTH-STORE] Failed to sweep expired pending signups: %v", err)
			}

			_, err = s.pendingEmailChanges.DeleteMany(ctx, bson.M{
				"otp_expires_at": bson.M{"$lt": now},
			})
			if err != nil {
				logsafe.Printf("[AUTH-STORE] Failed to sweep expired pending email changes: %v", err)
			}
		}
	}()
}

// ---------------------------------------------------------------------------
// KYE (Know Your Employee) operations
// ---------------------------------------------------------------------------

// GetEmployeesByOwner returns all employees bound to the given owner ID.
// A query or decode failure is returned, never folded into an empty list:
// callers that act on "every employee" (SEC-07b suspension cascade) must be
// able to tell "no employees" from "lookup failed".
func (s *MongoDB) GetEmployeesByOwner(ctx context.Context, ownerID string) ([]*models.User, error) {
	cursor, err := s.users.Find(ctx, bson.M{
		"role": models.RoleEmployee,
		"$or": []bson.M{
			{"owner_id": ownerID},
			{"tenant_id": ownerID},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("get employees by owner: %w", err)
	}
	defer cursor.Close(ctx)

	var employees []*models.User
	if err := cursor.All(ctx, &employees); err != nil {
		return nil, fmt.Errorf("get employees by owner: decode: %w", err)
	}
	return employees, nil
}

// ToggleEmployeeActive sets the IsActive status for an employee.
// Only the employee's bound owner (verified by ownerID) can perform this.
func (s *MongoDB) ToggleEmployeeActive(ctx context.Context, employeeEmail, ownerID string, active bool) error {
	result, err := s.users.UpdateOne(ctx,
		bson.M{
			"email":    employeeEmail,
			"role":     models.RoleEmployee,
			"owner_id": ownerID,
		},
		bson.M{"$set": bson.M{"is_active": active}},
	)
	if err != nil {
		return fmt.Errorf("store: toggle employee: %w", err)
	}
	if result.MatchedCount == 0 {
		// Determine the specific error.
		user := s.GetByEmail(ctx, employeeEmail)
		if user == nil {
			return fmt.Errorf("employee %q not found", employeeEmail)
		}
		if user.Role != models.RoleEmployee {
			return fmt.Errorf("user %q is not an employee", employeeEmail)
		}
		return fmt.Errorf("owner mismatch: employee %q does not belong to owner %q", employeeEmail, ownerID)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Audit Log (Action Server)
// ---------------------------------------------------------------------------

// AppendAudit records an employee action in the audit log.
func (s *MongoDB) AppendAudit(ctx context.Context, entry models.AuditEntry) error {
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now().UTC()
	}
	if entry.ID == "" {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			return fmt.Errorf("generate audit id: %w", err)
		}
		entry.ID = fmt.Sprintf("audit-%x", b)
	}

	_, err := s.auditLog.InsertOne(ctx, entry)
	if err != nil {
		logsafe.Printf("[AUTH-STORE] Failed to insert audit entry: %v", err)
		return fmt.Errorf("store: insert audit entry: %w", err)
	}
	return nil
}

// ErrInvalidAuditCursor is returned by GetAuditLog for a cursor it did not issue.
var ErrInvalidAuditCursor = errors.New("store: invalid audit log cursor")

// encodeAuditCursor builds the opaque cursor that resumes after entry e.
// MongoDB stores timestamps in milliseconds, so nothing is lost here.
func encodeAuditCursor(e models.AuditEntry) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(e.Timestamp.UnixMilli(), 10) + "|" + e.ID))
}

func decodeAuditCursor(cursor string) (time.Time, string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return time.Time{}, "", ErrInvalidAuditCursor
	}
	millis, id, ok := strings.Cut(string(raw), "|")
	if !ok || id == "" {
		return time.Time{}, "", ErrInvalidAuditCursor
	}
	ms, err := strconv.ParseInt(millis, 10, 64)
	if err != nil {
		return time.Time{}, "", ErrInvalidAuditCursor
	}
	return time.UnixMilli(ms).UTC(), id, nil
}

// GetAuditLog returns up to limit audit entries, newest first, optionally
// filtered by tenant (owner) ID; an empty tenantID matches every tenant.
// cursor is empty for the first page, otherwise the nextCursor of the previous
// one. nextCursor is empty on the last page.
func (s *MongoDB) GetAuditLog(ctx context.Context, tenantID string, limit int, cursor string) (entries []models.AuditEntry, nextCursor string, err error) {
	if limit <= 0 {
		return nil, "", fmt.Errorf("store: audit log limit must be positive, got %d", limit)
	}
	filter := bson.M{}
	if tenantID != "" {
		filter["tenant_id"] = tenantID
	}
	if cursor != "" {
		ts, id, err := decodeAuditCursor(cursor)
		if err != nil {
			return nil, "", err
		}
		// The top-level $lte bounds the index scan; the $or breaks ties.
		filter["timestamp"] = bson.M{"$lte": ts}
		filter["$or"] = []bson.M{
			{"timestamp": bson.M{"$lt": ts}},
			{"_id": bson.M{"$lt": id}},
		}
	}

	// One extra entry tells whether there is another page.
	opts := options.Find().
		SetSort(bson.D{{Key: "timestamp", Value: -1}, {Key: "_id", Value: -1}}).
		SetLimit(int64(limit) + 1)
	cur, err := s.auditLog.Find(ctx, filter, opts)
	if err != nil {
		return nil, "", fmt.Errorf("store: find audit entries: %w", err)
	}
	if err := cur.All(ctx, &entries); err != nil {
		return nil, "", fmt.Errorf("store: decode audit entries: %w", err)
	}
	if len(entries) > limit {
		entries = entries[:limit]
		nextCursor = encodeAuditCursor(entries[limit-1])
	}
	return entries, nextCursor, nil
}

// AuditCount returns the total number of audit entries.
func (s *MongoDB) AuditCount(ctx context.Context) int {
	count, err := s.auditLog.CountDocuments(ctx, bson.M{})
	if err != nil {
		logsafe.Printf("[AUTH-STORE] AuditCount error: %v", err)
		return 0
	}
	return int(count)
}

// hashToken returns the SHA-256 hex digest used for bearer-token storage at
// rest. Raw tokens are never persisted; lookups hash the presented credential
// before querying, with a plaintext fallback for rows written before this
// hardening (migration window).
func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// MatchesStoredReviewerCredential reports whether a presented raw reviewer
// token corresponds to the stored credential. Accepts both credential eras:
// the current SHA-256-digest-at-rest form and the legacy plaintext form. The
// caller has already narrowed to exactly one candidate row via
// GetReviewerByToken, so this is the constant-time confirmation step — it must
// compare digest-vs-presented for hashed rows (the raw value is never stored),
// and raw-vs-raw for legacy rows.
func MatchesStoredReviewerCredential(stored, presented string) bool {
	if subtle.ConstantTimeCompare([]byte(stored), []byte(presented)) == 1 {
		return true
	}
	return subtle.ConstantTimeCompare([]byte(stored), []byte(hashToken(presented))) == 1
}

// AddReviewer saves a new reviewer to the reviewers collection.
// The token is stored as a SHA-256 digest, never plaintext.
func (s *MongoDB) AddReviewer(ctx context.Context, rev *models.Reviewer) error {
	rev.Token = hashToken(rev.Token)
	_, err := s.reviewers.InsertOne(ctx, rev)
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return fmt.Errorf("reviewer with ID or token already exists: %w", err)
		}
		return err
	}
	return nil
}

// GetReviewerByID fetches a reviewer by ID.
func (s *MongoDB) GetReviewerByID(ctx context.Context, id string) (*models.Reviewer, error) {
	var rev models.Reviewer
	err := s.reviewers.FindOne(ctx, bson.M{"_id": id}).Decode(&rev)
	if err != nil {
		return nil, err
	}
	return &rev, nil
}

// GetReviewerByToken fetches a reviewer by their unique token. The presented
// credential is hashed before querying; if no digest row matches, a legacy
// plaintext lookup runs once so credentials issued before the at-rest
// hashing migration keep working until re-onboarded.
func (s *MongoDB) GetReviewerByToken(ctx context.Context, token string) (*models.Reviewer, error) {
	var rev models.Reviewer
	err := s.reviewers.FindOne(ctx, bson.M{"token": hashToken(token)}).Decode(&rev)
	if err != nil {
		err = s.reviewers.FindOne(ctx, bson.M{"token": token}).Decode(&rev)
	}
	if err != nil {
		return nil, err
	}
	return &rev, nil
}

// ---------------------------------------------------------------------------
// Device Token Operations (FCM Push Notifications)
// ---------------------------------------------------------------------------

// UpsertDeviceToken adds or updates a device token on a user record without duplicates.
// locale ("ar" | "en", PUSH-L10N) is stored per token; empty (a legacy app)
// removes it, so pushes to that token keep the sender's English text.
func (s *MongoDB) UpsertDeviceToken(ctx context.Context, userID, tokenStr, platform, locale string) error {
	if strings.TrimSpace(tokenStr) == "" {
		return fmt.Errorf("device token cannot be empty")
	}
	if platform == "" {
		platform = "android"
	}

	entry := models.DeviceToken{
		Token:     tokenStr,
		Platform:  platform,
		Locale:    locale,
		UpdatedAt: time.Now().UTC(),
	}
	refresh := deviceTokenRefresh(entry)

	// 1. Try to update an existing matching token in-place
	res, err := s.users.UpdateOne(ctx,
		bson.M{"_id": userID, "device_tokens.token": tokenStr},
		refresh,
	)
	if err != nil {
		return fmt.Errorf("store: update existing device token: %w", err)
	}
	if res.MatchedCount > 0 {
		return nil
	}

	// 2. Token does not exist in array yet: push it atomically guarded by $ne to avoid duplicate race conditions
	res, err = s.users.UpdateOne(ctx,
		bson.M{
			"_id":                 userID,
			"device_tokens.token": bson.M{"$ne": tokenStr},
		},
		bson.M{"$push": bson.M{"device_tokens": entry}},
	)
	if err != nil {
		return fmt.Errorf("store: push device token: %w", err)
	}
	if res.MatchedCount > 0 {
		return nil
	}

	// If MatchedCount is 0, either user does not exist or a concurrent worker inserted the token just now
	var u models.User
	if err := s.users.FindOne(ctx, bson.M{"_id": userID}).Decode(&u); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return fmt.Errorf("user %q not found", userID)
		}
		return fmt.Errorf("store: verify user existence: %w", err)
	}

	// If user exists, the token was inserted concurrently by another request. Refresh it.
	_, err = s.users.UpdateOne(ctx,
		bson.M{"_id": userID, "device_tokens.token": tokenStr},
		refresh,
	)
	if err != nil {
		return fmt.Errorf("store: update concurrent device token: %w", err)
	}
	return nil
}

// deviceTokenRefresh is the in-place update of an already registered token.
func deviceTokenRefresh(entry models.DeviceToken) bson.M {
	set := bson.M{
		"device_tokens.$.platform":   entry.Platform,
		"device_tokens.$.updated_at": entry.UpdatedAt,
	}
	if entry.Locale == "" {
		return bson.M{"$set": set, "$unset": bson.M{"device_tokens.$.locale": ""}}
	}
	set["device_tokens.$.locale"] = entry.Locale
	return bson.M{"$set": set}
}

// RemoveDeviceToken unregisters a specific device token (or all tokens if tokenStr is empty) from a user record.
func (s *MongoDB) RemoveDeviceToken(ctx context.Context, userID, tokenStr string) error {
	var update bson.M
	if strings.TrimSpace(tokenStr) == "" {
		update = bson.M{"$set": bson.M{"device_tokens": []models.DeviceToken{}}}
	} else {
		update = bson.M{"$pull": bson.M{"device_tokens": bson.M{"token": tokenStr}}}
	}

	res, err := s.users.UpdateOne(ctx, bson.M{"_id": userID}, update)
	if err != nil {
		return fmt.Errorf("store: remove device token: %w", err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("user %q not found", userID)
	}
	return nil
}

// RemoveDeviceTokenFromAnyUser removes a device token from every user record
// that holds it and returns how many user records were changed.
//
// The push cleanup runs in the notification-service, which knows the token but
// not necessarily the account that still owns it (a stale token may have been
// re-registered by another account in the meantime), so the removal must not
// be scoped to one user ID.
func (s *MongoDB) RemoveDeviceTokenFromAnyUser(ctx context.Context, tokenStr string) (int64, error) {
	if strings.TrimSpace(tokenStr) == "" {
		return 0, fmt.Errorf("device token cannot be empty")
	}

	res, err := s.users.UpdateMany(ctx,
		bson.M{"device_tokens.token": tokenStr},
		bson.M{"$pull": bson.M{"device_tokens": bson.M{"token": tokenStr}}},
	)
	if err != nil {
		return 0, fmt.Errorf("store: remove device token from all users: %w", err)
	}
	return res.ModifiedCount, nil
}

// GetOverviewStats returns counts for pending KYB/KYE, accounts created today, accounts created in the last 7 days, and suspended accounts.
func (s *MongoDB) GetOverviewStats(ctx context.Context) (pendingKYC int64, newToday int64, new7d int64, suspended int64, err error) {
	now := time.Now().UTC()
	startOfToday := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	sevenDaysAgo := now.AddDate(0, 0, -7)

	// Pending KYB/KYE
	pendingFilter := bson.M{
		"$or": []bson.M{
			{"kyc_status": models.KYCPendingApproval},
			{"kye_status": models.KYCPendingApproval},
		},
	}
	pendingKYC, err = s.users.CountDocuments(ctx, pendingFilter)
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("failed to count pending kyc/kye: %w", err)
	}

	// New accounts today
	newTodayFilter := bson.M{
		"created_at": bson.M{"$gte": startOfToday},
	}
	newToday, err = s.users.CountDocuments(ctx, newTodayFilter)
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("failed to count new accounts today: %w", err)
	}

	// New accounts last 7 days
	new7dFilter := bson.M{
		"created_at": bson.M{"$gte": sevenDaysAgo},
	}
	new7d, err = s.users.CountDocuments(ctx, new7dFilter)
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("failed to count new accounts 7d: %w", err)
	}

	// Suspended accounts
	suspendedFilter := bson.M{
		"$or": []bson.M{
			{"account_status": models.AccountStatusSuspended},
			{"is_active": false},
		},
	}
	suspended, err = s.users.CountDocuments(ctx, suspendedFilter)
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("failed to count suspended accounts: %w", err)
	}

	return pendingKYC, newToday, new7d, suspended, nil
}

// GetUserByPhone looks up a user by exact phone number match.
func (s *MongoDB) GetUserByPhone(ctx context.Context, phone string) (*models.User, error) {
	if s == nil || s.users == nil || phone == "" {
		return nil, nil
	}
	var user models.User
	err := s.users.FindOne(ctx, bson.M{"phone": phone}).Decode(&user)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, nil
		}
		return nil, err
	}
	return &user, nil
}

// AudienceLookup resolves active user IDs for admin notifications according to audience criteria, skipping suspended accounts.
func (s *MongoDB) AudienceLookup(ctx context.Context, kind, userID, email, phone, role, tenantID string, page, limit int) ([]string, int, error) {
	if s == nil || s.users == nil {
		return nil, 0, nil
	}
	if page < 1 {
		page = 1
	}
	if limit < 1 {
		limit = 500
	} else if limit > 1000 {
		limit = 1000
	}

	activeFilter := bson.M{
		"account_status": bson.M{"$ne": models.AccountStatusSuspended},
		"is_active":      bson.M{"$ne": false},
	}

	var andClauses []bson.M
	andClauses = append(andClauses, activeFilter)

	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "user":
		var userMatches []bson.M
		if trimmedID := strings.TrimSpace(userID); trimmedID != "" {
			userMatches = append(userMatches, bson.M{"_id": trimmedID})
		}
		if trimmedEmail := strings.TrimSpace(email); trimmedEmail != "" {
			userMatches = append(userMatches, bson.M{"email": trimmedEmail})
		}
		if trimmedPhone := strings.TrimSpace(phone); trimmedPhone != "" {
			userMatches = append(userMatches, bson.M{"phone": trimmedPhone})
		}
		if len(userMatches) == 0 {
			return []string{}, 0, nil
		}
		if len(userMatches) == 1 {
			andClauses = append(andClauses, userMatches[0])
		} else {
			andClauses = append(andClauses, bson.M{"$or": userMatches})
		}

	case "role":
		r := strings.ToLower(strings.TrimSpace(role))
		switch r {
		case "customers", "customer", "clients", "client", "users", "user":
			andClauses = append(andClauses, bson.M{"role": bson.M{"$in": []string{"client", "user"}}})
		case "owners", "owner":
			andClauses = append(andClauses, bson.M{"role": "owner"})
		case "couriers", "courier", "employees", "employee":
			andClauses = append(andClauses, bson.M{"role": "employee"})
		default:
			if r != "" {
				andClauses = append(andClauses, bson.M{"role": r})
			}
		}

	case "tenant":
		tID := strings.TrimSpace(tenantID)
		if tID == "" {
			return []string{}, 0, nil
		}
		andClauses = append(andClauses, bson.M{"$or": []bson.M{
			{"_id": tID, "role": "owner"},
			{"owner_id": tID},
			{"tenant_id": tID},
		}})

	case "everyone":
		// Only activeFilter applies

	default:
		return []string{}, 0, fmt.Errorf("unsupported audience kind %q", kind)
	}

	filter := bson.M{"$and": andClauses}
	total, err := s.users.CountDocuments(ctx, filter)
	if err != nil {
		return nil, 0, err
	}

	opts := options.Find().
		SetProjection(bson.M{"_id": 1}).
		SetSort(bson.D{{Key: "_id", Value: 1}}).
		SetSkip(int64((page - 1) * limit)).
		SetLimit(int64(limit))

	cursor, err := s.users.Find(ctx, filter, opts)
	if err != nil {
		return nil, 0, err
	}
	defer cursor.Close(ctx)

	var results []struct {
		ID string `bson:"_id"`
	}
	if err := cursor.All(ctx, &results); err != nil {
		return nil, 0, err
	}

	userIDs := make([]string, len(results))
	for i, r := range results {
		userIDs[i] = r.ID
	}
	return userIDs, int(total), nil
}
