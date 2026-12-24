// Package bus is asynchronous messaging between services.
//
// A topic is an append-only stream. Every consumer group gets each message
// once; inside a group, messages are spread over its instances. A handler
// error leaves the message pending, so it is redelivered (to any instance of
// the group) after the claim timeout; after MaxDeliveries attempts, or at
// once when the handler returns Permanent(err), the message is moved to the
// topic's dead-letter stream. A message whose handler is still running, or
// that waits for a free handler, is not redelivered, however short the claim
// timeout; one whose instance crashed or lost the broker is. Delivery is
// therefore at least once: handlers must be idempotent (use Message.ID or a
// business key to deduplicate).
//
// The core ships an in-process bus (dev, tests, one instance). Drivers
// provide durable ones (drivers/redis: Redis Streams). Every implementation
// passes bustest.Run, which pins the semantics above.
package bus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/omarmaarouf18/weft/kit/obs"
)

// Message is one delivered event.
type Message struct {
	ID          string
	Topic       string
	Key         string
	Data        []byte
	Headers     map[string]string
	PublishedAt time.Time
	// Attempt is 1 on first delivery and grows with each redelivery.
	Attempt int
}

// Handler processes one message. Returning nil acknowledges it.
type Handler func(ctx context.Context, m Message) error

// Bus publishes and consumes messages.
type Bus interface {
	// Publish appends data to topic and returns the message id.
	Publish(ctx context.Context, topic string, data []byte, opts ...PublishOption) (string, error)
	// Subscribe starts consuming topic as a member of group. It returns once
	// the group exists; consumption runs until ctx is cancelled or the bus
	// is closed. Either one only stops new deliveries: the context a handler
	// gets carries ctx's values but not its cancellation, so a handler that
	// is running finishes, within HandlerTimeout.
	Subscribe(ctx context.Context, topic, group string, h Handler, opts ...SubscribeOption) error
	// DeadLetters returns up to n messages from topic's dead-letter stream,
	// oldest first.
	DeadLetters(ctx context.Context, topic string, n int) ([]DeadLetter, error)
	// Close stops all consumers and waits for in-flight handlers, each
	// bounded by its HandlerTimeout. Use Drain to bound the wait.
	Close() error
}

// Drainer is an optional interface of a Bus (ADR 0009): Close with a bound.
// Memory and the Redis driver implement it. Use Drain, which falls back to
// Close for a bus without it.
type Drainer interface {
	// Drain stops all consumers and waits for in-flight handlers until ctx
	// ends. It then cancels the context of the handlers still running, gives
	// them a moment to return, and reports ctx's error. A message whose
	// handler did not succeed is redelivered later, as after any failure.
	// The bus is closed either way; calling Close as well does no harm.
	Drain(ctx context.Context) error
}

// Drain closes b and lets running handlers finish until ctx ends (see
// Drainer). A bus that does not implement Drainer is closed with Close, which
// ctx does not bound. b may be wrapped by Instrument.
func Drain(ctx context.Context, b Bus) error {
	if d, ok := Unwrap(b).(Drainer); ok {
		return d.Drain(ctx)
	}
	return b.Close()
}

// DeadLetter is a message that exhausted its deliveries.
type DeadLetter struct {
	Message
	Group  string
	Reason string
}

// PublishOption configures one Publish call.
type PublishOption func(*PublishConfig)

// PublishConfig is the decoded form of PublishOptions. Bus implementations
// read it with PublishSettings; services never need it.
type PublishConfig struct {
	Key     string            // business key (WithKey)
	Headers map[string]string // extra headers (WithHeader)
}

// PublishSettings applies opts (driver API).
func PublishSettings(opts ...PublishOption) PublishConfig {
	var c PublishConfig
	for _, fn := range opts {
		fn(&c)
	}
	return c
}

// WithKey sets a business key (for example an order id) for deduplication
// and logging.
func WithKey(k string) PublishOption { return func(o *PublishConfig) { o.Key = k } }

// WithHeader adds one header to the message.
func WithHeader(k, v string) PublishOption {
	return func(o *PublishConfig) {
		if o.Headers == nil {
			o.Headers = map[string]string{}
		}
		o.Headers[k] = v
	}
}

// SubscribeOption configures one subscription.
type SubscribeOption func(*SubscribeConfig)

// SubscribeConfig is the decoded form of SubscribeOptions, with defaults
// applied. Bus implementations read it with SubscribeSettings.
type SubscribeConfig struct {
	Concurrency    int           // parallel handlers per instance (default 1)
	MaxDeliveries  int           // attempts before dead-lettering (default 5)
	ClaimIdle      time.Duration // redelivery delay for failed or abandoned messages (default 30s)
	Block          time.Duration // longest poll for drivers that poll (default 2s)
	FromStart      bool          // a new group starts at the oldest retained message
	HandlerTimeout time.Duration // bound on one handler call (default 1m)
}

