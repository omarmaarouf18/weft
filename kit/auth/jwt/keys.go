package jwt

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
)

// Keys is the key material of a Manager. Build it with NewSigningKeys (the
// issuer), or NewPublicKeys or NewRemoteKeys (services that only verify).
// Every implementation accepts EdDSA only, so tokens with any other alg
// (HS256 included) are rejected.
//
// With Ed25519 only the issuer holds a private key: a compromised service
// can verify tokens but never mint one. Every key has an id ("kid") carried
// in the token header, so keys rotate without signing anyone out: add the
// new key, make it active, and drop the old one after the longest token
// lifetime.
type Keys interface {
	// signer returns the active signing key, or ok == false for a
	// verify-only key set.
	signer() (kid string, method gojwt.SigningMethod, key any, ok bool)
	// verifyKey returns the key for a token signed with alg under kid.
	verifyKey(ctx context.Context, alg, kid string) (any, error)
	// algorithms lists the accepted algorithms (the token's alg is pinned).
	algorithms() []string
}

var (
	// ErrUnknownKey: the token names a key id this verifier does not have.
	ErrUnknownKey = errors.New("jwt: unknown signing key")
	// ErrKeysUnavailable: the verifier could not load its keys (JWKS
	// unreachable with nothing cached). Requests fail closed with 503.
	ErrKeysUnavailable = errors.New("jwt: verification keys unavailable")
	// ErrCannotSign: Issue on a verify-only Manager.
	ErrCannotSign = errors.New("jwt: this manager only verifies tokens")
)

// SigningKey is one Ed25519 key pair with its id.
type SigningKey struct {
	ID      string
	Private ed25519.PrivateKey
}

// GenerateSigningKey returns a new random key named id.
func GenerateSigningKey(id string) (SigningKey, error) {
	if err := validKID(id); err != nil {
		return SigningKey{}, err
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return SigningKey{}, err
	}
	return SigningKey{ID: id, Private: priv}, nil
}

// Public is the verification half, formatted for NewPublicKeys / ParsePublicKeys.
func (k SigningKey) Public() PublicKey {
	return PublicKey{ID: k.ID, Key: k.Private.Public().(ed25519.PublicKey)}
}

// String is "kid:base64(seed)", the JWT_SIGNING_KEYS item format. It is a
// secret.
func (k SigningKey) String() string {
	return k.ID + ":" + base64.StdEncoding.EncodeToString(k.Private.Seed())
}

// PublicKey is one Ed25519 verification key with its id.
type PublicKey struct {
	ID  string
	Key ed25519.PublicKey
}

// String is "kid:base64(public key)", the JWT_PUBLIC_KEYS item format.
func (k PublicKey) String() string { return k.ID + ":" + base64.StdEncoding.EncodeToString(k.Key) }

// SigningKeys is the issuer's key set: it signs with the first key and
// verifies with all of them (rotation: the previous key keeps verifying
// tokens it signed until they expire).
type SigningKeys struct {
	active SigningKey
	public map[string]ed25519.PublicKey
	order  []string
}

// NewSigningKeys builds the issuer's key set; keys[0] signs.
func NewSigningKeys(keys ...SigningKey) (*SigningKeys, error) {
	if len(keys) == 0 {
		return nil, errors.New("jwt: at least one signing key is required")
	}
	s := &SigningKeys{active: keys[0], public: map[string]ed25519.PublicKey{}}
	for _, k := range keys {
		if err := validKID(k.ID); err != nil {
			return nil, err
		}
		if len(k.Private) != ed25519.PrivateKeySize {
			return nil, fmt.Errorf("jwt: key %s is not an Ed25519 private key", k.ID)
		}
		if _, dup := s.public[k.ID]; dup {
			return nil, fmt.Errorf("jwt: key id %s appears twice", k.ID)
		}
		s.public[k.ID] = k.Private.Public().(ed25519.PublicKey)
		s.order = append(s.order, k.ID)
	}
	return s, nil
}

// ParseSigningKeys reads "kid:base64(seed),kid:base64(seed)" (the first
// signs). Errors never contain key material.
func ParseSigningKeys(s string) (*SigningKeys, error) {
	var keys []SigningKey
	for _, item := range splitItems(s) {
		id, b, err := parseItem(item)
		if err != nil {
			return nil, err
		}
		if len(b) != ed25519.SeedSize {
			return nil, fmt.Errorf("jwt: signing key %s must be a %d-byte seed", id, ed25519.SeedSize)
		}
		keys = append(keys, SigningKey{ID: id, Private: ed25519.NewKeyFromSeed(b)})
	}
	return NewSigningKeys(keys...)
}

