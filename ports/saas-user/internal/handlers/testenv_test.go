package handlers

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"strconv"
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
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/config"
	storage "github.com/omarmaarouf18/weft/ports/saas-user/internal/docstorage"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/store"
)

// testPeer is the certificate name every test service uses; the test
// UserService lists it as an internal caller and a reviewer relay.
const testPeer = "test-peer"

var (
	keysOnce   sync.Once
	sharedKey  jwt.SigningKey
	sharedKeys *jwt.SigningKeys
	signerOnce sync.Once
	signer     *jwt.Manager
)

func testKeys() *jwt.SigningKeys {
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

// testGenerateToken signs a 24 hour access token with the shared test key,
// as the original's jwtutil.GenerateToken did.
func testGenerateToken(userID, role, tenantID, email string, amr ...[]string) (string, error) {
	signerOnce.Do(func() {
		m, err := jwt.New(jwt.Options{Keys: testKeys(), AccessTTL: 24 * time.Hour, Dev: true})
		if err != nil {
			panic(err)
		}
		signer = m
	})
	var methods []string
	if len(amr) > 0 {
		methods = amr[0]
	}
	return signer.Issue(jwt.Subject{UserID: userID, Role: role, TenantID: tenantID, Email: email, AMR: methods})
}

// signClaims signs claims as they are (expired tokens and the like).
func signClaims(t testing.TB, c jwt.Claims) string {
	t.Helper()
	testKeys()
	tok := gojwt.NewWithClaims(gojwt.SigningMethodEdDSA, c)
	tok.Header["kid"] = sharedKey.ID
	out, err := tok.SignedString(sharedKey.Private)
	if err != nil {
		t.Fatalf("sign claims: %v", err)
	}
	return out
}

// jwtInit is what tests called to configure the original's package-level
// token secret; tokens here are signed with the shared test key.
func jwtInit(string) {}

// setPeer makes r look like a request from the service name, as the server
// would after verifying its certificate.
func setPeerName(r *http.Request, name string) {
	leaf := &x509.Certificate{DNSNames: []string{name}}
	r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{leaf}}}
}

// setPeer marks r as coming from the test service testPeer (the original
// tests sent X-Internal-Token).
func setPeer(r *http.Request) { setPeerName(r, testPeer) }

// fakeRedis stands in for the Redis (miniredis) the original tests used: the
// kit's in-memory key-value and limiter stores.
type fakeRedis struct {
	KV     *faultKV
	Limits *flushLimits
}

func newFakeRedis() *fakeRedis {
	return &fakeRedis{KV: newFaultKV(nil), Limits: &flushLimits{Store: ratelimit.NewMemoryStore(ratelimit.MemoryStoreOptions{})}}
}

// FlushAll forgets every key and every limiter counter (miniredis FlushAll).
func (f *fakeRedis) FlushAll(context.Context) {
	f.KV.flush()
	f.Limits.flush()
}

// flushLimits is a ratelimit.Store that can be emptied.
type flushLimits struct {
	mu sync.Mutex
	ratelimit.Store
	seen map[string]int
}

// note records that the limiter was asked about k.
func (l *flushLimits) note(k string) {
	l.mu.Lock()
	if l.seen == nil {
		l.seen = map[string]int{}
	}
	l.seen[k]++
	l.mu.Unlock()
}

// calls is how many times the limiter was consulted for keys with prefix.
func (l *flushLimits) calls(prefix string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for k, c := range l.seen {
		if strings.HasPrefix(k, prefix) {
			n += c
		}
	}
	return n
}

func (l *flushLimits) cur() ratelimit.Store {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.Store
}

func (l *flushLimits) flush() {
	l.mu.Lock()
	l.Store = ratelimit.NewMemoryStore(ratelimit.MemoryStoreOptions{})
	l.mu.Unlock()
}

func (l *flushLimits) Allow(ctx context.Context, k string, p ratelimit.Policy) (ratelimit.Result, error) {
	l.note(k)
	return l.cur().Allow(ctx, k, p)
}
func (l *flushLimits) Record(ctx context.Context, k string, p ratelimit.Policy) (ratelimit.Result, error) {
	l.note(k)
	return l.cur().Record(ctx, k, p)
}
func (l *flushLimits) Locked(ctx context.Context, k string) (time.Duration, error) {
	return l.cur().Locked(ctx, k)
}
func (l *flushLimits) Reset(ctx context.Context, k string) error { return l.cur().Reset(ctx, k) }

// Exists reports whether a key was written to the key-value store or asked
// of the limiter.
func (f *fakeRedis) Exists(key string) bool {
	if _, ok, _ := f.KV.inner().Get(context.Background(), key); ok {
		return true
	}
	return f.Limits.calls(key) > 0
}

// TTL is the lifetime the key was last stored with (0 when absent).
func (f *fakeRedis) TTL(key string) time.Duration {
	if _, ok, _ := f.KV.inner().Get(context.Background(), key); !ok {
		return 0
	}
	f.KV.mu.Lock()
	defer f.KV.mu.Unlock()
	return f.KV.ttls[key]
}

// Close exists for the tests' defer statements.
func (f *fakeRedis) Close() {}

// Addr is the placeholder of a miniredis address.
func (f *fakeRedis) Addr() string { return "fake" }