// DefaultSubscribeConfig is the configuration without options.
func DefaultSubscribeConfig() SubscribeConfig {
	return SubscribeConfig{Concurrency: 1, MaxDeliveries: 5, ClaimIdle: 30 * time.Second, Block: 2 * time.Second, HandlerTimeout: time.Minute}
}

// SubscribeSettings applies opts over the defaults (driver API).
func SubscribeSettings(opts ...SubscribeOption) SubscribeConfig {
	c := DefaultSubscribeConfig()
	for _, fn := range opts {
		fn(&c)
	}
	return c
}

// Concurrency sets how many handlers run in parallel in this instance (default
// 1, which handles messages one by one, in order). When order does not matter,
// a higher value is much faster: every message costs at least one round trip to
// the broker for its acknowledgement.
func Concurrency(n int) SubscribeOption {
	return func(o *SubscribeConfig) {
		if n > 0 {
			o.Concurrency = n
		}
	}
}

// MaxDeliveries sets how many attempts a message gets before it is
// dead-lettered (default 5).
func MaxDeliveries(n int) SubscribeOption {
	return func(o *SubscribeConfig) {
		if n > 0 {
			o.MaxDeliveries = n
		}
	}
}

// ClaimIdle sets how long a failed or abandoned message waits before it is
// redelivered (default 30s). It also bounds how long a crashed instance's
// messages stay stuck. It may be shorter than HandlerTimeout: a message whose
// handler is still running is not abandoned.
func ClaimIdle(d time.Duration) SubscribeOption {
	return func(o *SubscribeConfig) {
		if d > 0 {
			o.ClaimIdle = d
		}
	}
}

// HandlerTimeout bounds one handler call (default 1m): the handler's context
// ends then. A handler that ignores its context and runs on loses its claim
// to the message, which is then redelivered as abandoned.
func HandlerTimeout(d time.Duration) SubscribeOption {
	return func(o *SubscribeConfig) {
		if d > 0 {
			o.HandlerTimeout = d
		}
	}
}

// FromStart makes a new group start at the oldest retained message instead
// of only receiving messages published after it was created.
func FromStart() SubscribeOption { return func(o *SubscribeConfig) { o.FromStart = true } }

type permanentError struct{ err error }

func (p permanentError) Error() string { return p.err.Error() }
func (p permanentError) Unwrap() error { return p.err }

// Permanent marks a handler error as not worth retrying (malformed payload,
// unknown entity, ...): the message goes straight to the dead-letter stream.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanentError{err}
}

// IsPermanent reports whether err was wrapped with Permanent.
func IsPermanent(err error) bool {
	var p permanentError
	return errors.As(err, &p)
}

// PublishJSON marshals v and publishes it.
func PublishJSON[T any](ctx context.Context, b Bus, topic string, v T, opts ...PublishOption) (string, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("bus: marshal %s: %w", topic, err)
	}
	return b.Publish(ctx, topic, data, opts...)
}

// SubscribeJSON decodes each message into T before calling h. A payload that
// does not decode is dead-lettered without retries.
func SubscribeJSON[T any](ctx context.Context, b Bus, topic, group string, h func(context.Context, T, Message) error, opts ...SubscribeOption) error {
	return b.Subscribe(ctx, topic, group, func(ctx context.Context, m Message) error {
		var v T
		if err := json.Unmarshal(m.Data, &v); err != nil {
			return Permanent(fmt.Errorf("bus: decode %s: %w", topic, err))
		}
		return h(ctx, v, m)
	}, opts...)
}

// InjectTrace adds the trace context of ctx to message headers h so the
// consumer continues the producer's trace. Drivers call it in Publish. It
// does nothing unless a tracing driver is installed (obs.UseTracing), and
// may return a nil h.
func InjectTrace(ctx context.Context, h map[string]string) map[string]string {
	return obs.InjectTrace(ctx, h)
}

// ExtractTrace returns ctx carrying the trace context found in message
// headers h. Drivers call it before running a handler.
func ExtractTrace(ctx context.Context, h map[string]string) context.Context {
	return obs.ExtractTrace(ctx, h)
}

// ValidateName checks a topic or group name ("topic", "group" as kind):
// non-empty, letters, digits and . - _ : only. Every driver enforces the
// same rule so a name valid on one backend is valid on all.
func ValidateName(kind, s string) error {
	if s == "" {
		return fmt.Errorf("bus: %s is required", kind)
	}
	for _, c := range s {
		if !(c == '.' || c == '-' || c == '_' || c == ':' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return fmt.Errorf("bus: %s %q may contain only letters, digits and . - _ :", kind, s)
		}
	}
	return nil
}
