package handlers

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/kv"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
	"github.com/omarmaarouf18/weft/kit/svcclient"
	"github.com/omarmaarouf18/weft/kit/testutil"
	storage "github.com/omarmaarouf18/weft/ports/saas-auth/internal/docstorage"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/otp"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/store"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/storetest"
)

// testPeer is the certificate name every test service uses; the test Auth
// lists it as an internal caller and a reviewer relay.
const testPeer = "test-peer"

// testDocSecret signs the document URLs of test storages.
const testDocSecret = "doc-signing-secret-key-32bytes-long-test"

// testCfg are the settings tests used to pass to the original NewAuth.
type testCfg struct {
	AppEnv, GatewaySecret, InternalServiceToken, JWTSecret, DocumentSigningSecret string
}

var (
	keysOnce    sync.Once
	sharedKey   jwt.SigningKey
	sharedKeys  *jwt.SigningKeys
	signerOnce  sync.Once
	sharedToken *jwt.Manager
)

func testKeys(testing.TB) *jwt.SigningKeys {
	keysOnce.Do(func() {
		k, err := jwt.GenerateSigningKey("test")
		if err != nil {
			panic(err)
		}
		sharedKey = k
		sharedKeys, _ = jwt.NewSigningKeys(k)
	})
	return sharedKeys
}

// signClaims signs claims as they are with the shared test key (the tokens
// Issue never makes: already expired, issued in the past, ...).
func signClaims(t testing.TB, c jwt.Claims) string {
	t.Helper()
	testKeys(t)
	tok := gojwt.NewWithClaims(gojwt.SigningMethodEdDSA, c)
	tok.Header["kid"] = sharedKey.ID
	out, err := tok.SignedString(sharedKey.Private)
	if err != nil {
		t.Fatalf("sign claims: %v", err)
	}
	return out
}

// newManager builds the Manager of a test Auth: the shared test keys and its
// own revocation store.
func newManager(t testing.TB, st kv.Store) *jwt.Manager {
	t.Helper()
	m, err := jwt.New(jwt.Options{Keys: testKeys(t), Store: st, AccessTTL: 24 * time.Hour, Dev: true})
	if err != nil {
		t.Fatalf("jwt manager: %v", err)
	}
	return m
}

// testToken signs a token the way the original's GenerateToken did: 24 hours,
// with the shared test keys and no revocation store.
func testToken(userID, role, tenantID, email string, amr ...[]string) (string, error) {
	signerOnce.Do(func() {
		m, err := jwt.New(jwt.Options{Keys: testKeys(nil), AccessTTL: 24 * time.Hour, Dev: true})
		if err != nil {
			panic(err)
		}
		sharedToken = m
	})
	var methods []string
	if len(amr) > 0 {
		methods = amr[0]
	}
	return sharedToken.Issue(jwt.Subject{UserID: userID, Role: role, TenantID: tenantID, Email: email, AMR: methods})
}

// setPeer makes r look like a request from the service testPeer, as the
// server would after verifying its certificate.
func setPeer(r *http.Request, name string) { setPeerName(r, name) }

func setPeerName(r *http.Request, name string) {
	leaf := &x509.Certificate{DNSNames: []string{name}}
	r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{leaf}}}
}

// captureAudit collects the security events an Auth emits (the auditor writes
// each one as a JSON line before Emit returns).
type captureAudit struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *captureAudit) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

// events returns the events emitted so far.
func (c *captureAudit) events() []httpx.SecurityEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []httpx.SecurityEvent
	for _, line := range strings.Split(strings.TrimSpace(c.buf.String()), "\n") {
		if line == "" {
			continue
		}
		var ev httpx.SecurityEvent
		if err := json.Unmarshal([]byte(line), &ev); err == nil {
			out = append(out, ev)
		}
	}
	return out
}

func (c *captureAudit) types() []string {
	var out []string
	for _, e := range c.events() {
		out = append(out, e.EventType)
	}
	return out
}

// testEnv is a test Auth with its backends.
type testEnv struct {
	Clock  *fakeClock
	A      *Auth
	Store  *store.MongoDB
	KV     *faultKV
	Limits *ratelimit.MemoryStore
	Audit  *captureAudit
}

// fakeClock is the clock of the memory stores of a test Auth.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Now()} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// Advance moves the clock of the revocation and rate-limit stores forward.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type mockOTPDispatcher struct{}

func (m *mockOTPDispatcher) Dispatch(email, code string) error { return nil }
func (m *mockOTPDispatcher) Name() string                      { return "mock-otp-dispatcher" }

var _ otp.OTPDispatcher = (*mockOTPDispatcher)(nil)

// newEnv builds an Auth on a fresh MongoDB database (the test skips without
// TEST_MONGO_URI), memory revocation and rate-limit stores, and a mock
// dispatcher. mutate may adjust the Config before NewAuth.
func newEnv(t testing.TB, mutate ...func(*Config)) *testEnv {
	t.Helper()
	s := storetest.Open(t)
	return newEnvWith(t, s, mutate...)
}

func newEnvWith(t testing.TB, s *store.MongoDB, mutate ...func(*Config)) *testEnv {
	t.Helper()
	clock := newFakeClock()
	ev := &testEnv{Clock: clock, Store: s, KV: newFaultKV(clock.Now), Limits: ratelimit.NewMemoryStore(ratelimit.MemoryStoreOptions{Now: clock.Now}), Audit: &captureAudit{}}
	docs, err := storage.NewLocalStorage(t.TempDir(), "/api/v1", "doc-signing-secret-key-32bytes-long-test", "", "test")
	if err != nil {
		t.Fatalf("storage: %v", err)
	}
	cfg := Config{
		Store: s, Dispatcher: &mockOTPDispatcher{}, Storage: docs, Tokens: newManager(t, ev.KV), Limits: ev.Limits,
		Audit: httpx.NewAuditor("auth-service", httpx.WithAuditOutput(ev.Audit)), Local: true,
		GatewayIdentity: "api-gateway", InternalCallers: []string{testPeer}, ReviewerCallers: []string{testPeer},
	}
	for _, m := range mutate {
		m(&cfg)
	}
	ev.A = NewAuth(cfg)
	legacyMu.Lock()
	legacyEnvs[ev.A] = ev
	legacyMu.Unlock()
	return ev
}

