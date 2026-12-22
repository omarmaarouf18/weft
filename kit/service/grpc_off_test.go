//go:build nogrpc

package service

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

// TestNoGRPCBuildDoesNotLinkGRPC pins the point of the nogrpc tag: a service built with it must not
// pull google.golang.org/grpc or protobuf into the binary.
func TestNoGRPCBuildDoesNotLinkGRPC(t *testing.T) {
	out, err := exec.Command("go", "list", "-tags", "nogrpc", "-deps", ".").Output()
	if err != nil {
		t.Skipf("go list unavailable: %v", err)
	}
	for _, pkg := range strings.Fields(string(out)) {
		if strings.HasPrefix(pkg, "google.golang.org/grpc") || strings.HasPrefix(pkg, "google.golang.org/protobuf") {
			t.Fatalf("kit/service imports %s under -tags nogrpc", pkg)
		}
	}
}

func TestNoGRPCServiceStartsAndStops(t *testing.T) {
	s := newTestService(t, map[string]string{})
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	if s.GRPCAddr() != "" {
		t.Fatalf("GRPCAddr = %q, want empty", s.GRPCAddr())
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}
