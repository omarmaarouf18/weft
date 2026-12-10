package service_test

import (
	"context"
	"testing"

	"github.com/omarmaarouf18/weft/kit/bus"
	"github.com/omarmaarouf18/weft/kit/config"
	"github.com/omarmaarouf18/weft/kit/obs"
	"github.com/omarmaarouf18/weft/kit/service"
)

// legacyDriver models a third-party driver that implements only the stable
// service.Driver contract and provides a bus.
type legacyDriver struct {
	provided bus.Bus
}

func (*legacyDriver) Name() string { return "legacy" }

func (*legacyDriver) Configure(_ *config.Env, _ service.Config) {}

func (d *legacyDriver) Open(_ context.Context, s *service.Service) error {
	return s.Provide(d.Name(), service.Capabilities{Bus: d.provided})
}

// legacyBus models a third-party implementation of the stable bus.Bus contract.
type legacyBus struct{}

func (*legacyBus) Publish(context.Context, string, []byte, ...bus.PublishOption) (string, error) {
	return "id", nil
}

func (*legacyBus) Subscribe(context.Context, string, string, bus.Handler, ...bus.SubscribeOption) error {
	return nil
}

func (*legacyBus) DeadLetters(context.Context, string, int) ([]bus.DeadLetter, error) {
	return nil, nil
}

func (*legacyBus) Close() error { return nil }

// deadLetterReplay is a representative optional interface added alongside
// the stable bus.Bus interface rather than a new method on bus.Bus.
type deadLetterReplay interface {
	ReplayDeadLetters(context.Context, string) error
}

func (*legacyBus) ReplayDeadLetters(context.Context, string) error { return nil }

var (
	_ service.Driver   = (*legacyDriver)(nil)
	_ bus.Bus          = (*legacyBus)(nil)
	_ deadLetterReplay = (*legacyBus)(nil)
)

func TestExternalDriverContractsAndOptionalBusInterface(t *testing.T) {
	original := &legacyBus{}
	s, err := service.New("compat", service.WithGetenv(func(key string) string {
		if key == "APP_ENV" {
			return "test"
		}
		return ""
	}), service.WithRegistry(obs.NewRegistry()), service.With(&legacyDriver{provided: original}))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown(context.Background())

	if _, ok := s.Bus.(deadLetterReplay); ok {
		t.Fatal("instrumented service bus must not promise arbitrary optional interfaces")
	}
	replayer, ok := bus.Unwrap(s.Bus).(deadLetterReplay)
	if !ok {
		t.Fatalf("unwrapped bus %T does not expose its optional interface", bus.Unwrap(s.Bus))
	}
	if err := replayer.ReplayDeadLetters(context.Background(), "orders"); err != nil {
		t.Fatalf("ReplayDeadLetters: %v", err)
	}
}
