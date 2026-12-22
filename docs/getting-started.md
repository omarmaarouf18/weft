# Getting started

You need Go (the version in `tools/versions.env`) and, to run the whole stack, Docker with Compose.

## 1. Generate a service

### In your own project

Install the CLI at a release (no clone needed) and generate a service in an empty directory:

```sh
go install github.com/omarmaarouf18/weft/tools/weft@vX.Y.Z
weft version                                   # this weft and the kit version it generates against
weft new service billing --module example.com/acme/billing
cd billing && go mod tidy && go test ./...
```

This creates `billing/` as a module of its own: `go.mod` requires kit, `drivers/mongo` and
`drivers/redis` at the same release (vX.Y.Z), with no `replace` directive, plus `main.go` and
`main_test.go`. `--module` sets the module path (default: the service name); `--weft-version vA.B.C`
requires another release than the one weft was built from. A weft built from source
(`go run`, `go build`) does not know a release, so it needs `--weft-version`.

### Inside this repository

From the repository root:

```sh
go run ./tools/weft new service billing
```

This creates `services/billing` with routes, a store, events in both directions and a passing test,
adds the service to `deploy/docker-compose.yml`, and routes `/billing/` through the gateway.

```sh
go test ./services/billing/...
```

## 2. Read what was generated

```go
func main() {
    db := mongo.New(mongo.Required())
    service.Main("billing", func(s *service.Service) error { return setup(s, db.Database()) },
        service.BehindGateway(), service.With(redis.New(redis.Required()), db))
}
```

* `main` is the only place that names infrastructure. The drivers (`redis`, `mongo`) connect at
  start-up; `Required()` makes their settings mandatory outside dev.
* `setup` registers routes and consumers. It receives the database handle (nil when MongoDB is not
  configured in dev) and uses the service's capabilities: `s.Bus` for events, `s.KV` for token
  revocation, `s.PubSub` for revocation notices.
* The store is an interface with a MongoDB implementation and an in-memory twin. Keep queries there.

The service is yours from now on: rename, extend, delete.

## 3. Run it on its own

In dev nothing external is needed: missing capabilities fall back to in-process implementations and
the store falls back to memory. The service verifies end-user tokens, so it needs the issuer's
public key: generate a key pair once (`weft keys`) and give it the public half.

```sh
go run ./tools/weft keys > dev-keys.env     # JWT_SIGNING_KEYS (secret) and JWT_PUBLIC_KEYS
export $(grep '^JWT_PUBLIC_KEYS=' dev-keys.env)
APP_ENV=local PORT=8081 go run ./services/billing
curl localhost:8081/healthz
```

In the full stack (step 6) services fetch the keys from the auth service instead (`JWT_JWKS_URL`).

Point it at real infrastructure by setting the drivers' variables (`REDIS_URI`, `MONGO_URI`; see
[Configuration](configuration.md)).

## 4. Use the building blocks

```go
// Publish an event (durable, at least once to every consumer group).
s.Publish(ctx, "invoices.paid", InvoicePaid{ID: id}, bus.WithKey(id))

// Consume one; every instance of this service shares the work. Handlers must be idempotent.
bus.SubscribeJSON(s.Context(), s.Bus, "orders.created", s.Name,
    func(ctx context.Context, ev OrderCreated, m bus.Message) error { return bill(ctx, ev) })

// Call another service over mutual TLS (reads PAYMENTS_URL).
payments, err := s.Client("payments")

// A route only the billing and orders services may call (identified by their certificates).
s.Handle("POST /internal/invoices", s.ServicesOnly("billing", "orders")(createInvoice))

// Limit an endpoint per client IP, shared by every instance.
limiter := ratelimit.NewRateLimiter(s.Limits, 30, time.Minute, "billing:ip")

// Push to connected users on any instance.
hub := ws.NewHub(ws.Options{PubSub: s.PubSub, AllowedOrigins: origins})
```

## 5. Test it

Build the service with `APP_ENV=test` and serve its handler; the in-process capabilities make tests
fast and hermetic. `testutil.NewTokens` is a throwaway token issuer:

```go
tk := testutil.NewTokens(t)
env := map[string]string{"APP_ENV": "test", "JWT_PUBLIC_KEYS": tk.PublicKeys}
s, err := service.New("billing", service.WithGetenv(func(k string) string { return env[k] }),
    service.WithRegistry(obs.NewRegistry()))
// ...
if err := setup(s, nil); err != nil { t.Fatal(err) }
srv := httptest.NewServer(s.Handler())
alice := tk.Token(t, "alice") // Authorization: Bearer <alice>
```

