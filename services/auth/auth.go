package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth"
	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/kit/service"
)

// Channels a code can be sent through.
const (
	ChannelEmail = "email"
	ChannelPhone = "phone"
)

// Config holds the auth policy.
type Config struct {
	AccessTTL   time.Duration
	RefreshTTL  time.Duration
	OTPTTL      time.Duration
	MaxAttempts int
	DefaultRole string
	Channels    []string
}

// Auth implements the HTTP handlers.
type Auth struct {
	cfg     Config
	jwt     *jwt.Manager
	users   UserStore
	kv      KV
	senders map[string]Sender
	otpKey  []byte
	// refreshMAC authenticates the stored refresh records. The key-value store
	// is shared with other services: whoever can write it must not be able to
	// make up a session for any user.
	refreshMAC []byte
	// tokenMAC signs the refresh tokens themselves (refresh_token.go).
	tokenMAC    []byte
	destLimiter *ratelimit.RateLimiter
	ipLimiter   *ratelimit.RateLimiter
	// verifyLimiter bounds the codes one address may try over all
	// destinations: the lockout and the budget below are per destination, so
	// alone they let one client try a few codes for each of many people.
	verifyLimiter *ratelimit.RateLimiter
	// lockout counts wrong codes per destination across codes: 5 failures
	// within 24h lock verification for 30s, doubling up to 5 minutes.
	lockout *ratelimit.AuthRateLimiter
	// attempts charges every verification of a code before the code is
	// compared, atomically in the shared limits store, so parallel guesses
	// cannot compare more than MaxAttempts times per issued code.
	attempts ratelimit.Store
	log      *slog.Logger
	svc      *service.Service
	// signing is the Ed25519 key set behind /jwks.
	signing *jwt.SigningKeys
	// callers names the services allowed on /internal/users/.
	callers []string
}

var (
	emailRe = regexp.MustCompile(`^[a-z0-9._%+\-]+@[a-z0-9.\-]+\.[a-z]{2,}$`)
	phoneRe = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)
)

// normalize validates and canonicalizes a destination.
func normalize(channel, dest string) (string, error) {
	dest = strings.TrimSpace(dest)
	switch channel {
	case ChannelEmail:
		dest = strings.ToLower(dest)
		if len(dest) > 254 || !emailRe.MatchString(dest) {
			return "", errors.New("invalid email address")
		}
	case ChannelPhone:
		dest = strings.NewReplacer(" ", "", "-", "", "(", "", ")", "").Replace(dest)
		if !phoneRe.MatchString(dest) {
			return "", errors.New("phone number must be in international format, for example +201001234567")
		}
	default:
		return "", errors.New("unsupported channel")
	}
	return dest, nil
}

// randomSecret is a dev-only key: 32 random bytes, hex.
func randomSecret() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("auth: no randomness: " + err.Error())
	}
	return hex.EncodeToString(b)
}

func deriveKey(secret, purpose string) []byte {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte("weft/auth/" + purpose))
	return m.Sum(nil)
}

func (a *Auth) codeHash(channel, dest, code string) string {
	m := hmac.New(sha256.New, a.otpKey)
	m.Write([]byte(channel + "\x00" + dest + "\x00" + code))
	return hex.EncodeToString(m.Sum(nil))
}

func newCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

func otpKey(channel, dest string) string { return "auth:otp:" + channel + ":" + dest }

// attemptsKey names the attempt budget of the code issued to dest.
func attemptsKey(channel, dest string) string { return "auth:otp:attempts:" + channel + ":" + dest }

// attemptPolicy allows MaxAttempts verifications per issued code; the next
// one finds the budget spent for the rest of the code's lifetime.
func (a *Auth) attemptPolicy() ratelimit.Policy {
	return ratelimit.Policy{Limit: a.cfg.MaxAttempts, Window: a.cfg.OTPTTL, Lockout: a.cfg.OTPTTL, MaxLockout: a.cfg.OTPTTL}
}

