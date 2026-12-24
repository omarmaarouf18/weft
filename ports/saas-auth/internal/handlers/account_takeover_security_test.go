package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/models"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/otp"
	"golang.org/x/crypto/bcrypt"
)

// testPassword is the password of accounts whose hash is testPasswordHash.
const testPassword = "Correct-Horse-9"

func testPasswordHash(t testing.TB) string {
	t.Helper()
	h, err := bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	return string(h)
}

// noticeDispatcher records the codes and the e-mail change notices it is given.
type noticeDispatcher struct {
	mu      sync.Mutex
	codes   map[string]string
	notices []string
	fail    error
}

func (d *noticeDispatcher) Name() string { return "notice-test" }
func (d *noticeDispatcher) Dispatch(to, code string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.codes == nil {
		d.codes = map[string]string{}
	}
	d.codes[to] = code
	return nil
}
func (d *noticeDispatcher) NotifyEmailChange(oldEmail, newEmail string, stage otp.EmailChangeStage) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.notices = append(d.notices, fmt.Sprintf("%s>%s:%d", oldEmail, newEmail, stage))
	return d.fail
}

func takeoverEnv(t *testing.T) (*testEnv, *noticeDispatcher) {
	t.Helper()
	d := &noticeDispatcher{}
	ev := newEnv(t, func(c *Config) { c.Dispatcher = d })
	t.Cleanup(func() { _ = ev.Store.DropDatabase(context.Background()) })
	return ev, d
}

func seedAccount(t *testing.T, ev *testEnv, id, email string, role models.Role, twoFactor bool) string {
	t.Helper()
	u := &models.User{ID: id, Email: email, Username: id, Password: testPasswordHash(t), Role: role, TenantID: id, IsActive: true,
		TwoFactorEnabled: &twoFactor, CreatedAt: time.Now().UTC()}
	if err := ev.Store.CreateUser(context.Background(), u); err != nil {
		t.Fatalf("create %s: %v", id, err)
	}
	tok, err := testToken(id, string(role), id, email)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func post(h http.HandlerFunc, path, ip, tok string, body map[string]string) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
	r.RemoteAddr = ip + ":1234"
	if tok != "" {
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

// Someone who knows the password must not get endless guesses at the code by
// signing in again between them: a correct password does not clear the count of
// wrong codes. Every guess comes from another address, so only the account's
// own counter can stop it. Both endpoints that check a code share the counter.
func TestCodeGuessing_LocksDespiteCorrectPassword(t *testing.T) {
	for _, tc := range []struct {
		name  string
		guess func(a *Auth) http.HandlerFunc
	}{
		{"sign-in code", func(a *Auth) http.HandlerFunc { return a.VerifyOTP }},
		{"reset code", func(a *Auth) http.HandlerFunc { return a.VerifyResetCode }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev, d := takeoverEnv(t)
			const email = "victim@example.com"
			seedAccount(t, ev, "victim", email, models.RoleOwner, true)
			tried := 0
			for i := 0; i < 40; i++ {
				ip := fmt.Sprintf("10.0.%d.1", i)
				post(ev.A.Login, "/auth/login", ip, "", map[string]string{"email": email, "password": testPassword})
				switch c := post(tc.guess(ev.A), "/x", ip, "", map[string]string{"email": email, "otp": "abcdef"}).Code; c {
				case http.StatusUnauthorized:
					tried++
				case http.StatusTooManyRequests:
				default:
					t.Fatalf("guess %d: status %d", i, c)
				}
			}
			if tried != 5 {
				t.Errorf("%d codes were checked before the lockout, want 5", tried)
			}
			// The owner waits, and the right code still works and clears the count.
			ev.Clock.Advance(6 * time.Minute)
			post(ev.A.Login, "/auth/login", "10.9.9.9", "", map[string]string{"email": email, "password": testPassword})
			if rec := post(ev.A.VerifyOTP, "/auth/verify-otp", "10.9.9.9", "", map[string]string{"email": email, "otp": d.codes[email]}); rec.Code != http.StatusOK {
				t.Fatalf("correct code after the lockout: %d %s", rec.Code, rec.Body)
			}
			if rec := post(ev.A.VerifyOTP, "/auth/verify-otp", "10.9.9.9", "", map[string]string{"email": email, "otp": "abcdef"}); rec.Code != http.StatusUnauthorized {
				t.Errorf("first wrong code after a success: %d, want 401 (count not cleared)", rec.Code)
			}
			if got := ev.A.limiter.CheckCode(email); !got.Allowed() {
				t.Errorf("one wrong code after a success locked the account: %+v", got)
			}
		})
	}
}

// Signing in to one's own account between guesses must not give an address
// endless guesses at other accounts.
func TestPasswordSpraying_HitsAddressCeiling(t *testing.T) {
	ev, _ := takeoverEnv(t)
	seedAccount(t, ev, "att", "att@example.com", models.RoleUser, false)
	own := map[string]string{"email": "att@example.com", "password": testPassword}
	tried := 0
	for i := 0; i < 120; i++ {
		if i%3 == 0 {
			post(ev.A.Login, "/auth/login", "3.3.3.3", "", own)
		}
		if post(ev.A.Login, "/auth/login", "3.3.3.3", "", map[string]string{"email": fmt.Sprintf("t%d@example.com", i), "password": "guess"}).Code == http.StatusUnauthorized {
			tried++
		}
	}
	if want := ipCeilingPolicy.Limit + 1; tried != want {
		t.Errorf("%d accounts tried from one address, want %d", tried, want)
	}
	if c := post(ev.A.Login, "/auth/login", "4.4.4.4", "", own).Code; c != http.StatusOK {
		t.Errorf("another address: %d, want 200", c)
	}
	ev.Clock.Advance(ipCeilingPolicy.Lockout + time.Second)
	if c := post(ev.A.Login, "/auth/login", "3.3.3.3", "", own).Code; c != http.StatusOK {
		t.Errorf("same address after the lockout: %d, want 200", c)
	}
}

// A stolen session is not enough to move an account to another address.
func TestEmailChange_NeedsPasswordAndWarnsOldAddress(t *testing.T) {
	ev, d := takeoverEnv(t)
	const oldEmail, newEmail = "owner@example.com", "new@example.com"
	tok := seedAccount(t, ev, "u1", oldEmail, models.RoleUser, true)

	for name, tc := range map[string]struct {
		body map[string]string
		want int
	}{
		"no password":    {map[string]string{"new_email": newEmail}, http.StatusBadRequest},
		"wrong password": {map[string]string{"new_email": newEmail, "password": "nope"}, http.StatusUnauthorized},
	} {
		if rec := post(ev.A.RequestEmailChange, "/auth/email-change/request", "5.5.5.5", tok, tc.body); rec.Code != tc.want {
			t.Errorf("%s: %d %s, want %d", name, rec.Code, rec.Body, tc.want)
		}
	}
	if len(d.codes) != 0 || len(d.notices) != 0 || ev.Store.GetPendingEmailChange(context.Background(), "u1") != nil {
		t.Fatalf("a refused request had effects: codes=%v notices=%v", d.codes, d.notices)
	}
	if !slices.Contains(ev.Audit.types(), "EMAIL_CHANGE_WRONG_PASSWORD") {
		t.Errorf("no security event for the wrong password: %v", ev.Audit.types())
	}

	// With the password it works, and the old address hears about both steps.
	if rec := post(ev.A.RequestEmailChange, "/auth/email-change/request", "5.5.5.5", tok, map[string]string{"new_email": newEmail, "password": testPassword}); rec.Code != http.StatusOK {
		t.Fatalf("request: %d %s", rec.Code, rec.Body)
	}
	if rec := post(ev.A.ConfirmEmailChange, "/auth/email-change/confirm", "5.5.5.5", tok, map[string]string{"otp": d.codes[newEmail]}); rec.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", rec.Code, rec.Body)
	}
	want := []string{oldEmail + ">" + newEmail + ":0", oldEmail + ">" + newEmail + ":1"}
	if !slices.Equal(d.notices, want) {
		t.Errorf("notices = %v, want %v", d.notices, want)
	}
}

