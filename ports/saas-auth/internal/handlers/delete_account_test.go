package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/models"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"golang.org/x/crypto/bcrypt"
)

// eraseBackend stands in for user-, chat- and notification-service. It
// records the calls in order and answers each path with a chosen status.
type eraseBackend struct {
	calls  []string
	bodies []map[string]any
	reply  map[string]func(w http.ResponseWriter)
}

func (b *eraseBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	name := r.Method + " " + r.URL.Path
	if closed, ok := body["closed"].(bool); ok {
		name += fmt.Sprintf(" closed=%t", closed)
	}
	b.calls = append(b.calls, name)
	b.bodies = append(b.bodies, body)
	if f := b.reply[name]; f != nil {
		f(w)
		return
	}
	w.WriteHeader(http.StatusOK)
}

const (
	callClose  = "POST /users/internal/account/close closed=true"
	callReopen = "POST /users/internal/account/close closed=false"
	callUser   = "POST /users/internal/account/erase"
	callChat   = "POST /chat/internal/account/erase"
	callNotif  = "POST /notifications/internal/account/erase"
)

type deleteAccountEnv struct {
	a       *Auth
	s       *store.MongoDB
	backend *eraseBackend
	mux     *http.ServeMux
}

func setupDeleteAccount(t *testing.T) *deleteAccountEnv {
	t.Helper()
	backend := &eraseBackend{reply: map[string]func(http.ResponseWriter){}}
	srv := httptest.NewServer(backend)
	t.Cleanup(srv.Close)
	ev := newEnv(t, func(c *Config) {
		c.Erase = EraseClients{User: peerClient(t, "user-service", srv.URL), Notification: peerClient(t, "notification-service", srv.URL), Chat: peerClient(t, "chat-service", srv.URL)}
	})
	mux := http.NewServeMux()
	ev.A.RegisterRoutes(mux)
	return &deleteAccountEnv{ev.A, ev.Store, backend, mux}
}

func (e *deleteAccountEnv) addUser(t *testing.T, id string, role models.Role, ownerID string) string {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte("right-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.CreateUser(context.Background(), &models.User{
		ID: id, Email: id + "@example.com", Username: id, Phone: fmt.Sprintf("+2010%08d", len(id)*1000+int(id[len(id)-1])),
		Password: string(hash), Role: role, OwnerID: ownerID, TenantID: ownerID, IsActive: true,
		TwoFactorEnabled: new(bool), DeviceTokens: []models.DeviceToken{{Token: "device-" + id}},
		IDFrontDoc: "kyb/" + id + "/id_front.png",
	}); err != nil {
		t.Fatal(err)
	}
	tok, err := testToken(id, string(role), ownerID, id+"@example.com", []string{"pwd", "otp"})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func (e *deleteAccountEnv) delete(token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodDelete, "/auth/user", strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, req)
	return rec
}

func (e *deleteAccountEnv) login(id string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(`{"email":"`+id+`@example.com","password":"right-password"}`)))
	return rec
}

// afterDelay is a time at which every deletion asked for by now is due.
func afterDelay() time.Time { return time.Now().Add(accountDeletionDelay + time.Minute) }

const rightPassword = `{"password":"right-password"}`

