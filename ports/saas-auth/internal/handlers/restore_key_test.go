package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/models"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/restorekey"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/restorekey/restorekeytest"
	"go.mongodb.org/mongo-driver/v2/bson"
)

const testRPID = "waddify.example"

type restoreKeyEnv struct{ *deleteAccountEnv }

func setupRestoreKey(t *testing.T) *restoreKeyEnv {
	e := setupDeleteAccount(t)
	e.a.restoreKeys = restorekey.Verifier{RPID: testRPID, Origins: []string{restorekeytest.Origin}}
	e.a.restoreChallenges = envOf(e.a).KV
	return &restoreKeyEnv{e}
}

func (e *restoreKeyEnv) post(path, token string, body any) (int, map[string]any) {
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(b)))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (e *restoreKeyEnv) challenge(t *testing.T, path, token string) string {
	t.Helper()
	code, out := e.post(path, token, nil)
	ch, _ := out["challenge"].(string)
	if code != http.StatusOK || ch == "" {
		t.Fatalf("%s: %d %v", path, code, out)
	}
	return ch
}

func (e *restoreKeyEnv) registerWith(t *testing.T, d *restorekeytest.Device, token string) (int, map[string]any) {
	t.Helper()
	ch := e.challenge(t, "/auth/restore-key/register/options", token)
	return e.post("/auth/restore-key/register", token, map[string]any{"credential": d.Create(ch)})
}

func (e *restoreKeyEnv) register(t *testing.T, token string) *restorekeytest.Device {
	t.Helper()
	d := restorekeytest.New(testRPID)
	if code, out := e.registerWith(t, d, token); code != http.StatusCreated || out["credential_id"] != d.CredentialID() {
		t.Fatalf("register: %d %v", code, out)
	}
	return d
}

func (e *restoreKeyEnv) restore(t *testing.T, d *restorekeytest.Device, userID string) (int, map[string]any) {
	t.Helper()
	ch := e.challenge(t, "/auth/restore-key/login/options", "")
	return e.post("/auth/restore-key/login", "", map[string]any{"credential": d.Get(ch, userID)})
}

func (e *restoreKeyEnv) mustRefuse(t *testing.T, d *restorekeytest.Device, userID string) {
	t.Helper()
	if code, out := e.restore(t, d, userID); code != http.StatusUnauthorized || out["code"] != errCodeRestoreKeyInvalid || out["token"] != nil {
		t.Errorf("expected 401 %s, got %d %v", errCodeRestoreKeyInvalid, code, out)
	}
}

func TestRestoreKey_SignsInOnANewDevice(t *testing.T) {
	e := setupRestoreKey(t)
	tok := e.addUser(t, "cust1", models.RoleUser, "")
	// 2FA on: the key stands for the code as well.
	if err := e.s.UpdateUser(context.Background(), "cust1", bson.M{"$set": bson.M{"two_factor_enabled": true}}); err != nil {
		t.Fatal(err)
	}
	d := e.register(t, tok)

	for range 2 { // the key is not used up
		code, out := e.restore(t, d, "cust1")
		if code != http.StatusOK || out["user_id"] != "cust1" || out["role"] != "user" || out["two_factor_enabled"] != true {
			t.Fatalf("restore: %d %v", code, out)
		}
		claims, err := e.a.validateToken(context.Background(), out["token"].(string))
		if err != nil || claims.UserID != "cust1" || len(claims.AMR) != 1 || claims.AMR[0] != "swk" {
			t.Fatalf("unexpected token: %+v %v", claims, err)
		}
	}
	key, err := e.s.GetRestoreKey(context.Background(), d.CredentialID())
	if err != nil || key == nil || key.LastUsedAt == nil {
		t.Fatalf("the use was not recorded: %+v %v", key, err)
	}
}

func TestRestoreKey_RegisterOptions(t *testing.T) {
	e := setupRestoreKey(t)
	tok := e.addUser(t, "cust1", models.RoleUser, "")
	code, out := e.post("/auth/restore-key/register/options", tok, nil)
	delete(out, "challenge")
	got, _ := json.Marshal(out)
	const want = `{"attestation":"none","authenticatorSelection":{"requireResidentKey":true,"residentKey":"required","userVerification":"discouraged"},"pubKeyCredParams":[{"alg":-7,"type":"public-key"}],"rp":{"id":"waddify.example","name":"Waddify"},"user":{"displayName":"cust1","id":"Y3VzdDE","name":"cust1"}}`
	if code != http.StatusOK || string(got) != want {
		t.Errorf("got %d %s\nwant %s", code, got, want)
	}
}

