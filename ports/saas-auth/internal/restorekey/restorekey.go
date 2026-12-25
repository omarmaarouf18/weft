// Package restorekey checks the WebAuthn messages of Android restore keys
// (Restore Credentials), which sign a user in on a new device (saas-core issue #63).
//
// It covers only what a restore key sends: one ES256 key and no attestation.
// A restore key works without the user being verified, so it must never be
// accepted where a passkey is expected.
package restorekey

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	typeCreate = "webauthn.create"
	typeGet    = "webauthn.get"

	flagUserPresent  = 0x01
	flagAttestedData = 0x40

	// authDataMinLen: rpIdHash (32), flags (1), signCount (4).
	authDataMinLen = 37
	// maxCredentialIDLen is the WebAuthn limit.
	maxCredentialIDLen = 1023

	challengeLen = 32

	originPrefix = "android:apk-key-hash:"
)

// Verifier holds what a message must match.
type Verifier struct {
	// RPID is the domain the keys are made for.
	RPID string
	// Origins are the accepted app signing certificates, as
	// android:apk-key-hash:<base64url SHA-256>.
	Origins []string
}

// ParseOrigin checks one entry of the accepted origins.
func ParseOrigin(s string) error {
	hash, ok := strings.CutPrefix(s, originPrefix)
	if !ok {
		return fmt.Errorf("must start with %s", originPrefix)
	}
	// Strict and unpadded: this is compared as text with what Android sends.
	raw, err := base64.RawURLEncoding.Strict().DecodeString(hash)
	if err != nil || len(raw) != sha256.Size {
		return errors.New("the hash must be an unpadded base64url SHA-256")
	}
	return nil
}

// credential is the JSON Android returns for both ceremonies.
type credential struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Response struct {
		ClientDataJSON    string `json:"clientDataJSON"`
		AttestationObject string `json:"attestationObject"`
		AuthenticatorData string `json:"authenticatorData"`
		Signature         string `json:"signature"`
		UserHandle        string `json:"userHandle"`
	} `json:"response"`
}

// Registration is a checked creation message.
type Registration struct {
	Challenge    string
	CredentialID string
	// PublicKey is the uncompressed P-256 point (65 bytes).
	PublicKey []byte
}

// Assertion is a sign-in message. Its signature is not checked yet: call
// Verify with the stored public key.
type Assertion struct {
	Challenge    string
	CredentialID string
	// UserID is the user the key says it belongs to.
	UserID string

	signed    []byte
	signature []byte
}

// ParseRegistration checks everything in a creation message except that its
// challenge is one we issued.
func (v Verifier) ParseRegistration(raw []byte) (*Registration, error) {
	cred, challenge, _, err := v.parse(raw, typeCreate)
	if err != nil {
		return nil, err
	}
	attObj, err := decode(cred.Response.AttestationObject)
	if err != nil {
		return nil, fmt.Errorf("attestationObject: %w", err)
	}
	authData, err := authDataFromAttestation(attObj)
	if err != nil {
		return nil, fmt.Errorf("attestationObject: %w", err)
	}
	if err := v.checkAuthData(authData); err != nil {
		return nil, err
	}
	id, pub, err := attestedKey(authData)
	if err != nil {
		return nil, err
	}
	if cred.ID != id {
		return nil, errors.New("credential id does not match the authenticator data")
	}
	return &Registration{Challenge: challenge, CredentialID: id, PublicKey: pub}, nil
}

// ParseAssertion checks everything in a sign-in message except the signature
// and that its challenge is one we issued.
func (v Verifier) ParseAssertion(raw []byte) (*Assertion, error) {
	cred, challenge, clientData, err := v.parse(raw, typeGet)
	if err != nil {
		return nil, err
	}
	authData, err := decode(cred.Response.AuthenticatorData)
	if err != nil {
		return nil, fmt.Errorf("authenticatorData: %w", err)
	}
	if err := v.checkAuthData(authData); err != nil {
		return nil, err
	}
	sig, err := decode(cred.Response.Signature)
	if err != nil {
		return nil, fmt.Errorf("signature: %w", err)
	}
	user, err := decode(cred.Response.UserHandle)
	if err != nil || len(user) == 0 {
		return nil, errors.New("userHandle is missing or invalid")
	}
	hash := sha256.Sum256(clientData)
	return &Assertion{
		Challenge:    challenge,
		CredentialID: cred.ID,
		UserID:       string(user),
		signed:       append(bytes.Clone(authData), hash[:]...),
		signature:    sig,
	}, nil
}

