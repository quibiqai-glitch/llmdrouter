/*
Copyright 2025 The Kubernetes Authors.
Copyright 2026 The llm-d Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package runnable

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
)

var invalidGRPCShutdowns = []GRPCShutdown{
	{},
	{Bound: -time.Second},
	{Bound: time.Second, Unbounded: true},
}

func TestGRPCServerInvalidShutdownConfig(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := uint16(lis.Addr().(*net.TCPAddr).Port)
	if err := lis.Close(); err != nil {
		t.Fatal(err)
	}
	for _, sd := range invalidGRPCShutdowns {
		if err := GRPCServer("test", grpc.NewServer(), port, sd).Start(context.Background()); err == nil {
			t.Fatalf("shutdown %+v: Start succeeded, want validation error", sd)
		}
		rebound, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			t.Fatalf("shutdown %+v: port not rebindable after invalid config: %v", sd, err)
		}
		if err := rebound.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGRPCServerOnListenerInvalidShutdownConfig(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	for _, sd := range invalidGRPCShutdowns {
		if err := GRPCServerOnListener("test", grpc.NewServer(), lis, sd).Start(context.Background()); err == nil {
			t.Fatalf("shutdown %+v: Start succeeded, want validation error", sd)
		}
	}
	// The listener stays caller-owned after a validation error: a valid
	// config can still serve on it and stop cleanly on cancellation.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- GRPCServerOnListener("test", grpc.NewServer(), lis, GRPCShutdown{Unbounded: true}).Start(ctx)
	}()
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("valid config on reused listener: %v", err)
	}
}

func TestGRPCShutdownValidationPrecedesCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	for _, sd := range invalidGRPCShutdowns {
		if err := GRPCServer("test", grpc.NewServer(), 0, sd).Start(ctx); err == nil {
			t.Fatalf("shutdown %+v, cancelled ctx: Start succeeded, want validation error", sd)
		}
		if err := GRPCServerOnListener("test", grpc.NewServer(), lis, sd).Start(ctx); err == nil {
			t.Fatalf("shutdown %+v, cancelled ctx: Start succeeded, want validation error", sd)
		}
	}
}

func TestGRPCShutdownValidateValidConfigs(t *testing.T) {
	for _, sd := range []GRPCShutdown{
		{Bound: time.Second},
		{Unbounded: true},
		{Bound: time.Second, OnForced: func() {}},
		{Unbounded: true, OnForced: func() {}},
	} {
		if err := sd.validate(); err != nil {
			t.Fatalf("shutdown %+v: validate = %v, want nil", sd, err)
		}
	}
}
