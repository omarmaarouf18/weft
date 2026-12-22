package service

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/omarmaarouf18/weft/kit/config"
)

// TestServiceDoesNotLinkGRPCOrOTel pins the point of drivers/grpc and
// drivers/otlp: kit/service must not pull google.golang.org/grpc, protobuf or
// OpenTelemetry into a binary. A service that needs them adds the driver.
func TestServiceDoesNotLinkGRPCOrOTel(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Skipf("go list unavailable: %v", err)
	}
	for _, pkg := range strings.Fields(string(out)) {
		if strings.HasPrefix(pkg, "google.golang.org/grpc") || strings.HasPrefix(pkg, "google.golang.org/protobuf") ||
			strings.HasPrefix(pkg, "go.opentelemetry.io/") {
			t.Fatalf("kit/service imports %s", pkg)
		}
	}
}

type fakeListener struct {
	started, stopped bool
	startErr         error
	fail             func(error)
}

func (f *fakeListener) Name() string                         { return "fake" }
func (f *fakeListener) Configure(*config.Env, Config)        {}
func (f *fakeListener) Open(context.Context, *Service) error { return nil }
func (f *fakeListener) Start(_ *Service, fail func(error)) error {
	f.started, f.fail = true, fail
	return f.startErr
}
func (f *fakeListener) Stop(context.Context) { f.stopped = true }

func TestListenerDriverLifecycle(t *testing.T) {
	f := &fakeListener{}
	s, err := newWithDrivers(nil, f)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	if !f.started {
		t.Fatal("Start did not start the listener driver")
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !f.stopped {
		t.Fatal("Shutdown did not stop the listener driver")
	}
}

func TestListenerDriverStartFailureStopsTheService(t *testing.T) {
	f := &fakeListener{startErr: errors.New("boom")}
	s, err := newWithDrivers(nil, f)
	if err != nil {
		t.Fatal(err)
	}
	err = s.Start()
	if err == nil || !strings.Contains(err.Error(), "start fake: boom") {
		t.Fatalf("Start = %v, want the driver's error", err)
	}
}