func TestDeleteAccount_Customer(t *testing.T) {
	e := setupDeleteAccount(t)
	ctx := context.Background()
	tok := e.addUser(t, "cust1", models.RoleUser, "")
	e.addUser(t, "bystander2", models.RoleUser, "")
	if err := e.s.SetPendingEmailChange(ctx, "cust1", &models.PendingEmailChange{UserID: "cust1", NewEmail: "new@example.com"}, "123456"); err != nil {
		t.Fatal(err)
	}
	// id_front was sent twice, first as jpg: only the png is on the record.
	keys := []string{"kyb/cust1/id_front.jpg", "kyb/cust1/id_front.png", "kye/cust1/selfie.jpg"}
	for _, k := range append(keys, "kyb/bystander2/id_front.png") {
		if err := e.a.storage.Upload(ctx, k, strings.NewReader("img"), "image/png"); err != nil {
			t.Fatal(err)
		}
	}

	rec := e.delete(tok, rightPassword)
	var got struct {
		Status      string
		DeleteAfter time.Time `json:"delete_after"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK || got.Status != "scheduled" {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if d := time.Until(got.DeleteAfter); d < 30*24*time.Hour-time.Minute || d > 30*24*time.Hour {
		t.Errorf("delete_after is %s away, want 30 days", d)
	}
	if _, err := e.a.validateToken(context.Background(), tok); err == nil {
		t.Error("the session survived the deletion")
	}

	// Until then only the account is closed.
	e.a.purgeDueAccounts(ctx, got.DeleteAfter.Add(-time.Second))
	if !reflect.DeepEqual(e.backend.calls, []string{callClose}) {
		t.Errorf("calls before the end of the delay: %v", e.backend.calls)
	}
	u := e.s.GetByID(ctx, "cust1")
	if u == nil {
		t.Fatal("the user was erased too early")
	}
	if len(u.DeviceTokens) != 0 {
		t.Error("the closed account still gets push messages")
	}

	e.a.purgeDueAccounts(ctx, got.DeleteAfter)
	if want := []string{callClose, callUser, callChat, callNotif}; !reflect.DeepEqual(e.backend.calls, want) {
		t.Errorf("calls %v, want %v", e.backend.calls, want)
	}
	for i, b := range e.backend.bodies {
		if !reflect.DeepEqual(b["user_ids"], []any{"cust1"}) {
			t.Errorf("call %d user_ids = %v", i, b["user_ids"])
		}
	}
	if c, _ := e.backend.bodies[3]["contacts"].([]any); len(c) != 2 || c[0] != "cust1@example.com" {
		t.Errorf("contacts = %v", c)
	}
	if e.s.GetByID(ctx, "cust1") != nil {
		t.Error("the user record is still there")
	}
	if _, err := e.s.GetAndConsumePendingEmailChange(ctx, "cust1", "123456"); err == nil {
		t.Error("the pending email change is still there")
	}
	for _, k := range keys {
		if f, err := e.a.storage.OpenFile(k); err == nil {
			f.Close()
			t.Errorf("document %s is still there", k)
		}
	}
	if e.s.GetByID(ctx, "bystander2") == nil {
		t.Error("another user was deleted")
	}
	f, err := e.a.storage.OpenFile("kyb/bystander2/id_front.png")
	if err != nil {
		t.Fatalf("another user's document: %v", err)
	}
	f.Close()

	// The address and phone are free for a new account.
	e.addUser(t, "cust1", models.RoleUser, "")
}

func TestDeleteAccount_OwnerTakesStaffAlong(t *testing.T) {
	e := setupDeleteAccount(t)
	ctx := context.Background()
	tok := e.addUser(t, "owner1", models.RoleOwner, "")
	staffTok := e.addUser(t, "staff22", models.RoleEmployee, "owner1")
	e.addUser(t, "otherstaff3", models.RoleEmployee, "owner9")

	if rec := e.delete(tok, rightPassword); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if rec := e.login("staff22"); rec.Code != http.StatusForbidden {
		t.Errorf("staff of a closed owner signed in: %d %s", rec.Code, rec.Body)
	}
	e.a.purgeDueAccounts(ctx, afterDelay())
	if e.s.GetByID(ctx, "owner1") != nil || e.s.GetByID(ctx, "staff22") != nil {
		t.Error("owner or staff record is still there")
	}
	if _, err := e.a.validateToken(context.Background(), staffTok); err == nil {
		t.Error("the staff session survived")
	}
	if e.s.GetByID(ctx, "otherstaff3") == nil {
		t.Error("another owner's staff was deleted")
	}
	if got := e.backend.bodies[1]["user_ids"]; !reflect.DeepEqual(got, []any{"owner1", "staff22"}) {
		t.Errorf("user_ids = %v", got)
	}
}

func TestDeleteAccount_EmployeeLeavesOwner(t *testing.T) {
	e := setupDeleteAccount(t)
	e.addUser(t, "owner1", models.RoleOwner, "")
	tok := e.addUser(t, "staff22", models.RoleEmployee, "owner1")
	if rec := e.delete(tok, rightPassword); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	e.a.purgeDueAccounts(context.Background(), afterDelay())
	if e.s.GetByID(context.Background(), "staff22") != nil || e.s.GetByID(context.Background(), "owner1") == nil {
		t.Error("want the employee gone and the owner untouched")
	}
}

func TestDeleteAccount_Refused(t *testing.T) {
	e := setupDeleteAccount(t)
	tok := e.addUser(t, "cust1", models.RoleUser, "")
	for name, tc := range map[string]struct {
		token, body string
		want        int
	}{
		"no session":     {"", rightPassword, 401},
		"bad json":       {tok, `{`, 400},
		"no password":    {tok, `{}`, 400},
		"wrong password": {tok, `{"password":"wrong"}`, 401},
	} {
		if rec := e.delete(tc.token, tc.body); rec.Code != tc.want {
			t.Errorf("%s: %d, want %d (%s)", name, rec.Code, tc.want, rec.Body)
		}
	}
	if len(e.backend.calls) != 0 {
		t.Errorf("other services were called: %v", e.backend.calls)
	}

	// Guessing the password locks, also for the right one.
	for i := 0; i < 5; i++ {
		e.delete(tok, `{"password":"wrong"}`)
	}
	if rec := e.delete(tok, rightPassword); rec.Code != http.StatusTooManyRequests {
		t.Errorf("after repeated wrong passwords: %d, want 429", rec.Code)
	}
	if e.s.GetByID(context.Background(), "cust1") == nil {
		t.Error("the user was deleted")
	}
}

func TestDeleteAccount_BlockedKeepsSession(t *testing.T) {
	e := setupDeleteAccount(t)
	tok := e.addUser(t, "cust1", models.RoleUser, "")
	e.backend.reply[callClose] = func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusConflict)
		fmt.Fprint(w, `{"error":"account_deletion_blocked","blockers":[{"code":"open_jobs","count":2}]}`)
	}
	rec := e.delete(tok, rightPassword)
	var got struct {
		Error    string
		Blockers []accountBlocker
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusConflict || got.Error != "account_deletion_blocked" || !reflect.DeepEqual(got.Blockers, []accountBlocker{{"open_jobs", 2}}) {
		t.Errorf("got %d %s", rec.Code, rec.Body)
	}
	if _, err := e.a.validateToken(context.Background(), tok); err != nil {
		t.Errorf("a refused deletion signed the user out: %v", err)
	}
	if u := e.s.GetByID(context.Background(), "cust1"); u.DeleteAfter != nil {
		t.Error("a refused deletion was scheduled")
	}
	if !reflect.DeepEqual(e.backend.calls, []string{callClose}) {
		t.Errorf("calls %v, want only the close", e.backend.calls)
	}
}

// Whatever step of the erase fails, the user record stays, other accounts are
// not held up, and the next run finishes.
func TestPurgeDueAccounts_FailedStepIsRetried(t *testing.T) {
	for _, step := range []string{callUser, callChat, callNotif} {
		t.Run(step, func(t *testing.T) {
			e := setupDeleteAccount(t)
			ctx := context.Background()
			for _, id := range []string{"cust1", "second2"} {
				if rec := e.delete(e.addUser(t, id, models.RoleUser, ""), rightPassword); rec.Code != http.StatusOK {
					t.Fatalf("%d %s", rec.Code, rec.Body)
				}
			}
			failed := false
			e.backend.reply[step] = func(w http.ResponseWriter) {
				if !failed {
					failed = true
					w.WriteHeader(http.StatusInternalServerError)
				}
			}
			e.a.purgeDueAccounts(ctx, afterDelay())
			left := 0
			for _, id := range []string{"cust1", "second2"} {
				if e.s.GetByID(ctx, id) != nil {
					left++
				}
			}
			if left != 1 {
				t.Fatalf("%d of 2 user records left, want only the failed one", left)
			}
			e.a.purgeDueAccounts(ctx, afterDelay())
			if e.s.GetByID(ctx, "cust1") != nil || e.s.GetByID(ctx, "second2") != nil {
				t.Error("the second run did not finish the deletion")
			}
		})
	}
}

// A service that is not configured must not pass as "erased there".
func TestPurgeDueAccounts_UnconfiguredServiceFails(t *testing.T) {
	e := setupDeleteAccount(t)
	if rec := e.delete(e.addUser(t, "cust1", models.RoleUser, ""), rightPassword); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	e.a.erase.Chat = nil
	e.a.purgeDueAccounts(context.Background(), afterDelay())
	if e.s.GetByID(context.Background(), "cust1") == nil {
		t.Error("the user record is gone")
	}
}

func TestDeleteAccount_CloseFails(t *testing.T) {
	e := setupDeleteAccount(t)
	tok := e.addUser(t, "cust1", models.RoleUser, "")
	e.backend.reply[callClose] = func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) }
	if rec := e.delete(tok, rightPassword); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("%d %s, want 503", rec.Code, rec.Body)
	}
	if e.s.GetByID(context.Background(), "cust1").DeleteAfter != nil {
		t.Error("the deletion was scheduled")
	}
	if _, err := e.a.validateToken(context.Background(), tok); err != nil {
		t.Errorf("the user was signed out: %v", err)
	}
}

func TestSignInRestoresClosedAccount(t *testing.T) {
	for role, wantCalls := range map[models.Role][]string{
		models.RoleUser:     {callClose},
		models.RoleEmployee: {callClose},
		models.RoleOwner:    {callClose, callReopen},
	} {
		t.Run(string(role), func(t *testing.T) {
			e := setupDeleteAccount(t)
			ctx := context.Background()
			if rec := e.delete(e.addUser(t, "user1", role, ""), rightPassword); rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			rec := e.login("user1")
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"account_restored":true`) {
				t.Fatalf("login: %d %s", rec.Code, rec.Body)
			}
			if !reflect.DeepEqual(e.backend.calls, wantCalls) {
				t.Errorf("calls %v, want %v", e.backend.calls, wantCalls)
			}
			e.a.purgeDueAccounts(ctx, afterDelay())
			if e.s.GetByID(ctx, "user1") == nil {
				t.Error("a restored account was erased")
			}
			if rec := e.login("user1"); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "account_restored") {
				t.Errorf("second login: %d %s", rec.Code, rec.Body)
			}
		})
	}
}