// takeAttempt counts one verification of dest's code and reports whether it
// may go ahead. It fails closed: no store, or a store error, refuses.
func (a *Auth) takeAttempt(ctx context.Context, channel, dest string) bool {
	if a.attempts == nil {
		return false
	}
	res, err := a.attempts.Allow(ctx, attemptsKey(channel, dest), a.attemptPolicy())
	if err != nil {
		a.log.Error("otp: counting an attempt failed (fail closed)", slog.String("channel", channel), slog.String("error", err.Error()))
		return false
	}
	return !res.Locked
}

// resetAttempts gives dest's next code a full budget.
func (a *Auth) resetAttempts(ctx context.Context, channel, dest string) error {
	if a.attempts == nil {
		return nil
	}
	return a.attempts.Reset(ctx, attemptsKey(channel, dest))
}

type otpRequest struct {
	Channel     string `json:"channel"`
	Destination string `json:"destination"`
}

func (a *Auth) channelEnabled(c string) bool {
	_, ok := a.senders[c]
	return ok
}

func badRequest(w http.ResponseWriter, msg string) {
	httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": msg, "code": "invalid_request"})
}

func (a *Auth) limited(w http.ResponseWriter, l *ratelimit.RateLimiter, key string) bool {
	if l == nil {
		return false
	}
	hit, retry := l.CheckAndRecord(key)
	if hit {
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
		httpx.WriteJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many requests, try again later", "code": "rate_limited"})
	}
	return hit
}

func (a *Auth) requestOTP(w http.ResponseWriter, r *http.Request) {
	var in otpRequest
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		badRequest(w, "invalid JSON body")
		return
	}
	if !a.channelEnabled(in.Channel) {
		badRequest(w, "channel must be one of the enabled channels")
		return
	}
	dest, err := normalize(in.Channel, in.Destination)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	if a.limited(w, a.ipLimiter, httpx.GetIP(r)) || a.limited(w, a.destLimiter, in.Channel+":"+dest) {
		a.svc.Audit.Emit(r.Context(), "otp_rate_limited", "", "", in.Channel, httpx.GetIP(r))
		return
	}
	code, err := newCode()
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal error", err)
		return
	}
	rec := otpRecord{Hash: a.codeHash(in.Channel, dest, code)}
	b, _ := json.Marshal(rec)
	if err := a.kv.Set(r.Context(), otpKey(in.Channel, dest), string(b), a.cfg.OTPTTL); err != nil {
		httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "service unavailable", err)
		return
	}
	// A new code gets a fresh budget of attempts. Failing to clear the old
	// one only makes the new code burn early, so it is logged, not fatal.
	if err := a.resetAttempts(r.Context(), in.Channel, dest); err != nil {
		a.log.Error("otp: resetting the attempt budget failed", slog.String("channel", in.Channel), slog.String("error", err.Error()))
	}
	// Send in the background with its own deadline: the response must not
	// reveal (by timing or by error) whether the destination exists.
	go func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := a.senders[in.Channel].Send(ctx, dest, code, a.cfg.OTPTTL); err != nil {
			a.log.Error("otp delivery failed", slog.String("channel", in.Channel), slog.String("error", err.Error()))
		}
	}(context.WithoutCancel(r.Context()))
	httpx.WriteJSON(w, http.StatusAccepted, map[string]any{"status": "sent", "expires_in": int(a.cfg.OTPTTL.Seconds())})
}

type otpRecord struct {
	Hash     string `json:"h"`
	Attempts int    `json:"a"`
}

type verifyRequest struct {
	Channel     string `json:"channel"`
	Destination string `json:"destination"`
	Code        string `json:"code"`
	Client      string `json:"client"`
}

// TokenResponse is returned by verify and refresh.
type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	User         *User  `json:"user"`
	NewUser      bool   `json:"new_user,omitempty"`
}