// Verify checks the signature with the public key stored at registration.
// Restore keys always report a signature counter of 0, so it is not looked at.
func (a *Assertion) Verify(publicKey []byte) error {
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), publicKey)
	if err != nil {
		return fmt.Errorf("stored public key: %w", err)
	}
	digest := sha256.Sum256(a.signed)
	if !ecdsa.VerifyASN1(pub, digest[:], a.signature) {
		return errors.New("wrong signature")
	}
	return nil
}

func (v Verifier) parse(raw []byte, wantType string) (cred credential, challenge string, clientData []byte, err error) {
	fail := func(err error) (credential, string, []byte, error) { return credential{}, "", nil, err }
	if err := json.Unmarshal(raw, &cred); err != nil {
		return fail(fmt.Errorf("credential: %w", err))
	}
	if cred.Type != "public-key" {
		return fail(errors.New("credential type is not public-key"))
	}
	// One spelling per ID: it is the key of the stored credential.
	id, err := base64.RawURLEncoding.Strict().DecodeString(cred.ID)
	if err != nil || len(id) == 0 || len(id) > maxCredentialIDLen {
		return fail(errors.New("credential id is missing or invalid"))
	}
	clientData, err = decode(cred.Response.ClientDataJSON)
	if err != nil {
		return fail(fmt.Errorf("clientDataJSON: %w", err))
	}
	var cd struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
		Origin    string `json:"origin"`
	}
	if err := json.Unmarshal(clientData, &cd); err != nil {
		return fail(fmt.Errorf("clientDataJSON: %w", err))
	}
	if cd.Type != wantType {
		return fail(fmt.Errorf("clientDataJSON type is not %s", wantType))
	}
	if !slices.Contains(v.Origins, cd.Origin) {
		return fail(fmt.Errorf("origin %q is not accepted", cd.Origin))
	}
	ch, err := base64.RawURLEncoding.Strict().DecodeString(cd.Challenge)
	if err != nil || len(ch) != challengeLen {
		return fail(errors.New("challenge is invalid"))
	}
	return cred, cd.Challenge, clientData, nil
}

func (v Verifier) checkAuthData(authData []byte) error {
	if len(authData) < authDataMinLen {
		return errors.New("authenticator data is too short")
	}
	want := sha256.Sum256([]byte(v.RPID))
	if subtle.ConstantTimeCompare(authData[:32], want[:]) != 1 {
		return errors.New("the key was made for another domain")
	}
	if authData[32]&flagUserPresent == 0 {
		return errors.New("user-present flag is not set")
	}
	return nil
}

// attestedKey reads the credential ID and the public key from the
// authenticator data of a creation message.
func attestedKey(authData []byte) (id string, publicKey []byte, err error) {
	if authData[32]&flagAttestedData == 0 {
		return "", nil, errors.New("authenticator data holds no key")
	}
	// AAGUID (16), then the length of the credential ID (2).
	rest := authData[authDataMinLen:]
	if len(rest) < 18 {
		return "", nil, errors.New("authenticator data is too short")
	}
	n := int(rest[16])<<8 | int(rest[17])
	rest = rest[18:]
	if n == 0 || n > maxCredentialIDLen || len(rest) < n {
		return "", nil, errors.New("credential id length is invalid")
	}
	publicKey, err = parseCOSEKey(rest[n:])
	if err != nil {
		return "", nil, fmt.Errorf("public key: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(rest[:n]), publicKey, nil
}

// decode reads base64url, padded or not.
func decode(s string) ([]byte, error) {
	if s == "" {
		return nil, errors.New("missing")
	}
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
}
