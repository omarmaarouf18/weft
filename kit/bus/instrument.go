package bus

import (
	"context"
	"time"

	"github.com/omarmaarouf18/weft/kit/obs"
)

// Instrument wraps b with Prometheus metrics, whatever the implementation:
//
//	bus_published_total{service,topic,result}          result: ok | error
//	bus_handled_total{service,topic,group,outcome}     outcome: ok | retry | dead_letter
//	bus_handler_duration_seconds{service,topic,group}
//
// A rising retry or dead_letter rate is the first sign of a broken
// consumer; dead letters also stay readable with DeadLetters. service.New
// instruments the service's bus; Unwrap returns the implementation.
func Instrument(b Bus, r *obs.Registry, service string) Bus {
	if _, done := b.(*instrumented); done || r == nil {
		return b
	}
	return &instrumented{
		Bus: b, service: service,
		published: r.NewCounter("bus_published_total", "Messages published, by topic and result.", "service", "topic", "result"),
		handled:   r.NewCounter("bus_handled_total", "Handler outcomes: ok, retry (will be redelivered) or dead_letter.", "service", "topic", "group", "outcome"),
		duration:  r.NewHistogram("bus_handler_duration_seconds", "Handler latency.", nil, "service", "topic", "group"),
	}
}

// Unwrap returns the implementation wrapped by Instrument, or b itself. Use
// it before asserting optional interfaces: the instrumentation wrapper only
// promises to expose Bus, not additional interfaces implemented by b. Calls
// made on the returned value bypass the instrumentation and are not counted
// in the bus_* metrics, so keep Publish and Subscribe on the wrapped bus.
func Unwrap(b Bus) Bus {
	if i, ok := b.(*instrumented); ok {
		return i.Bus
	}
	return b
}

type instrumented struct {
	Bus
	service   string
	published *obs.CounterVec
	handled   *obs.CounterVec
	duration  *obs.HistogramVec
}

func (i *instrumented) Publish(ctx context.Context, topic string, data []byte, opts ...PublishOption) (string, error) {
	id, err := i.Bus.Publish(ctx, topic, data, opts...)
	result := "ok"
	if err != nil {
		result = "error"
	}
	i.published.Inc(i.service, topic, result)
	return id, err
}

func (i *instrumented) Subscribe(ctx context.Context, topic, group string, h Handler, opts ...SubscribeOption) error {
	maxDeliveries := SubscribeSettings(opts...).MaxDeliveries
	return i.Bus.Subscribe(ctx, topic, group, func(ctx context.Context, m Message) error {
		start := time.Now()
		err := h(ctx, m)
		i.duration.Observe(time.Since(start).Seconds(), i.service, topic, group)
		outcome := "ok"
		switch {
		case err == nil:
		case IsPermanent(err) || m.Attempt >= maxDeliveries:
			outcome = "dead_letter"
		default:
			outcome = "retry"
		}
		i.handled.Inc(i.service, topic, group, outcome)
		return err
	}, opts...)
}