func (a *Auth) verifyOTP(w http.ResponseWriter, r *http.Request) {
	var in verifyRequest
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		badRequest(w, "invalid JSON body")
		return
	}
	if !a.channelEnabled(in.Channel) {
		badRequest(w, "channel must be one of the enabled channels")
		return
	}
	dest, err := normalize(in.Channel, in.Destination)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	if a.limited(w, a.verifyLimiter, httpx.GetIP(r)) {
		a.svc.Audit.Emit(r.Context(), "otp_rate_limited", "", "", in.Channel, httpx.GetIP(r))
		return
	}
	lockKey := in.Channel + ":" + dest
	if a.lockout != nil {
		if locked, retry := a.lockout.IsLocked(lockKey); locked {
			w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
			httpx.WriteJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many wrong codes, try again later", "code": "locked"})
			return
		}
	}
	invalid := func() {
		if a.lockout != nil {
			a.lockout.RecordFailure(lockKey)
		}
		a.svc.Audit.Emit(r.Context(), "otp_verify_failed", "", "", in.Channel, httpx.GetIP(r))
		httpx.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid or expired code", "code": "invalid_code"})
	}
	key := otpKey(in.Channel, dest)
	// Charge the attempt before looking at the code. The per-code counter in
	// the record below is read, then written, so parallel requests could all
	// see the same count; this one is counted atomically in the shared store.
	// Over the budget, or with the store down, the code is burned.
	if !a.takeAttempt(r.Context(), in.Channel, dest) {
		_ = a.kv.Del(r.Context(), key)
		invalid()
		return
	}
	raw, err := a.kv.Get(r.Context(), key)
	if errors.Is(err, errNoKey) {
		invalid()
		return
	}
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "service unavailable", err)
		return
	}
	var rec otpRecord
	if json.Unmarshal([]byte(raw), &rec) != nil {
		_ = a.kv.Del(r.Context(), key)
		invalid()
		return
	}
	want := a.codeHash(in.Channel, dest, strings.TrimSpace(in.Code))
	if subtle.ConstantTimeCompare([]byte(want), []byte(rec.Hash)) != 1 {
		rec.Attempts++
		if rec.Attempts >= a.cfg.MaxAttempts {
			_ = a.kv.Del(r.Context(), key) // burn the code
		} else {
			b, _ := json.Marshal(rec)
			_ = a.kv.Keep(r.Context(), key, string(b))
		}
		invalid()
		return
	}
	// Single use: whoever deletes it first wins, a replay finds nothing.
	if deleted, err := a.kv.DelIfExists(r.Context(), key); err != nil || !deleted {
		invalid()
		return
	}

	if a.lockout != nil {
		a.lockout.Reset(lockKey)
	}
	if err := a.resetAttempts(r.Context(), in.Channel, dest); err != nil {
		a.log.Warn("otp: clearing the attempt budget failed", slog.String("channel", in.Channel), slog.String("error", err.Error()))
	}
	u, created, err := a.users.FindOrCreate(r.Context(), in.Channel, dest, a.cfg.DefaultRole)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal error", err)
		return
	}
	if created {
		// The sign-in does not depend on it: the outbox retries a failure.
		_ = a.announce(r.Context(), u)
	}
	sid, _ := jwt.NewUUID()
	resp, err := a.issue(r.Context(), u, sid, strings.TrimSpace(in.Client), []string{"otp", in.Channel})
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal error", err)
		return
	}
	resp.NewUser = created
	a.svc.Audit.Emit(r.Context(), "login_success", u.ID, "", in.Channel, httpx.GetIP(r))
	httpx.WriteJSON(w, http.StatusOK, resp)
}

// refreshRecord is stored under the hash of the refresh token.
type refreshRecord struct {
	UserID   string   `json:"u"`
	SID      string   `json:"s"`
	Client   string   `json:"c"`
	AMR      []string `json:"m"`
	IssuedAt int64    `json:"i"` // unix milliseconds
	// MAC is sealRefresh's tag over the fields above and the record's key.
	MAC string `json:"h,omitempty"`
}

