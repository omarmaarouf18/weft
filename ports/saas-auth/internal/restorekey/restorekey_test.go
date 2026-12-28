package restorekey_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/restorekey"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/restorekey/restorekeytest"
)

const rpID = "waddify.example"

var (
	verifier  = restorekey.Verifier{RPID: rpID, Origins: []string{restorekeytest.Origin}}
	challenge = base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
)

func TestRegisterThenSignIn(t *testing.T) {
	d := restorekeytest.New(rpID)
	reg, err := verifier.ParseRegistration(d.Create(challenge))
	if err != nil {
		t.Fatal(err)
	}
	if reg.Challenge != challenge || reg.CredentialID != d.CredentialID() {
		t.Fatalf("unexpected registration: %+v", reg)
	}
	as, err := verifier.ParseAssertion(d.Get(challenge, "user1"))
	if err != nil {
		t.Fatal(err)
	}
	if as.Challenge != challenge || as.CredentialID != reg.CredentialID || as.UserID != "user1" {
		t.Fatalf("unexpected assertion: %+v", as)
	}
	if err := as.Verify(reg.PublicKey); err != nil {
		t.Fatal(err)
	}

	other, err := verifier.ParseRegistration(restorekeytest.New(rpID).Create(challenge))
	if err != nil {
		t.Fatal(err)
	}
	if as.Verify(other.PublicKey) == nil {
		t.Error("a signature of another key was accepted")
	}
	if as.Verify(nil) == nil {
		t.Error("an empty public key was accepted")
	}
}

func TestRefusals(t *testing.T) {
	cases := map[string]struct {
		device    func(d *restorekeytest.Device)
		challenge string
		want      string
	}{
		"another domain":     {device: func(d *restorekeytest.Device) { d.RPID = "evil.example" }, want: "another domain"},
		"another app":        {device: func(d *restorekeytest.Device) { d.Origin = strings.Replace(d.Origin, "AAA", "BBB", 1) }, want: "not accepted"},
		"a web page":         {device: func(d *restorekeytest.Device) { d.Origin = "https://" + rpID }, want: "not accepted"},
		"no user presence":   {device: func(d *restorekeytest.Device) { d.Flags = 0x08 }, want: "user-present"},
		"short challenge":    {device: func(*restorekeytest.Device) {}, challenge: "AAAA", want: "challenge"},
		"no credential ID":   {device: func(d *restorekeytest.Device) { d.ID = nil }, want: "credential id"},
		"long credential ID": {device: func(d *restorekeytest.Device) { d.ID = make([]byte, 1024) }, want: "credential id"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := restorekeytest.New(rpID)
			tc.device(d)
			ch := tc.challenge
			if ch == "" {
				ch = challenge
			}
			if _, err := verifier.ParseRegistration(d.Create(ch)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("registration: got %v, want %q", err, tc.want)
			}
			if _, err := verifier.ParseAssertion(d.Get(ch, "user1")); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("sign-in: got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestCeremoniesAreNotInterchangeable(t *testing.T) {
	d := restorekeytest.New(rpID)
	if _, err := verifier.ParseRegistration(d.Get(challenge, "user1")); err == nil {
		t.Error("a sign-in message was accepted as a registration")
	}
	if _, err := verifier.ParseAssertion(d.Create(challenge)); err == nil {
		t.Error("a registration was accepted as a sign-in message")
	}
	if _, err := verifier.ParseAssertion(d.Get(challenge, "")); err == nil {
		t.Error("a sign-in message without a user was accepted")
	}
}

// TestSignatureCoversTheMessage changes signed parts after signing.
func TestSignatureCoversTheMessage(t *testing.T) {
	d := restorekeytest.New(rpID)
	reg, err := verifier.ParseRegistration(d.Create(challenge))
	if err != nil {
		t.Fatal(err)
	}
	signed, other := d.Get(challenge, "user1"), d.Get(base64.RawURLEncoding.EncodeToString(make([]byte, 32)), "user1")
	d.Flags = 0x01
	otherFlags := d.Get(challenge, "user1")
	for field, from := range map[string]json.RawMessage{"clientDataJSON": other, "authenticatorData": otherFlags} {
		var msg, src map[string]any
		_ = json.Unmarshal(signed, &msg)
		_ = json.Unmarshal(from, &src)
		msg["response"].(map[string]any)[field] = src["response"].(map[string]any)[field]
		raw, _ := json.Marshal(msg)
		as, err := verifier.ParseAssertion(raw)
		if err != nil {
			t.Fatalf("%s: %v", field, err)
		}
		if as.Verify(reg.PublicKey) == nil {
			t.Errorf("a changed %s was accepted", field)
		}
	}
}

func TestParseOrigin(t *testing.T) {
	if err := restorekey.ParseOrigin(restorekeytest.Origin); err != nil {
		t.Errorf("valid origin refused: %v", err)
	}
	for _, bad := range []string{"", "https://waddify.example", "android:apk-key-hash:", "android:apk-key-hash:AAAA", restorekeytest.Origin + "="} {
		if restorekey.ParseOrigin(bad) == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func FuzzParseRegistration(f *testing.F) {
	d := restorekeytest.New(rpID)
	var msg struct {
		Response struct {
			AttestationObject string `json:"attestationObject"`
		} `json:"response"`
	}
	_ = json.Unmarshal(d.Create(challenge), &msg)
	att, _ := base64.RawURLEncoding.DecodeString(msg.Response.AttestationObject)
	f.Add(att)
	f.Add([]byte{0xbb, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
	f.Add([]byte{0xa1, 0x9b, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
	f.Add([]byte{0xa1, 0x61, 'a', 0x81, 0x81, 0x81, 0x81, 0x81, 0x81, 0x00})
	f.Fuzz(func(t *testing.T, att []byte) {
		var full map[string]any
		_ = json.Unmarshal(d.Create(challenge), &full)
		full["response"].(map[string]any)["attestationObject"] = base64.RawURLEncoding.EncodeToString(att)
		raw, _ := json.Marshal(full)
		if reg, err := verifier.ParseRegistration(raw); err == nil && (len(reg.PublicKey) != 65 || reg.CredentialID != d.CredentialID()) {
			t.Fatalf("accepted a malformed key: %+v", reg)
		}
	})
}