// With 2FA the password alone restores nothing; the code does.
func TestSignInRestoresClosedAccount_2FA(t *testing.T) {
	e := setupDeleteAccount(t)
	ctx := context.Background()
	if rec := e.delete(e.addUser(t, "cust1", models.RoleUser, ""), rightPassword); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if err := e.s.UpdateUser(ctx, "cust1", bson.M{"$set": bson.M{"two_factor_enabled": true}}); err != nil {
		t.Fatal(err)
	}
	if rec := e.login("cust1"); rec.Code != http.StatusOK {
		t.Fatalf("login: %d %s", rec.Code, rec.Body)
	}
	if e.s.GetByID(ctx, "cust1").DeleteAfter == nil {
		t.Fatal("the password alone restored the account")
	}
	if err := e.s.SetOTP(ctx, "cust1@example.com", "123456"); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/auth/verify-otp", strings.NewReader(`{"email":"cust1@example.com","otp":"123456"}`)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"account_restored":true`) {
		t.Fatalf("verify: %d %s", rec.Code, rec.Body)
	}
	if e.s.GetByID(ctx, "cust1").DeleteAfter != nil {
		t.Error("the account is still closed")
	}
}

// When the delay is over the account is gone for its user, even if the purge
// has not run yet: the two must never meet.
func TestSignInAfterDelayIsRefused(t *testing.T) {
	e := setupDeleteAccount(t)
	ctx := context.Background()
	e.addUser(t, "cust1", models.RoleUser, "")
	past := time.Now().Add(-time.Second)
	if err := e.s.ScheduleDeletion(ctx, "cust1", past); err != nil {
		t.Fatal(err)
	}
	if rec := e.login("cust1"); rec.Code != http.StatusUnauthorized {
		t.Errorf("login: %d %s, want 401", rec.Code, rec.Body)
	}
	if ok, err := e.s.CancelDeletion(ctx, "cust1", time.Now()); ok || err != nil {
		t.Errorf("a due deletion was cancelled: %t %v", ok, err)
	}
}

func TestRefreshDoesNotReopenClosedAccount(t *testing.T) {
	e := setupDeleteAccount(t)
	tok := e.addUser(t, "cust1", models.RoleUser, "")
	if err := e.s.ScheduleDeletion(context.Background(), "cust1", afterDelay()); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	e.a.Refresh(rec, httptest.NewRequest(http.MethodPost, "/auth/refresh", strings.NewReader(`{"token":"`+tok+`"}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("refresh: %d %s, want 401", rec.Code, rec.Body)
	}
}