// refreshTag authenticates rec as the record stored under key. Binding it to
// the key keeps a record that was copied to another token's key from working.
func (a *Auth) refreshTag(key string, rec refreshRecord) []byte {
	rec.MAC = ""
	b, _ := json.Marshal(rec)
	m := hmac.New(sha256.New, a.refreshMAC)
	m.Write([]byte(key + "\x00"))
	m.Write(b)
	return m.Sum(nil)
}

// sealRefresh is the value to store under key for rec.
func (a *Auth) sealRefresh(key string, rec refreshRecord) string {
	rec.MAC = hex.EncodeToString(a.refreshTag(key, rec))
	b, _ := json.Marshal(rec)
	return string(b)
}

// openRefresh reads a stored value and reports whether this service wrote it
// under key. A record without a tag (written before records were signed) is
// refused too: accepting it would accept a forged one.
func (a *Auth) openRefresh(key, raw string) (refreshRecord, bool) {
	var rec refreshRecord
	if json.Unmarshal([]byte(raw), &rec) != nil {
		return refreshRecord{}, false
	}
	tag, err := hex.DecodeString(rec.MAC)
	if err != nil || !hmac.Equal(tag, a.refreshTag(key, rec)) {
		return refreshRecord{}, false
	}
	return rec, true
}

func refreshKey(token string) string {
	h := sha256.Sum256([]byte(token))
	return "auth:refresh:" + hex.EncodeToString(h[:])
}

// usedKey marks a refresh token that was already exchanged. Presenting it
// again means two parties hold the same token (theft or a leaked backup), so
// the whole session is revoked (OAuth 2.0 Security BCP, refresh token
// rotation with reuse detection). Only tokens issued before refresh tokens were
// signed need the mark: a signed one names its session itself.
func usedKey(token string) string {
	h := sha256.Sum256([]byte(token))
	return "auth:refresh-used:" + hex.EncodeToString(h[:])
}

func (a *Auth) issue(ctx context.Context, u *User, sid, client string, amr []string) (*TokenResponse, error) {
	access, err := a.jwt.Issue(jwt.Subject{UserID: u.ID, Role: u.Role, Email: u.Email, SID: sid, Client: client, AMR: amr})
	if err != nil {
		return nil, err
	}
	now := time.Now()
	refresh, err := a.newRefreshToken(tokenSession{SID: sid, IssuedAt: now, Expires: now.Add(a.cfg.RefreshTTL)})
	if err != nil {
		return nil, err
	}
	key := refreshKey(refresh)
	rec := refreshRecord{UserID: u.ID, SID: sid, Client: client, AMR: amr, IssuedAt: now.UnixMilli()}
	if err := a.kv.Set(ctx, key, a.sealRefresh(key, rec), a.cfg.RefreshTTL); err != nil {
		return nil, err
	}
	return &TokenResponse{AccessToken: access, RefreshToken: refresh, TokenType: "Bearer", ExpiresIn: int(a.jwt.AccessTTL().Seconds()), User: u}, nil
}