// faultKV is a memory kv.Store whose operations can be made to fail.
type faultKV struct {
	kv.Store
	mu   sync.Mutex
	fail func(op, key string) error
	// afterSet runs after every successful Set.
	afterSet func(key string)
}

func newFaultKV(now func() time.Time) *faultKV {
	return &faultKV{Store: kv.NewMemory(kv.MemoryOptions{Now: now})}
}

// FailWhen makes every operation for which f returns an error fail with it.
func (f *faultKV) FailWhen(fn func(op, key string) error) {
	f.mu.Lock()
	f.fail = fn
	f.mu.Unlock()
}

// AfterSet runs fn after every successful Set.
func (f *faultKV) AfterSet(fn func(key string)) {
	f.mu.Lock()
	f.afterSet = fn
	f.mu.Unlock()
}

func (f *faultKV) check(op, key string) error {
	f.mu.Lock()
	fn := f.fail
	f.mu.Unlock()
	if fn == nil {
		return nil
	}
	return fn(op, key)
}

func (f *faultKV) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if err := f.check("get", key); err != nil {
		return nil, false, err
	}
	return f.Store.Get(ctx, key)
}

func (f *faultKV) Set(ctx context.Context, key string, v []byte, ttl time.Duration) error {
	if err := f.check("set", key); err != nil {
		return err
	}
	if err := f.Store.Set(ctx, key, v, ttl); err != nil {
		return err
	}
	f.mu.Lock()
	fn := f.afterSet
	f.mu.Unlock()
	if fn != nil {
		fn(key)
	}
	return nil
}

func (f *faultKV) Delete(ctx context.Context, key string) error {
	if err := f.check("delete", key); err != nil {
		return err
	}
	return f.Store.Delete(ctx, key)
}

func (f *faultKV) Take(ctx context.Context, key string) ([]byte, bool, error) {
	if err := f.check("take", key); err != nil {
		return nil, false, err
	}
	return f.Store.Take(ctx, key)
}

func (f *faultKV) Replace(ctx context.Context, key string, v []byte) (bool, error) {
	if err := f.check("replace", key); err != nil {
		return false, err
	}
	return f.Store.Replace(ctx, key, v)
}

var (
	legacyMu   sync.Mutex
	legacyEnvs = map[*Auth]*testEnv{}
)

// legacyNewAuth is the original NewAuth(store, dispatcher, cfg, redis, docs)
// of the tests: an Auth over memory revocation and rate-limit stores.
func legacyNewAuth(t testing.TB, s *store.MongoDB, d otp.OTPDispatcher, docs storage.Storage) *Auth {
	t.Helper()
	clock := newFakeClock()
	ev := &testEnv{Clock: clock, Store: s, KV: newFaultKV(clock.Now), Limits: ratelimit.NewMemoryStore(ratelimit.MemoryStoreOptions{Now: clock.Now}), Audit: &captureAudit{}}
	cfg := Config{
		Store: s, Dispatcher: d, Storage: docs, Tokens: newManager(t, ev.KV), Limits: ev.Limits,
		Audit: httpx.NewAuditor("auth-service", httpx.WithAuditOutput(ev.Audit)), Local: true,
		GatewayIdentity: "api-gateway", InternalCallers: []string{testPeer}, ReviewerCallers: []string{testPeer},
	}
	ev.A = NewAuth(cfg)
	legacyMu.Lock()
	legacyEnvs[ev.A] = ev
	legacyMu.Unlock()
	return ev.A
}

// envOf returns the backends of an Auth built by legacyNewAuth.
func envOf(a *Auth) *testEnv {
	legacyMu.Lock()
	defer legacyMu.Unlock()
	return legacyEnvs[a]
}

// testValidate verifies a token with the shared test keys.
func testValidate(token string) (*jwt.Claims, error) {
	_, _ = testToken("x", "user", "", "x@example.com") // makes sure sharedToken exists
	return sharedToken.Verify(context.Background(), token)
}

// peerClient is a svcclient for a test server standing in for another service.
func peerClient(t testing.TB, name, url string) *svcclient.Client {
	t.Helper()
	c, err := svcclient.New(svcclient.Options{Name: name, BaseURL: url})
	if err != nil {
		t.Fatalf("peer client: %v", err)
	}
	return c
}

// userRevoked reports whether a token of userID issued a moment ago is
// refused as revoked by a's revocation store.
func userRevoked(t testing.TB, a *Auth, userID string) bool {
	t.Helper()
	old := time.Now().Add(-10 * time.Second)
	tok := signClaims(t, jwt.Claims{
		UserID: userID, Role: "user",
		RegisteredClaims: gojwt.RegisteredClaims{
			ExpiresAt: gojwt.NewNumericDate(time.Now().Add(time.Hour)),
			IssuedAt:  gojwt.NewNumericDate(old),
			NotBefore: gojwt.NewNumericDate(old),
			ID:        testutil.ID("jti"),
		},
	})
	_, err := a.validateToken(context.Background(), tok)
	return errors.Is(err, jwt.ErrTokenRevoked)
}