// Password guesses through the email change are limited like any other.
func TestEmailChange_PasswordGuessesLock(t *testing.T) {
	ev, _ := takeoverEnv(t)
	tok := seedAccount(t, ev, "u1", "owner@example.com", models.RoleUser, true)
	var codes []int
	for i := 0; i < 6; i++ {
		codes = append(codes, post(ev.A.RequestEmailChange, "/auth/email-change/request", fmt.Sprintf("6.6.6.%d", i), tok,
			map[string]string{"new_email": "new@example.com", "password": "nope"}).Code)
	}
	if want := []int{401, 401, 401, 401, 401, 429}; !slices.Equal(codes, want) {
		t.Errorf("statuses = %v, want %v", codes, want)
	}
}

// A mail provider that is down does not block the change, but leaves a trace.
func TestEmailChange_NoticeFailureIsReported(t *testing.T) {
	ev, d := takeoverEnv(t)
	d.fail = errors.New("provider down")
	tok := seedAccount(t, ev, "u1", "owner@example.com", models.RoleUser, true)
	if rec := post(ev.A.RequestEmailChange, "/auth/email-change/request", "5.5.5.5", tok, map[string]string{"new_email": "new@example.com", "password": testPassword}); rec.Code != http.StatusOK {
		t.Fatalf("request: %d %s", rec.Code, rec.Body)
	}
	if !slices.Contains(ev.Audit.types(), "EMAIL_CHANGE_NOTICE_FAILED") {
		t.Errorf("no security event: %v", ev.Audit.types())
	}
}