func TestRestoreKey_LoginRefusals(t *testing.T) {
	e := setupRestoreKey(t)
	tok := e.addUser(t, "cust1", models.RoleUser, "")
	e.addUser(t, "victim2", models.RoleUser, "")
	d := e.register(t, tok)

	e.mustRefuse(t, restorekeytest.New(testRPID), "cust1") // never registered
	e.mustRefuse(t, d, "victim2")                          // someone else's user ID

	forged := restorekeytest.New(testRPID)
	forged.ID = d.ID
	e.mustRefuse(t, forged, "cust1") // right ID, wrong private key

	// A challenge works once, and only for what it was issued for.
	ch := e.challenge(t, "/auth/restore-key/login/options", "")
	msg := map[string]any{"credential": d.Get(ch, "cust1")}
	if code, out := e.post("/auth/restore-key/login", "", msg); code != http.StatusOK {
		t.Fatalf("restore: %d %v", code, out)
	}
	if code, _ := e.post("/auth/restore-key/login", "", msg); code != http.StatusUnauthorized {
		t.Errorf("a replayed sign-in answered %d", code)
	}
	ch = e.challenge(t, "/auth/restore-key/register/options", tok)
	if code, _ := e.post("/auth/restore-key/login", "", map[string]any{"credential": d.Get(ch, "cust1")}); code != http.StatusUnauthorized {
		t.Errorf("a registration challenge was accepted for a sign-in: %d", code)
	}

	for _, body := range []any{nil, map[string]any{}, map[string]any{"credential": "x"}, map[string]any{"credential": strings.Repeat("x", maxRestoreKeyBodyBytes)}} {
		if code, _ := e.post("/auth/restore-key/login", "", body); code != http.StatusBadRequest && code != http.StatusUnauthorized {
			t.Errorf("malformed body answered %d", code)
		}
	}

	// None of this may lock the address out of the normal login.
	if rec := e.login("cust1"); rec.Code != http.StatusOK {
		t.Errorf("login after refused keys: %d %s", rec.Code, rec.Body)
	}
}

func TestRestoreKey_RegisterRefusals(t *testing.T) {
	e := setupRestoreKey(t)
	tok1 := e.addUser(t, "cust1", models.RoleUser, "")
	tok2 := e.addUser(t, "cust22", models.RoleUser, "")
	for _, p := range []string{"/auth/restore-key/register/options", "/auth/restore-key/register"} {
		if code, _ := e.post(p, "", nil); code != http.StatusUnauthorized {
			t.Errorf("%s without a session: %d", p, code)
		}
	}
	// A challenge of another user, and one meant for sign-in.
	for _, ch := range []string{e.challenge(t, "/auth/restore-key/register/options", tok1), e.challenge(t, "/auth/restore-key/login/options", "")} {
		d := restorekeytest.New(testRPID)
		if code, out := e.post("/auth/restore-key/register", tok2, map[string]any{"credential": d.Create(ch)}); code != http.StatusBadRequest {
			t.Errorf("foreign challenge: %d %v", code, out)
		}
	}
	// A key ID that belongs to someone else must not be taken over.
	d := e.register(t, tok1)
	thief := restorekeytest.New(testRPID)
	thief.ID = d.ID
	if code, out := e.registerWith(t, thief, tok2); code != http.StatusBadRequest {
		t.Errorf("taken key ID: %d %v", code, out)
	}
	if code, out := e.restore(t, d, "cust1"); code != http.StatusOK {
		t.Errorf("the owner of the key must keep it: %d %v", code, out)
	}
}

func TestRestoreKey_KeepsTheNewestTen(t *testing.T) {
	e := setupRestoreKey(t)
	tok := e.addUser(t, "cust1", models.RoleUser, "")
	var devices []*restorekeytest.Device
	for range 11 {
		devices = append(devices, e.register(t, tok))
		time.Sleep(2 * time.Millisecond) // created_at has millisecond precision
	}
	e.mustRefuse(t, devices[0], "cust1")
	for _, d := range devices[1:] {
		if code, out := e.restore(t, d, "cust1"); code != http.StatusOK {
			t.Errorf("a recent key was dropped: %d %v", code, out)
		}
	}
}

func TestRestoreKey_Logout(t *testing.T) {
	e := setupRestoreKey(t)
	tok := e.addUser(t, "cust1", models.RoleUser, "")
	otherTok := e.addUser(t, "cust22", models.RoleUser, "")
	phone, tablet, other := e.register(t, tok), e.register(t, tok), e.register(t, otherTok)

	// Someone else's key is left alone.
	if code, out := e.post("/auth/logout", otherTok, map[string]string{"restore_credential_id": phone.CredentialID()}); code != http.StatusOK {
		t.Fatalf("logout: %d %v", code, out)
	}
	if code, _ := e.restore(t, phone, "cust1"); code != http.StatusOK {
		t.Error("a user deleted the key of another user")
	}

	if code, out := e.post("/auth/logout", tok, map[string]string{"restore_credential_id": phone.CredentialID()}); code != http.StatusOK {
		t.Fatalf("logout: %d %v", code, out)
	}
	e.mustRefuse(t, phone, "cust1")
	if _, err := e.a.validateToken(context.Background(), tok); err == nil {
		t.Error("the session survived the logout")
	}
	for _, d := range []struct {
		dev  *restorekeytest.Device
		user string
	}{{tablet, "cust1"}, {other, "cust22"}} {
		if code, _ := e.restore(t, d.dev, d.user); code != http.StatusOK {
			t.Errorf("the logout removed a key it did not name (%s)", d.user)
		}
	}
}

