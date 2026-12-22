package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/omarmaarouf18/weft/kit/bus"
	"github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/kv"
	"github.com/omarmaarouf18/weft/kit/pubsub"
	"github.com/omarmaarouf18/weft/kit/ratelimit"
)

// Driver connects a service to one piece of infrastructure (a database, a
// cache, a broker) and may provide some of the kit's capabilities through
// it. Drivers live in their own modules (drivers/redis, drivers/mongo, ...)
// so a service compiles only the clients it uses. See ADR 0005.
//
// The service calls Configure on every driver before connecting anything,
// then Open in the order the drivers were given to With.
type Driver interface {
	// Name identifies the driver in logs, readiness checks and errors
	// ("redis", "postgres").
	Name() string
	// Configure reads the driver's settings from env. Problems are reported
	// with env.Check, so a service shows every configuration error at once.
	// cfg carries the service name and whether it runs in dev.
	Configure(env *config.Env, cfg Config)
	// Open connects, registers readiness checks (s.Health.Add) and shutdown
	// (s.OnShutdown), and offers capabilities with s.Provide. A driver that
	// is optional and not configured returns nil without connecting.
	Open(ctx context.Context, s *Service) error
}

// Listener is an optional interface of a Driver that serves a listener of
// its own, such as drivers/grpc. Start runs in Service.Start after the HTTP
// listeners are open; a failure while serving goes to fail, which makes Run
// shut the service down. Stop runs in Service.Shutdown right after the HTTP
// listeners stop, before the bus and the other dependencies close: it drains
// in-flight calls until ctx ends.
type Listener interface {
	Start(s *Service, fail func(error)) error
	Stop(ctx context.Context)
}

// With gives the service its drivers.
//
//	service.Main("orders", setup, service.With(redis.New(redis.Required()), mongo.New()))
func With(drivers ...Driver) Option {
	return func(o *options) { o.drivers = append(o.drivers, drivers...) }
}

// Capabilities are the kit interfaces a driver can provide. Nil fields are
// not provided.
type Capabilities struct {
	Bus    bus.Bus
	KV     kv.Store
	PubSub pubsub.PubSub
	Limits ratelimit.Store
}

// Provide installs the non-nil capabilities of c, offered by driver. A
// capability already provided by another driver is an error: two drivers
// silently competing for the event bus would split a system's traffic.
func (s *Service) Provide(driver string, c Capabilities) error {
	var clash []string
	check := func(name string, offered, existing bool) {
		if offered && existing {
			clash = append(clash, fmt.Sprintf("%s (already from %s)", name, s.providers[name]))
		}
	}
	check("bus", c.Bus != nil, s.Bus != nil)
	check("kv", c.KV != nil, s.KV != nil)
	check("pubsub", c.PubSub != nil, s.PubSub != nil)
	check("ratelimit", c.Limits != nil, s.Limits != nil)
	if len(clash) > 0 {
		return fmt.Errorf("service: driver %s provides %s", driver, strings.Join(clash, ", "))
	}
	if s.providers == nil {
		s.providers = map[string]string{}
	}
	if c.Bus != nil {
		s.Bus, s.providers["bus"] = c.Bus, driver
	}
	if c.KV != nil {
		s.KV, s.providers["kv"] = c.KV, driver
	}
	if c.PubSub != nil {
		s.PubSub, s.providers["pubsub"] = c.PubSub, driver
	}
	if c.Limits != nil {
		s.Limits, s.providers["ratelimit"] = c.Limits, driver
	}
	return nil
}

// ProvidedBy names the driver that provided capability ("bus", "kv",
// "pubsub", "ratelimit"), or "" (not provided, or the core's fallback).
func (s *Service) ProvidedBy(capability string) string { return s.providers[capability] }

// Provider is an optional interface of a Driver: after Configure it lists the
// capabilities Open will provide ("bus", "kv", "pubsub", "ratelimit"). The
// service uses it to refuse, before connecting to anything and in
// -check-env, a production configuration in which no driver can provide the
// event bus. A driver that does not implement it is assumed to be able to
// provide anything, so the check then runs after Open instead.
type Provider interface {
	Provides() []string
}

// ErrNoBus is returned by every call on the bus of a service started with
// WithoutBus.
var ErrNoBus = errors.New("service: this service was started WithoutBus and has no event bus")

// errNoBusDriver is the start-up refusal of a production service no driver
// gives an event bus.
var errNoBusDriver = errors.New("service: no driver provides the event bus. Outside dev (APP_ENV=local|test) events must be durable and shared between instances, " +
	"so add a bus driver (service.With(redis.New(redis.Required()))) or, for a service that neither publishes nor subscribes, pass service.WithoutBus()")

// busMayBeProvided reports whether some driver provides the bus, or cannot
// say (it does not implement Provider).
func busMayBeProvided(drivers []Driver) bool {
	for _, d := range drivers {
		p, ok := d.(Provider)
		if !ok {
			return true
		}
		for _, c := range p.Provides() {
			if c == "bus" {
				return true
			}
		}
	}
	return false
}

// noBus is the Bus of a service started WithoutBus: nothing is published
// or consumed, and every call says so.
type noBus struct{}

func (noBus) Publish(context.Context, string, []byte, ...bus.PublishOption) (string, error) {
	return "", ErrNoBus
}

func (noBus) Subscribe(context.Context, string, string, bus.Handler, ...bus.SubscribeOption) error {
	return ErrNoBus
}

func (noBus) DeadLetters(context.Context, string, int) ([]bus.DeadLetter, error) {
	return nil, ErrNoBus
}

func (noBus) Close() error { return nil }