// refresh exchanges a refresh token. The old token is consumed last, once
// everything that can fail has succeeded: after an outage the client retries
// with the same token, and that retry must not look like theft.
func (a *Auth) refresh(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.RefreshToken == "" {
		badRequest(w, "refresh_token is required")
		return
	}
	ctx := r.Context()
	key := refreshKey(in.RefreshToken)
	unauthorized := func() {
		httpx.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid refresh token", "code": httpx.ErrCodeInvalidToken})
	}
	unavailable := func(err error) {
		httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "service unavailable", err)
	}
	reused := func() {
		if err := a.detectReuse(r, in.RefreshToken); err != nil {
			unavailable(err)
			return
		}
		unauthorized()
	}
	raw, err := a.kv.Get(ctx, key)
	if errors.Is(err, errNoKey) {
		reused()
		return
	}
	if err != nil {
		unavailable(err)
		return
	}
	rec, ok := a.openRefresh(key, raw)
	if !ok {
		a.log.Warn("refresh: refused a stored record this service did not sign (written before records were signed, under another OTP_KEY, or forged)")
		unauthorized()
		return
	}
	u, err := a.users.Get(ctx, rec.UserID)
	if errors.Is(err, errNotFound) {
		unauthorized() // the record stays: a token without one counts as reused
		return
	}
	if err != nil {
		unavailable(err)
		return
	}
	resp, err := a.issue(ctx, u, rec.SID, rec.Client, rec.AMR)
	if err != nil {
		unavailable(err)
		return
	}
	// Until the response is written nobody holds the new tokens, so on every
	// path that refuses, dropping the stored one is only cleanup.
	discard := func() { _ = a.kv.Del(ctx, refreshKey(resp.RefreshToken)) }

	// A revoked session or user cannot be refreshed back to life. Checked
	// after issuing: a revocation that arrives later also covers the new pair.
	revoked, err := a.refreshRevoked(ctx, rec)
	if err != nil {
		discard()
		unavailable(err)
		return
	}
	if revoked {
		discard()
		unauthorized() // the record stays, as above
		return
	}
	if _, signed := a.readRefreshToken(in.RefreshToken); !signed {
		// The used mark is written before the token is consumed, or a failure
		// in between would leave a consumed token whose reuse goes unnoticed.
		// It is only looked at once the token itself is gone.
		if err := a.kv.Set(ctx, usedKey(in.RefreshToken), rec.SID, a.cfg.RefreshTTL); err != nil {
			discard()
			unavailable(err)
			return
		}
	}
	// Rotation: the old token is consumed atomically; a second use fails.
	deleted, err := a.kv.DelIfExists(ctx, key)
	if err != nil {
		discard()
		unavailable(err)
		return
	}
	if !deleted {
		discard()
		reused()
		return
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

// refreshRevoked reports whether the session or the user of rec was revoked,
// or the token was issued before the revocation store last lost its data: then
// revocations of it may be lost too, although its record is still there (an
// old snapshot was restored, or an operator deleted the generation marker to
// sign everyone out). An error means the store could not say.
func (a *Auth) refreshRevoked(ctx context.Context, rec refreshRecord) (bool, error) {
	c, err := sessionClaims(rec.SID, time.UnixMilli(rec.IssuedAt))
	if err != nil {
		return false, err
	}
	err = a.jwt.CheckRevocation(ctx, c)
	if errors.Is(err, jwt.ErrSessionRevoked) || errors.Is(err, jwt.ErrTokenRevoked) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return a.revokedAfter(ctx, rec.UserID, rec.IssuedAt)
}

// detectReuse is called for a refresh token that has no record. If the token
// was used before, it revokes the token's session. An error means that could
// not be decided or done, so the caller must not answer as if it was.
func (a *Auth) detectReuse(r *http.Request, token string) error {
	sid, err := a.usedSession(r.Context(), token)
	if err != nil || sid == "" {
		return err
	}
	detail := "session revoked"
	err = a.jwt.RevokeSession(r.Context(), sid)
	if err != nil {
		detail = "session not revoked"
		a.log.Error("revoking session after refresh token reuse failed", slog.String("error", err.Error()))
	}
	a.svc.Audit.Emit(r.Context(), "refresh_token_reuse", "", "", detail, httpx.GetIP(r))
	return err
}

// usedSession is the session of a used refresh token, or "" when there is
// nothing to revoke: the token expired, was never issued, or its session has
// ended already (a sign-out deletes the record, and a store that lost its data
// ended every session).
func (a *Auth) usedSession(ctx context.Context, token string) (string, error) {
	s, signed := a.readRefreshToken(token)
	if !signed {
		sid, err := a.kv.Get(ctx, usedKey(token))
		if errors.Is(err, errNoKey) {
			return "", nil
		}
		return sid, err
	}
	if !time.Now().Before(s.Expires) {
		return "", nil
	}
	c, err := sessionClaims(s.SID, s.IssuedAt)
	if err != nil {
		return "", err
	}
	switch err := a.jwt.CheckRevocation(ctx, c); {
	case errors.Is(err, jwt.ErrSessionRevoked), errors.Is(err, jwt.ErrTokenRevoked):
		return "", nil
	case err != nil:
		return "", err
	}
	return s.SID, nil
}

// sessionClaims is what CheckRevocation needs to judge a refresh token: its
// session and when it was issued.
func sessionClaims(sid string, issuedAt time.Time) (*jwt.Claims, error) {
	var c jwt.Claims
	b, _ := json.Marshal(map[string]any{"sid": sid, "iat": issuedAt.Unix()})
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

// revokedAfter reports whether "sign out everywhere" ran for userID at or
// after issuedAt (unix ms). Tokens issued after the revocation stay valid.
func (a *Auth) revokedAfter(ctx context.Context, userID string, issuedAt int64) (bool, error) {
	v, err := a.kv.Get(ctx, "auth:revoked:"+userID)
	if errors.Is(err, errNoKey) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	at, perr := strconv.ParseInt(v, 10, 64)
	if perr != nil {
		return true, nil // unreadable marker: fail closed
	}
	return issuedAt <= at, nil
}

func (a *Auth) logout(w http.ResponseWriter, r *http.Request) {
	c := auth.ClaimsFrom(r.Context())
	var in struct {
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	if in.RefreshToken != "" {
		_ = a.kv.Del(r.Context(), refreshKey(in.RefreshToken))
	}
	if c.SID != "" {
		if err := a.jwt.RevokeSession(r.Context(), c.SID); err != nil {
			httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "service unavailable", err)
			return
		}
	}
	a.svc.Audit.Emit(r.Context(), "logout", c.UserID, c.TenantID, "", httpx.GetIP(r))
	w.WriteHeader(http.StatusNoContent)
}

func (a *Auth) me(w http.ResponseWriter, r *http.Request) {
	u, err := a.users.Get(r.Context(), auth.ClaimsFrom(r.Context()).UserID)
	if err != nil {
		httpx.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	httpx.WriteJSON(w, http.StatusOK, u)
}

func (a *Auth) internalUser(w http.ResponseWriter, r *http.Request) {
	u, err := a.users.Get(r.Context(), r.PathValue("id"))
	if errors.Is(err, errNotFound) {
		httpx.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal error", err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, u)
}

func (a *Auth) internalRevoke(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := a.kv.Set(r.Context(), "auth:revoked:"+id, strconv.FormatInt(time.Now().UnixMilli(), 10), a.cfg.RefreshTTL); err != nil {
		httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "service unavailable", err)
		return
	}
	if err := a.jwt.RevokeAllUserTokens(r.Context(), id); err != nil {
		httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "service unavailable", err)
		return
	}
	a.svc.Audit.Emit(r.Context(), "user_revoked", id, "", "", "")
	w.WriteHeader(http.StatusNoContent)
}

func (a *Auth) internalRole(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Role string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Role == "" || len(in.Role) > 32 {
		badRequest(w, "role is required")
		return
	}
	id := r.PathValue("id")
	if err := a.users.SetRole(r.Context(), id, in.Role); err != nil {
		if errors.Is(err, errNotFound) {
			httpx.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "internal error", err)
		return
	}
	a.svc.Audit.Emit(r.Context(), "role_changed", id, "", in.Role, "")
	// Existing tokens carry the old role; sign the user out so the new one
	// applies. Until that is done the change is not: the caller retries, which
	// is safe because both steps can be repeated.
	if err := a.jwt.RevokeAllUserTokens(r.Context(), id); err != nil {
		httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "service unavailable", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