// Whatever ends all sessions of a user must end the restore keys too.
func TestRestoreKey_RevokedWithTheSessions(t *testing.T) {
	e := setupRestoreKey(t)
	ctx := context.Background()

	t.Run("password reset", func(t *testing.T) {
		tok := e.addUser(t, "reset1", models.RoleUser, "")
		d := e.register(t, tok)
		if err := e.s.SetOTP(ctx, "reset1@example.com", "123456"); err != nil {
			t.Fatal(err)
		}
		reset, err := e.s.VerifyOTPAndIssueResetToken(ctx, "reset1@example.com", "123456")
		if err != nil {
			t.Fatal(err)
		}
		if code, out := e.post("/auth/reset-password", "", map[string]string{"email": "reset1@example.com", "reset_token": reset, "new_password": "N3w-Passw0rd!x"}); code != http.StatusOK {
			t.Fatalf("reset: %d %v", code, out)
		}
		e.mustRefuse(t, d, "reset1")
	})

	t.Run("email change", func(t *testing.T) {
		tok := e.addUser(t, "mail22", models.RoleUser, "")
		d := e.register(t, tok)
		if err := e.s.SetPendingEmailChange(ctx, "mail22", &models.PendingEmailChange{UserID: "mail22", NewEmail: "fresh@example.com"}, "123456"); err != nil {
			t.Fatal(err)
		}
		if code, out := e.post("/auth/email-change/confirm", tok, map[string]string{"otp": "123456"}); code != http.StatusOK {
			t.Fatalf("email change: %d %v", code, out)
		}
		e.mustRefuse(t, d, "mail22")
	})

	t.Run("account deletion of an owner and the staff", func(t *testing.T) {
		tok := e.addUser(t, "owner333", models.RoleOwner, "")
		empTok := e.addUser(t, "emp4444444", models.RoleEmployee, "owner333")
		owner, emp := e.register(t, tok), e.register(t, empTok)
		if rec := e.delete(tok, rightPassword); rec.Code != http.StatusOK {
			t.Fatalf("delete: %d %s", rec.Code, rec.Body)
		}
		e.mustRefuse(t, owner, "owner333")
		e.mustRefuse(t, emp, "emp4444444")
	})
}

// A key that is still stored must not open an account that may not sign in.
func TestRestoreKey_AccountState(t *testing.T) {
	e := setupRestoreKey(t)
	ctx := context.Background()
	set := func(id string, fields bson.M) {
		t.Helper()
		if err := e.s.UpdateUser(ctx, id, bson.M{"$set": fields}); err != nil {
			t.Fatal(err)
		}
	}
	tok := e.addUser(t, "owner1", models.RoleOwner, "")
	empTok := e.addUser(t, "emp22222", models.RoleEmployee, "owner1")
	owner, emp := e.register(t, tok), e.register(t, empTok)

	set("emp22222", bson.M{"is_active": false})
	if code, out := e.restore(t, emp, "emp22222"); code != http.StatusForbidden || out["token"] != nil {
		t.Errorf("frozen employee: %d %v", code, out)
	}
	set("emp22222", bson.M{"is_active": true})

	// Opening the app on a new phone must not cancel a deletion.
	set("owner1", bson.M{"delete_after": time.Now().Add(time.Hour)})
	e.mustRefuse(t, owner, "owner1")
	if u := e.s.GetByID(ctx, "owner1"); u.DeleteAfter == nil {
		t.Error("the restore key reopened a closed account")
	}
	if code, out := e.restore(t, emp, "emp22222"); code != http.StatusForbidden || out["token"] != nil {
		t.Errorf("employee of a closed owner: %d %v", code, out)
	}
}

func TestRestoreKey_FailedRevocationIsReported(t *testing.T) {
	e := setupRestoreKey(t)
	e.addUser(t, "cust1", models.RoleUser, "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := e.a.revokeAll(ctx, "cust1"); err == nil {
		t.Error("a failed delete of the restore keys must be reported")
	}
}

func TestRestoreKey_OffWithoutConfiguration(t *testing.T) {
	e := setupRestoreKey(t)
	tok := e.addUser(t, "cust1", models.RoleUser, "")
	e.a.restoreKeys = restorekey.Verifier{}
	for _, p := range []string{"register/options", "register", "login/options", "login"} {
		if code, out := e.post("/auth/restore-key/"+p, tok, nil); code != http.StatusServiceUnavailable || out["code"] != errCodeRestoreKeysDisabled {
			t.Errorf("%s: %d %v", p, code, out)
		}
		rec := httptest.NewRecorder()
		e.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/auth/restore-key/%s", p), nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("GET %s: %d", p, rec.Code)
		}
	}
}