`testutil` also has the fakes handler tests keep rewriting: `NewFaultKV` (an in-memory `kv.Store`
that fails on demand per operation and key, with `Flush`), `NewLimits` (a `ratelimit.Store` with
`Flush`), `tk.IssueClaims(t, c)` to sign claims as given (an expired token, a wrong role), and
`r.TLS = testutil.PeerState("auth-service")` to send a request as another service.

Test your MongoDB store against a real server when `TEST_MONGO_URI` is set (CI provides one), and the
in-memory twin always, with the same assertions.

## 6. Run the whole stack

```sh
cp deploy/.env.example deploy/.env
docker compose -f deploy/docker-compose.yml --env-file deploy/.env up --build
bash scripts/smoke.sh   # signs in through the gateway end to end (needs Go for the WebSocket check)
```

To try the production transport locally, `make up-mtls` starts the same stack with mutual TLS between
the services (throwaway certificates), and `MTLS=1 bash scripts/smoke.sh https://localhost:8080` checks
who may call which listener.

## 7. Go to production

Set `APP_ENV=production` (or leave it unset), provide the mTLS files and real secrets, configure every
`Required` driver, and walk the [production checklist](OPERATIONS.md#production-checklist). A
misconfigured service refuses to start and lists every problem.

## 8. Move an existing service onto weft

An existing Go service keeps its handlers, its database client and its tests. What changes is `main`: weft
takes over configuration, logging, probes, metrics, TLS and shutdown. This is a whole service on PostgreSQL,
which weft has no driver for and does not need one:

```go
func main() {
	service.Main("links", setup,
		service.PublicListener(), // clients reach it directly, or through a proxy that ends TLS
		service.WithoutBus())     // it neither publishes nor consumes events
}

func setup(s *service.Service) error {
	dsn := s.Env.Required("DATABASE_URL")
	if err := s.Env.Err(); err != nil {
		return err
	}
	db, err := pgxpool.New(s.Context(), dsn)
	if err != nil {
		return err
	}
	s.Health.Add("postgres", db.Ping) // part of /readyz
	s.OnShutdown(func(context.Context) error { db.Close(); return nil }) // after requests have finished

	s.HandleFunc("GET /links/{id}", getLink(db)) // your handlers, unchanged
	return nil
}
```

Choose the options by who calls the service:

| Callers | Options | Listener outside dev |
|---|---|---|
| Browsers and apps, directly or through your own proxy | `service.PublicListener()` | plain HTTP, or TLS with `PUBLIC_TLS_*`; probes and metrics on `ADMIN_PORT` |
| The weft gateway | `service.BehindGateway()` | mutual TLS, public routes only from the gateway |
| Other services | neither; guard routes with `s.ServicesOnly(...)` | mutual TLS |

An existing `http.Handler` (another router, for example) is mounted whole with `s.Handle("/", handler)`; its
requests then share one route label in the metrics.

**Certificates.** Outside dev every service needs one from an internal CA, a `PublicListener` too: weft uses
it for `ADMIN_PORT` and for calls to other services, and does not start without it. Most teams have a tool for
this; to try it, with openssl:

```sh
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 365 \
  -keyout ca.key -out ca.crt -subj "/CN=internal-ca"
openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout links.key -out links.csr -subj "/CN=links"
printf 'subjectAltName=DNS:links\nextendedKeyUsage=serverAuth,clientAuth\n' > links.ext   # the service's name
openssl x509 -req -in links.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 90 -extfile links.ext -out links.crt
```

Keep `ca.key` off the servers. Then check the settings, start, and look at both listeners:

```sh
export TLS_CERT_PATH=links.crt TLS_KEY_PATH=links.key TLS_CA_PATH=ca.crt DATABASE_URL=...
./links -check-env        # every problem at once, no connection made
./links &
curl localhost:8080/healthz
curl --cacert ca.crt --cert links.crt --key links.key --resolve links:9100:127.0.0.1 https://links:9100/readyz
```

To measure the service before and after the move, use `weft trial` ([Outside trial](OUTSIDE_TRIAL.md)).

## Using weft from another repository

The kit and each driver are Go modules:

```sh
go get github.com/omarmaarouf18/weft/kit@<version>
go get github.com/omarmaarouf18/weft/drivers/redis@<version>   # only the drivers you use
```

Releases tag them together (`kit/vX.Y.Z`, `drivers/<name>/vX.Y.Z`).