// legacyNew builds a UserService the way the original NewUserService(s, cfg,
// rdb) did: a nil rdb means no stores (limiters and idempotency are off).
func legacyNew(s *store.MongoDB, cfg *config.Config, rdb *fakeRedis, stor ...storage.Storage) *UserService {
	if cfg == nil {
		cfg = &config.Config{}
	}
	d := Deps{
		Store: s, Config: cfg,
		GatewayIdentity: "api-gateway", InternalCallers: []string{testPeer, CallerAuth, CallerChat, CallerNotification, CallerConsole}, ReviewerCallers: []string{testPeer},
	}
	if rdb != nil {
		d.KV, d.Limits = rdb.KV, rdb.Limits
	} else {
		// No Redis in the original meant no limiting; give the limiters a
		// store of their own so they pass.
		d.Limits = ratelimit.NewMemoryStore(ratelimit.MemoryStoreOptions{})
	}
	m, err := jwt.New(jwt.Options{Keys: testKeys(), Store: kvOrNil(rdb), AccessTTL: 24 * time.Hour, Dev: true})
	if err != nil {
		panic(err)
	}
	d.Tokens = m
	d.Auth = peerOrNil("auth-service", cfg.AuthServiceURL)
	d.Chat = peerOrNil("chat-service", cfg.ChatServiceURL)
	d.Notification = peerOrNil("notification-service", cfg.NotificationServiceURL)
	if len(stor) > 0 {
		d.Storage = stor[0]
	}
	return NewUserService(d)
}

func kvOrNil(r *fakeRedis) kv.Store {
	if r == nil {
		return nil
	}
	return r.KV
}

func peerOrNil(name, url string) *svcclient.Client {
	if url == "" {
		return nil
	}
	c, err := svcclient.New(svcclient.Options{Name: name, BaseURL: url})
	if err != nil {
		panic(err)
	}
	return c
}

// captureAudit collects the security events a UserService emits.
type captureAudit struct {
	mu  sync.Mutex
	buf []byte
}

func (c *captureAudit) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.buf = append(c.buf, p...)
	return len(p), nil
}

func (c *captureAudit) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return string(c.buf)
}

// withAudit makes u emit its security events into the returned capture.
func withAudit(u *UserService) *captureAudit {
	c := &captureAudit{}
	u.audit = httpx.NewAuditor("user-service", httpx.WithAuditOutput(c))
	return c
}

var _ = httptest.NewRecorder
var _ = context.Background

// faultKV is a memory kv.Store whose operations can be made to fail.
type faultKV struct {
	kv.Store
	mu   sync.Mutex
	fail func(op, key string) error
	ttls map[string]time.Duration
}

func newFaultKV(now func() time.Time) *faultKV {
	return &faultKV{Store: kv.NewMemory(kv.MemoryOptions{Now: now})}
}

func (f *faultKV) flush() {
	f.mu.Lock()
	f.Store = kv.NewMemory(kv.MemoryOptions{})
	f.mu.Unlock()
}

func (f *faultKV) inner() kv.Store {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Store
}

// FailWhen makes every operation for which fn returns an error fail with it.
func (f *faultKV) FailWhen(fn func(op, key string) error) {
	f.mu.Lock()
	f.fail = fn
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
	return f.inner().Get(ctx, key)
}

func (f *faultKV) Set(ctx context.Context, key string, v []byte, ttl time.Duration) error {
	if err := f.check("set", key); err != nil {
		return err
	}
	f.mu.Lock()
	if f.ttls == nil {
		f.ttls = map[string]time.Duration{}
	}
	f.ttls[key] = ttl
	f.mu.Unlock()
	return f.inner().Set(ctx, key, v, ttl)
}

func (f *faultKV) Delete(ctx context.Context, key string) error {
	if err := f.check("delete", key); err != nil {
		return err
	}
	return f.inner().Delete(ctx, key)
}

func (f *faultKV) Take(ctx context.Context, key string) ([]byte, bool, error) {
	if err := f.check("take", key); err != nil {
		return nil, false, err
	}
	return f.inner().Take(ctx, key)
}

func (f *faultKV) Replace(ctx context.Context, key string, v []byte) (bool, error) {
	if err := f.check("replace", key); err != nil {
		return false, err
	}
	return f.inner().Replace(ctx, key, v)
}

// setTestLocationLastUpdate makes the last accepted location update of id
// (a job id) happen at t.
func (u *UserService) setTestLocationLastUpdate(id string, t time.Time) {
	if u.kv == nil || u.limits == nil {
		// The original kept the throttle in memory when it had no Redis, so a
		// test that touches it expects it to be active.
		f := newFakeRedis()
		u.kv, u.limits = f.KV, f.Limits
	}
	_ = u.kv.Set(context.Background(), "loc:lastupdate:"+id, []byte(strconv.FormatInt(t.UnixNano()/int64(time.Millisecond), 10)), locationLastTTL)
}

// testJWT reads claims the way the original's package function did.
type testJWTVerifier struct{}

var testJWT testJWTVerifier

func (testJWTVerifier) ValidateToken(tok string) (*jwt.Claims, error) {
	m, err := jwt.New(jwt.Options{Keys: testKeys(), Dev: true})
	if err != nil {
		return nil, err
	}
	return m.Verify(context.Background(), tok)
}

// testManager is a token manager that accepts tokens signed by the shared test
// key.
func testManager() *jwt.Manager {
	m, err := jwt.New(jwt.Options{Keys: testKeys(), AccessTTL: 24 * time.Hour, Dev: true})
	if err != nil {
		panic(err)
	}
	return m
}
