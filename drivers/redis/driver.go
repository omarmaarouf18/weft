// Package redis is the Redis driver for weft services. One connection
// provides every capability of the kit:
//
//   - bus.Bus on Redis Streams consumer groups (durable, at least once)
//   - kv.Store on strings with expiry
//   - pubsub.PubSub on Redis Pub/Sub
//   - ratelimit.Store with atomic Lua scripts
//
// Use it as a service driver:
//
//	service.Main("orders", setup, service.With(redis.New(redis.Required())))
//
// or build a capability over an existing client (NewBus, NewKV, NewPubSub,
// NewLimits).
//
// Environment: REDIS_URI, or Sentinel with REDIS_SENTINEL_ADDRS
// (comma-separated), REDIS_SENTINEL_MASTER_NAME (default "mymaster"),
// REDIS_PASSWORD (falls back to the URI password) and
// REDIS_SENTINEL_PASSWORD.
package redis

import (
	"context"
	"errors"
	"log/slog"

	"github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/service"
	goredis "github.com/redis/go-redis/v9"
)

// Capability names what the driver provides (Provide).
type Capability string

// The capabilities this driver can provide.
const (
	CapBus    Capability = "bus"
	CapKV     Capability = "kv"
	CapPubSub Capability = "pubsub"
	CapLimits Capability = "ratelimit"
)

// Driver connects a service to Redis. Build it with New.
type Driver struct {
	required bool
	provide  map[Capability]bool
	client   *goredis.Client // injected with WithClient; not closed by the driver
	conn     ConnectOptions
	rdb      *goredis.Client
}

// Option configures New.
type Option func(*Driver)

// Required makes Redis mandatory outside dev: a missing REDIS_URI (and no
// Sentinel) is a configuration error. Without it an unconfigured driver
// does nothing.
func Required() Option { return func(d *Driver) { d.required = true } }

// Provide limits the capabilities the driver offers (default: all), for a
// service that takes some of them from another driver, for example its
// events from a broker and its rate limits from Redis.
func Provide(caps ...Capability) Option {
	return func(d *Driver) {
		d.provide = map[Capability]bool{}
		for _, c := range caps {
			d.provide[c] = true
		}
	}
}

// WithClient uses an existing client instead of connecting from the
// environment (tests, or a client shared with other code). The caller
// keeps ownership: the driver does not close it.
func WithClient(c *goredis.Client) Option { return func(d *Driver) { d.client = c } }

// New returns a Redis driver.
func New(opts ...Option) *Driver {
	d := &Driver{provide: map[Capability]bool{CapBus: true, CapKV: true, CapPubSub: true, CapLimits: true}}
	for _, o := range opts {
		o(d)
	}
	return d
}

// Name implements service.Driver.
func (d *Driver) Name() string { return "redis" }

// Configure implements service.Driver.
func (d *Driver) Configure(env *config.Env, cfg service.Config) {
	d.conn = ConnectOptions{
		URI:              env.String("REDIS_URI", ""),
		SentinelAddrs:    splitList(env.String("REDIS_SENTINEL_ADDRS", "")),
		SentinelMaster:   env.String("REDIS_SENTINEL_MASTER_NAME", ""),
		Password:         env.String("REDIS_PASSWORD", ""),
		SentinelPassword: env.String("REDIS_SENTINEL_PASSWORD", ""),
	}
	if d.required && !cfg.Dev && d.client == nil && !d.configured() {
		env.Check(errors.New("config: REDIS_URI is required outside dev"))
	}
}

func (d *Driver) configured() bool { return d.conn.URI != "" || len(d.conn.SentinelAddrs) > 0 }

// Open implements service.Driver.
func (d *Driver) Open(ctx context.Context, s *service.Service) error {
	switch {
	case d.client != nil:
		d.rdb = d.client
	case d.configured():
		rdb, err := Connect(ctx, d.conn)
		if err != nil {
			return err
		}
		d.rdb = rdb
		s.OnShutdown(func(context.Context) error { return rdb.Close() })
	default:
		s.Log.Info("redis: not configured (REDIS_URI unset); driver idle")
		return nil
	}
	rdb := d.rdb
	s.Health.Add("redis", func(ctx context.Context) error { return rdb.Ping(ctx).Err() })
	var caps service.Capabilities
	if d.provide[CapBus] {
		caps.Bus = NewBus(rdb, BusOptions{Logger: s.Log})
	}
	if d.provide[CapKV] {
		caps.KV = NewKV(rdb, "")
	}
	if d.provide[CapPubSub] {
		caps.PubSub = NewPubSub(rdb)
	}
	if d.provide[CapLimits] {
		caps.Limits = NewLimits(rdb)
	}
	if err := s.Provide(d.Name(), caps); err != nil {
		return err
	}
	s.Log.Info("redis connected", slog.Any("provides", d.provided()))
	return nil
}

// Provides implements service.Provider: the capabilities Open will offer,
// known after Configure. None when Redis is not configured (the driver then
// stays idle).
func (d *Driver) Provides() []string {
	if d.client == nil && !d.configured() {
		return nil
	}
	return d.provided()
}

func (d *Driver) provided() []string {
	var out []string
	for _, c := range []Capability{CapBus, CapKV, CapPubSub, CapLimits} {
		if d.provide[c] {
			out = append(out, string(c))
		}
	}
	return out
}

// Client is the connected client, for commands the capabilities do not
// cover. It is nil before the service starts and when Redis is not
// configured.
func (d *Driver) Client() *goredis.Client { return d.rdb }
