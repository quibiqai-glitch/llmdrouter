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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/emptypb"
)

var invalidGRPCShutdowns = []GRPCShutdown{
	{},
	{Bound: -time.Second},
	{Bound: time.Second, Unbounded: true},
	{Bound: grpcShutdownReserve},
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

// blockingGRPC starts a server whose only RPC blocks until release is
// closed, and returns once that RPC is in flight.
type blockingGRPC struct {
	cancel  context.CancelFunc
	done    chan error
	release chan struct{}
	rpcDone chan error
}

func startBlockingGRPC(t *testing.T, sd GRPCShutdown) *blockingGRPC {
	t.Helper()
	started := make(chan struct{})
	release := make(chan struct{})
	srv := grpc.NewServer(grpc.UnknownServiceHandler(
		func(_ any, stream grpc.ServerStream) error {
			close(started)
			<-release
			return stream.SendMsg(&emptypb.Empty{})
		}))
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := &blockingGRPC{cancel: cancel, done: make(chan error, 1),
		release: release, rpcDone: make(chan error, 1)}
	go func() { b.done <- GRPCServerOnListener("test", srv, lis, sd).Start(ctx) }()

	conn, err := grpc.NewClient(lis.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	go func() {
		b.rpcDone <- conn.Invoke(context.Background(), "/test.Block/Hold",
			&emptypb.Empty{}, &emptypb.Empty{})
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("blocking RPC did not start")
	}
	return b
}

func (b *blockingGRPC) waitDone(t *testing.T, timeout time.Duration) error {
	t.Helper()
	select {
	case err := <-b.done:
		return err
	case <-time.After(timeout):
		t.Fatalf("Start did not return within %v", timeout)
		return nil
	}
}

// A stuck RPC is forced at Bound-reserve and Start returns by Bound, with
// OnForced invoked exactly once and never after Start returns. The 150ms
// epsilon is CI scheduling jitter around the 300ms bound, not headroom for
// a hang: an unbounded wait would block on the stuck RPC indefinitely.
func TestGRPCShutdownBoundedForcesStuckRPC(t *testing.T) {
	var forced atomic.Int32
	b := startBlockingGRPC(t, GRPCShutdown{
		Bound:    300 * time.Millisecond,
		OnForced: func() { forced.Add(1) },
	})
	defer close(b.release)
	start := time.Now()
	b.cancel()
	// Nil if the join lands inside the reserve, otherwise the bound error:
	// either way Start returns by the bound instead of hanging on the RPC.
	if err := b.waitDone(t, 10*time.Second); err != nil &&
		!strings.Contains(err.Error(), "exceeded bound") {
		t.Fatalf("Start = %v, want nil or shutdown-bound error", err)
	}
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond || elapsed > 450*time.Millisecond {
		t.Fatalf("Start returned after %v, want within [100ms, 450ms] for a 300ms bound", elapsed)
	}
	if got := forced.Load(); got != 1 {
		t.Fatalf("OnForced invoked %d times, want exactly 1", got)
	}
	<-time.After(100 * time.Millisecond)
	if got := forced.Load(); got != 1 {
		t.Fatalf("OnForced invoked %d times after Start returned, want exactly 1", got)
	}
}

func TestGRPCShutdownBoundedGracefulWithinBound(t *testing.T) {
	var forced atomic.Int32
	b := startBlockingGRPC(t, GRPCShutdown{
		Bound:    5 * time.Second,
		OnForced: func() { forced.Add(1) },
	})
	close(b.release)
	if err := <-b.rpcDone; err != nil {
		t.Fatalf("RPC = %v, want nil", err)
	}
	b.cancel()
	if err := b.waitDone(t, 10*time.Second); err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}
	if got := forced.Load(); got != 0 {
		t.Fatalf("OnForced invoked %d times, want 0 for graceful shutdown", got)
	}
}

func TestGRPCShutdownUnboundedWaitsForStuckRPC(t *testing.T) {
	var forced atomic.Int32
	b := startBlockingGRPC(t, GRPCShutdown{
		Unbounded: true,
		OnForced:  func() { forced.Add(1) },
	})
	b.cancel()
	select {
	case err := <-b.done:
		t.Fatalf("Start returned %v while RPC still stuck, want it to wait", err)
	case <-time.After(150 * time.Millisecond):
	}
	close(b.release)
	if err := b.waitDone(t, 10*time.Second); err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}
	if got := forced.Load(); got != 0 {
		t.Fatalf("OnForced invoked %d times, want 0 for Unbounded", got)
	}
}

func TestGRPCShutdownPanickingOnForced(t *testing.T) {
	b := startBlockingGRPC(t, GRPCShutdown{
		Bound:    300 * time.Millisecond,
		OnForced: func() { panic("boom") },
	})
	defer close(b.release)
	start := time.Now()
	b.cancel()
	if err := b.waitDone(t, 10*time.Second); err != nil &&
		!strings.Contains(err.Error(), "exceeded bound") {
		t.Fatalf("Start = %v, want nil or shutdown-bound error despite OnForced panic", err)
	}
	if elapsed := time.Since(start); elapsed > 450*time.Millisecond {
		t.Fatalf("Start returned after %v, want by 300ms bound plus 150ms epsilon", elapsed)
	}
}
