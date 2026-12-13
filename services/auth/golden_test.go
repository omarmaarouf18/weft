package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// The files in testdata/golden-v1 were written by v1.0 and are never
// regenerated (see its README). These tests fail on any change to how auth
// stores one-time codes, refresh tokens and users.

type goldenStore struct {
	OTPKey            string `json:"otp_key"`
	Channel           string `json:"channel"`
	Destination       string `json:"destination"`
	Code              string `json:"code"`
	OTPStoreKey       string `json:"otp_store_key"`
	OTPStoreValue     string `json:"otp_store_value"`
	RefreshToken      string `json:"refresh_token"`
	RefreshStoreKey   string `json:"refresh_store_key"`
	RefreshUsedKey    string `json:"refresh_used_key"`
	RefreshStoreValue string `json:"refresh_store_value"`
	UserID            string `json:"user_id"`
}

func loadGolden(t *testing.T) (goldenStore, *harness) {
	t.Helper()
	b, err := os.ReadFile("testdata/golden-v1/store.json")
	if err != nil {
		t.Fatal(err)
	}
	var g goldenStore
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	return g, newHarnessEnv(t, map[string]string{"APP_ENV": "test", "OTP_KEY": g.OTPKey})
}

// TestGoldenOneTimeCode: a code v1.0 stored is accepted, and a code stored
// today is written under the same key with the same record and hash.
func TestGoldenOneTimeCode(t *testing.T) {
	g, h := loadGolden(t)
	ctx := context.Background()
	if k := otpKey(g.Channel, g.Destination); k != g.OTPStoreKey {
		t.Errorf("code key = %s, v1.0 wrote %s", k, g.OTPStoreKey)
	}
	want := fmt.Sprintf(`{"h":"%s","a":0}`, h.a.codeHash(g.Channel, g.Destination, g.Code))
	if want != g.OTPStoreValue {
		t.Errorf("code record = %s, v1.0 wrote %s", want, g.OTPStoreValue)
	}

	if err := h.a.kv.Set(ctx, g.OTPStoreKey, g.OTPStoreValue, time.Minute); err != nil {
		t.Fatal(err)
	}
	if st, out := h.do("POST", "/auth/otp/verify", "", map[string]string{"channel": g.Channel, "destination": g.Destination, "code": g.Code}); st != 200 {
		t.Errorf("a code stored by v1.0: %d %v, want 200", st, out)
	}

	if st, _ := h.do("POST", "/auth/otp/request", "", map[string]string{"channel": g.Channel, "destination": g.Destination}); st != 202 {
		t.Fatalf("request: %d", st)
	}
	code := h.cap.code(t, g.Destination)
	got, err := h.a.kv.Get(ctx, g.OTPStoreKey)
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf(`{"h":"%s","a":0}`, h.a.codeHash(g.Channel, g.Destination, code)); got != want {
		t.Errorf("a code stored today = %s, want the v1.0 layout %s", got, want)
	}
}

// TestGoldenRefreshToken: a refresh token v1.0 stored still refreshes, under
// the same keys, and today's record has the same fields.
func TestGoldenRefreshToken(t *testing.T) {
	g, h := loadGolden(t)
	ctx := context.Background()
	if k := refreshKey(g.RefreshToken); k != g.RefreshStoreKey {
		t.Errorf("refresh key = %s, v1.0 wrote %s", k, g.RefreshStoreKey)
	}
	if k := usedKey(g.RefreshToken); k != g.RefreshUsedKey {
		t.Errorf("used key = %s, v1.0 wrote %s", k, g.RefreshUsedKey)
	}
	var rec refreshRecord
	if err := json.Unmarshal([]byte(g.RefreshStoreValue), &rec); err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(rec); string(b) != g.RefreshStoreValue {
		t.Errorf("refresh record layout changed:\n got %s\nwant %s", b, g.RefreshStoreValue)
	}

	users := h.a.users.(*MemoryUsers)
	users.mu.Lock()
	users.byID[g.UserID] = &User{ID: g.UserID, Email: g.Destination, Role: "user", CreatedAt: time.UnixMilli(rec.IssuedAt)}
	users.mu.Unlock()
	if err := h.a.kv.Set(ctx, g.RefreshStoreKey, g.RefreshStoreValue, time.Hour); err != nil {
		t.Fatal(err)
	}
	st, out := h.do("POST", "/auth/refresh", "", map[string]string{"refresh_token": g.RefreshToken})
	if st != 200 {
		t.Fatalf("a refresh token stored by v1.0: %d %v, want 200", st, out)
	}
	if sid, err := h.a.kv.Get(ctx, g.RefreshUsedKey); err != nil || sid != rec.SID {
		t.Errorf("used marker = %q, %v; want the session id %q", sid, err, rec.SID)
	}
}

// TestGoldenUserDocument: a user document v1.0 stored in MongoDB decodes, and
// encodes back to the same bytes.
func TestGoldenUserDocument(t *testing.T) {
	b, err := os.ReadFile("testdata/golden-v1/user.extjson")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.TrimSpace(string(b))
	var u User
	if err := bson.UnmarshalExtJSON([]byte(want), true, &u); err != nil {
		t.Fatal(err)
	}
	if u.ID == "" || u.Email != "golden@example.test" || u.Role != "user" || u.CreatedAt.IsZero() {
		t.Errorf("decoded user = %+v", u)
	}
	got, err := bson.MarshalExtJSON(u, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("user document layout changed:\n got %s\nwant %s", got, want)
	}
}