// Public lists the verification keys, active first.
func (s *SigningKeys) Public() []PublicKey {
	out := make([]PublicKey, 0, len(s.order))
	for _, id := range s.order {
		out = append(out, PublicKey{ID: id, Key: s.public[id]})
	}
	return out
}

// JWKS is the public keys as a JSON Web Key Set (RFC 7517, OKP/Ed25519).
func (s *SigningKeys) JWKS() []byte { return encodeJWKS(s.Public()) }

// JWKSHandler serves JWKS. Public keys are not secret; cache for 5 min.
func (s *SigningKeys) JWKSHandler() http.Handler {
	body := s.JWKS()
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/jwk-set+json")
		w.Header().Set("Cache-Control", "public, max-age=300")
		_, _ = w.Write(body)
	})
}

func (s *SigningKeys) signer() (string, gojwt.SigningMethod, any, bool) {
	return s.active.ID, gojwt.SigningMethodEdDSA, s.active.Private, true
}

func (s *SigningKeys) verifyKey(_ context.Context, alg, kid string) (any, error) {
	if k, ok := s.public[kid]; ok && alg == gojwt.SigningMethodEdDSA.Alg() {
		return k, nil
	}
	return nil, ErrUnknownKey
}

func (s *SigningKeys) algorithms() []string { return []string{gojwt.SigningMethodEdDSA.Alg()} }

// PublicKeys verifies with a fixed set of keys (no network). Rotation means
// redeploying with the new key added before the issuer starts using it.
type PublicKeys struct{ keys map[string]ed25519.PublicKey }

// NewPublicKeys builds a verify-only key set.
func NewPublicKeys(keys ...PublicKey) (*PublicKeys, error) {
	if len(keys) == 0 {
		return nil, errors.New("jwt: at least one public key is required")
	}
	p := &PublicKeys{keys: map[string]ed25519.PublicKey{}}
	for _, k := range keys {
		if err := validKID(k.ID); err != nil {
			return nil, err
		}
		if len(k.Key) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("jwt: key %s is not an Ed25519 public key", k.ID)
		}
		p.keys[k.ID] = k.Key
	}
	return p, nil
}

// ParsePublicKeys reads "kid:base64(public key),...".
func ParsePublicKeys(s string) (*PublicKeys, error) {
	var keys []PublicKey
	for _, item := range splitItems(s) {
		id, b, err := parseItem(item)
		if err != nil {
			return nil, err
		}
		keys = append(keys, PublicKey{ID: id, Key: ed25519.PublicKey(b)})
	}
	return NewPublicKeys(keys...)
}

func (p *PublicKeys) signer() (string, gojwt.SigningMethod, any, bool) { return "", nil, nil, false }

func (p *PublicKeys) verifyKey(_ context.Context, alg, kid string) (any, error) {
	if k, ok := p.keys[kid]; ok && alg == gojwt.SigningMethodEdDSA.Alg() {
		return k, nil
	}
	return nil, ErrUnknownKey
}

func (p *PublicKeys) algorithms() []string { return []string{gojwt.SigningMethodEdDSA.Alg()} }

// RemoteOptions configures NewRemoteKeys.
type RemoteOptions struct {
	// URL of the issuer's JWKS (for example https://auth:8080/internal/jwks).
	URL string
	// Client fetches it; use the service's mTLS client. Default: a client
	// with a 5 s timeout and no TLS settings.
	Client *http.Client
	// Header is added to every fetch (optional; the fetch is authenticated
	// by the Client's mTLS certificate).
	Header http.Header
	// MaxAge: keys older than this are refreshed on the next verification
	// (default 10 min). On a failed refresh the cached keys stay in use.
	MaxAge time.Duration
	// MinInterval between fetches triggered by an unknown kid (default 30 s),
	// so forged kids cannot hammer the issuer.
	MinInterval time.Duration
}

// RemoteKeys verifies with the issuer's JWKS, fetched on first use and
// refreshed when stale or when a token names a new key. It fails closed:
// with nothing cached and the issuer unreachable, verification returns
// ErrKeysUnavailable.
type RemoteKeys struct {
	o         RemoteOptions
	now       func() time.Time
	mu        sync.Mutex
	keys      map[string]ed25519.PublicKey
	fetchedAt time.Time
	lastTry   time.Time
}

