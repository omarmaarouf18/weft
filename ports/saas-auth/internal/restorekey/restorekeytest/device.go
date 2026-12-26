// Package restorekeytest plays the part of an Android device in tests of
// restore keys.
package restorekeytest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
)

// Origin is the signing certificate the device reports by default.
const Origin = "android:apk-key-hash:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

// Device holds one restore key. Tests change its fields to send wrong data.
type Device struct {
	Key    *ecdsa.PrivateKey
	ID     []byte
	RPID   string
	Origin string
	Flags  byte // without the attested-data flag
}

// New makes a device with a fresh key.
func New(rpID string) *Device {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	id := make([]byte, 32)
	if _, err := rand.Read(id); err != nil {
		panic(err)
	}
	// User present, backup eligible: what Google Play services reports.
	return &Device{Key: key, ID: id, RPID: rpID, Origin: Origin, Flags: 0x09}
}

// CredentialID is the ID as the server stores it.
func (d *Device) CredentialID() string { return b64(d.ID) }

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func (d *Device) clientData(typ, challenge string) []byte {
	return mustJSON(map[string]any{"type": typ, "challenge": challenge, "origin": d.Origin, "androidPackageName": "app.waddify"})
}

func (d *Device) authData(extraFlags byte) []byte {
	h := sha256.Sum256([]byte(d.RPID))
	return append(h[:], d.Flags|extraFlags, 0, 0, 0, 0)
}

// COSEKey is the public key as authenticator data carries it.
func (d *Device) COSEKey() []byte {
	point, err := d.Key.PublicKey.Bytes()
	if err != nil {
		panic(err)
	}
	// {1: 2, 3: -7, -1: 1, -2: x, -3: y}
	b := []byte{0xa5, 0x01, 0x02, 0x03, 0x26, 0x20, 0x01, 0x21, 0x58, 32}
	b = append(b, point[1:33]...)
	b = append(b, 0x22, 0x58, 32)
	return append(b, point[33:]...)
}

// appendLen appends the length of data as two bytes.
func appendLen(b, data []byte) []byte {
	// #nosec G115 -- test data, far shorter than 64 KiB
	return binary.BigEndian.AppendUint16(b, uint16(len(data)))
}

// Create answers creation options with the given challenge.
func (d *Device) Create(challenge string) json.RawMessage {
	auth := append(d.authData(0x40), make([]byte, 16)...)
	auth = appendLen(auth, d.ID)
	auth = append(auth, d.ID...)
	auth = append(auth, d.COSEKey()...)

	// {"fmt": "none", "attStmt": {}, "authData": auth}
	att := []byte{0xa3, 0x63, 'f', 'm', 't', 0x64, 'n', 'o', 'n', 'e', 0x67, 'a', 't', 't', 'S', 't', 'm', 't', 0xa0, 0x68, 'a', 'u', 't', 'h', 'D', 'a', 't', 'a', 0x59}
	att = append(appendLen(att, auth), auth...)
	return mustJSON(map[string]any{
		"id": b64(d.ID), "rawId": b64(d.ID), "type": "public-key",
		"response": map[string]any{"clientDataJSON": b64(d.clientData("webauthn.create", challenge)), "attestationObject": b64(att)},
	})
}

// Get answers sign-in options with the given challenge.
func (d *Device) Get(challenge, userID string) json.RawMessage {
	auth, client := d.authData(0), d.clientData("webauthn.get", challenge)
	clientHash := sha256.Sum256(client)
	digest := sha256.Sum256(append(append([]byte{}, auth...), clientHash[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, d.Key, digest[:])
	if err != nil {
		panic(err)
	}
	return mustJSON(map[string]any{
		"id": b64(d.ID), "rawId": b64(d.ID), "type": "public-key",
		"response": map[string]any{
			"clientDataJSON": b64(client), "authenticatorData": b64(auth),
			"signature": b64(sig), "userHandle": b64([]byte(userID)),
		},
	})
}
