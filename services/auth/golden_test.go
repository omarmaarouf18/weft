package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Golden values pin what the auth service writes to its stores, so that data written by v1.0 stays
// readable by every v1.x (docs/COMPATIBILITY.md, "Persisted and wire formats"): the key names and
// JSON of the one-time-code and refresh-token records, the SHA-256 and HMAC inputs behind them, and
// the document the user collection holds. testdata/formats.json is what v1.0 produced for the fixed
// inputs below, except the signed refresh token, a format added later. If a test here fails, a format changed, which v1 does not do (a user's refresh token
// or pending code would stop working); if a change is ever intended, regenerate with
//
//	go test ./services/auth -run TestGolden -update
//
// from the services directory and read the diff as a breaking change.

var update = flag.Bool("update", false, "rewrite testdata/formats.json")

const (
	goldenOTPSecret = "golden-otp-secret"
	goldenToken     = "golden-refresh-token-0123456789"
	goldenEmail     = "golden@example.com"
	goldenCode      = "123456"
)

var goldenTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// goldenValues are the derived values and serialized records for the fixed inputs.
func goldenValues(t *testing.T) map[string]string {
	t.Helper()
	a := &Auth{otpKey: deriveKey(goldenOTPSecret, "otp"), refreshMAC: deriveKey(goldenOTPSecret, "refresh"), tokenMAC: deriveKey(goldenOTPSecret, "refresh-token")}
	refresh := a.sealRefresh(refreshKey(goldenToken), refreshRecord{UserID: "user-1", SID: "sid-1", Client: "web", AMR: []string{"otp", "email"}, IssuedAt: goldenTime.UnixMilli()})
	otp, err := json.Marshal(otpRecord{Hash: a.codeHash(ChannelEmail, goldenEmail, goldenCode), Attempts: 2})
	if err != nil {
		t.Fatal(err)
	}
	user, err := bson.Marshal(User{ID: "user-1", Email: goldenEmail, Role: "user", CreatedAt: goldenTime})
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"otp key (HMAC key from the secret, purpose otp), hex":             hex.EncodeToString(a.otpKey),
		"code hash (HMAC-SHA256 of channel NUL destination NUL code), hex": a.codeHash(ChannelEmail, goldenEmail, goldenCode),
		"refresh key (HMAC key from the secret, purpose refresh), hex":     hex.EncodeToString(a.refreshMAC),
		"store key of a pending code":                                      otpKey(ChannelEmail, goldenEmail),
		"store key of a refresh token (SHA-256 of the token)":              refreshKey(goldenToken),
		"store key of a used refresh token":                                usedKey(goldenToken),
		"refresh token of a session, lifetime 1h":                          a.signRefreshToken(goldenToken, tokenSession{SID: "sid-1", IssuedAt: goldenTime, Expires: goldenTime.Add(time.Hour)}),
		"stored pending code (JSON)":                                       string(otp),
		"stored refresh record (JSON)":                                     refresh,
		"user document (users collection)":                                 bson.Raw(user).String(),
	}
}

func loadGolden(t *testing.T, got map[string]string) map[string]string {
	t.Helper()
	path := filepath.Join("testdata", "formats.json")
	if *update {
		b, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(b, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(path) // #nosec G304 -- fixed fixture path
	if err != nil {
		t.Fatalf("%v: run go test -run TestGolden -update to create it", err)
	}
	var want map[string]string
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	return want
}

// TestGoldenFormats: what the service writes today is what v1.0 wrote.
func TestGoldenFormats(t *testing.T) {
	got := goldenValues(t)
	want := loadGolden(t, got)
	var names []string
	for k := range want {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		if got[k] != want[k] {
			t.Errorf("%s changed:\n got: %s\nwant: %s", k, got[k], want[k])
		}
	}
	if len(got) != len(want) {
		t.Errorf("the set of golden values changed: %d now, %d in testdata/formats.json", len(got), len(want))
	}
}

// TestGoldenRecordsStillWork: a pending code and a refresh token that v1.0 stored are honoured by
// today's handlers.
func TestGoldenRecordsStillWork(t *testing.T) {
	want := loadGolden(t, goldenValues(t))
	h := newHarness(t)
	h.a.otpKey, h.a.refreshMAC = deriveKey(goldenOTPSecret, "otp"), deriveKey(goldenOTPSecret, "refresh")
	ctx := context.Background()

	t.Run("a pending code written by v1.0 signs the user in", func(t *testing.T) {
		if err := h.a.kv.Set(ctx, otpKey(ChannelEmail, goldenEmail), want["stored pending code (JSON)"], time.Minute); err != nil {
			t.Fatal(err)
		}
		st, out := h.do("POST", "/auth/otp/verify", "", map[string]string{"channel": "email", "destination": goldenEmail, "code": goldenCode})
		if st != 200 || out["access_token"] == nil || out["refresh_token"] == nil {
			t.Fatalf("verify = %d %v", st, out)
		}
	})

	t.Run("a refresh token written by v1.0 is exchanged", func(t *testing.T) {
		// The record is signed, so it is stored exactly as v1.0 wrote it and
		// the user it names is put in this test's store.
		mu := h.a.users.(*MemoryUsers)
		mu.mu.Lock()
		mu.byID["user-1"] = &User{ID: "user-1", Email: "refresh-golden@example.com", Role: "user", CreatedAt: goldenTime}
		mu.mu.Unlock()
		if err := h.a.kv.Set(ctx, refreshKey(goldenToken), want["stored refresh record (JSON)"], time.Hour); err != nil {
			t.Fatal(err)
		}
		st, out := h.do("POST", "/auth/refresh", "", map[string]string{"refresh_token": goldenToken})
		if st != 200 || out["access_token"] == nil {
			t.Fatalf("refresh = %d %v", st, out)
		}
		// It was consumed: the next use is refused.
		if st, _ := h.do("POST", "/auth/refresh", "", map[string]string{"refresh_token": goldenToken}); st != 401 {
			t.Fatalf("second use = %d, want 401", st)
		}
	})
}