// NewRemoteKeys builds a JWKS-backed verify-only key set.
func NewRemoteKeys(o RemoteOptions) (*RemoteKeys, error) {
	if o.URL == "" {
		return nil, errors.New("jwt: JWKS URL is required")
	}
	if o.Client == nil {
		o.Client = &http.Client{Timeout: 5 * time.Second}
	}
	if o.MaxAge <= 0 {
		o.MaxAge = 10 * time.Minute
	}
	if o.MinInterval <= 0 {
		o.MinInterval = 30 * time.Second
	}
	return &RemoteKeys{o: o, now: time.Now}, nil
}

func (r *RemoteKeys) signer() (string, gojwt.SigningMethod, any, bool) { return "", nil, nil, false }

func (r *RemoteKeys) algorithms() []string { return []string{gojwt.SigningMethodEdDSA.Alg()} }

func (r *RemoteKeys) verifyKey(ctx context.Context, alg, kid string) (any, error) {
	if alg != gojwt.SigningMethodEdDSA.Alg() {
		return nil, ErrUnknownKey
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	k, known := r.keys[kid]
	if known && now.Sub(r.fetchedAt) < r.o.MaxAge {
		return k, nil
	}
	// Fetch when stale or when the kid is new, at most once per MinInterval
	// whatever happens: an unreachable issuer or forged kids must not turn
	// every request into a blocking fetch.
	if r.lastTry.IsZero() || now.Sub(r.lastTry) >= r.o.MinInterval {
		r.lastTry = now
		if keys, err := r.fetch(ctx); err == nil {
			r.keys, r.fetchedAt = keys, now
		} else if r.keys == nil {
			return nil, fmt.Errorf("%w: %v", ErrKeysUnavailable, err)
		}
	}
	if k, ok := r.keys[kid]; ok {
		return k, nil // possibly stale: better than failing while the issuer is down
	}
	if r.keys == nil {
		return nil, ErrKeysUnavailable
	}
	return nil, ErrUnknownKey
}

func (r *RemoteKeys) fetch(ctx context.Context) (map[string]ed25519.PublicKey, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.o.URL, nil)
	if err != nil {
		return nil, err
	}
	for k, vs := range r.o.Header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	resp, err := r.o.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("JWKS status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	pub, err := decodeJWKS(body)
	if err != nil {
		return nil, err
	}
	out := map[string]ed25519.PublicKey{}
	for _, k := range pub {
		out[k.ID] = k.Key
	}
	return out, nil
}

type jwk struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Kid string `json:"kid"`
	Alg string `json:"alg,omitempty"`
	Use string `json:"use,omitempty"`
}

func encodeJWKS(keys []PublicKey) []byte {
	set := struct {
		Keys []jwk `json:"keys"`
	}{Keys: []jwk{}}
	for _, k := range keys {
		set.Keys = append(set.Keys, jwk{Kty: "OKP", Crv: "Ed25519", X: base64.RawURLEncoding.EncodeToString(k.Key), Kid: k.ID, Alg: "EdDSA", Use: "sig"})
	}
	b, _ := json.Marshal(set)
	return b
}

func decodeJWKS(b []byte) ([]PublicKey, error) {
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.Unmarshal(b, &set); err != nil {
		return nil, fmt.Errorf("JWKS: %w", err)
	}
	var out []PublicKey
	for _, k := range set.Keys {
		if k.Kty != "OKP" || k.Crv != "Ed25519" || (k.Use != "" && k.Use != "sig") {
			continue // other key types are not ours to use
		}
		x, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil || len(x) != ed25519.PublicKeySize || validKID(k.Kid) != nil {
			return nil, errors.New("JWKS: malformed Ed25519 key")
		}
		out = append(out, PublicKey{ID: k.Kid, Key: ed25519.PublicKey(x)})
	}
	if len(out) == 0 {
		return nil, errors.New("JWKS: no Ed25519 keys")
	}
	return out, nil
}

func splitItems(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parseItem(item string) (string, []byte, error) {
	id, enc, ok := strings.Cut(item, ":")
	if !ok {
		return "", nil, errors.New("jwt: key items look like kid:base64")
	}
	if err := validKID(id); err != nil {
		return "", nil, err
	}
	b, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return "", nil, fmt.Errorf("jwt: key %s is not valid base64", id)
	}
	return id, b, nil
}

func validKID(id string) error {
	if id == "" || len(id) > 64 {
		return errors.New("jwt: key id must be 1-64 characters")
	}
	for _, c := range id {
		if !(c == '-' || c == '_' || c == '.' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return fmt.Errorf("jwt: key id %q may contain only letters, digits and - _ .", id)
		}
	}
	return nil
}
