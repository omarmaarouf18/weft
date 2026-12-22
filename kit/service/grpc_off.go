//go:build nogrpc

package service

import "context"

// grpcState is empty without gRPC: building with -tags nogrpc leaves google.golang.org/grpc and
// protobuf out of the binary. GRPC and Dial do not exist in this build, so a service that uses
// them fails to compile instead of failing at run time.
type grpcState struct{}

// GRPCAddr is always "" when the binary is built with -tags nogrpc.
func (s *Service) GRPCAddr() string { return "" }

func (s *Service) startGRPC() error { return nil }

func (s *Service) stopGRPC(context.Context) {}
