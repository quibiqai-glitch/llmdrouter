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
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/go-logr/logr"
	"google.golang.org/grpc"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

// GRPCShutdown bounds graceful shutdown: exactly one of Bound and Unbounded
// must be set (the zero value is invalid). With a Bound, graceful shutdown
// gets Bound minus grpcShutdownReserve; if it has not finished by then the
// server is stopped forcibly and OnForced, when set, is invoked exactly
// once. OnForced is never invoked for Unbounded or for a graceful shutdown
// that finishes within the bound.
type GRPCShutdown struct {
	Bound     time.Duration
	Unbounded bool
	OnForced  func()
}

// grpcShutdownReserve is the slice of a shutdown Bound held back from the
// graceful phase so that the forced stop, the OnForced callback and joining
// the Serve goroutine still finish by cancel time plus Bound. A Bound at or
// below the reserve would leave no graceful phase, so validate rejects it.
const grpcShutdownReserve = 150 * time.Millisecond

func (sd GRPCShutdown) validate() error {
	switch {
	case sd.Bound < 0:
		return fmt.Errorf("grpc shutdown bound must not be negative: %v", sd.Bound)
	case sd.Bound == 0 && !sd.Unbounded:
		return errors.New("grpc shutdown requires a positive bound or Unbounded")
	case sd.Bound > 0 && sd.Unbounded:
		return errors.New("grpc shutdown bound and Unbounded are mutually exclusive")
	case sd.Bound > 0 && sd.Bound <= grpcShutdownReserve:
		return fmt.Errorf("grpc shutdown bound %v must exceed the %v forced-stop reserve", sd.Bound, grpcShutdownReserve)
	}
	return nil
}

// GRPCServer converts the given gRPC server into a runnable.
// The server name is just being used for logging.
func GRPCServer(name string, srv *grpc.Server, port uint16, sd GRPCShutdown) manager.Runnable {
	return manager.RunnableFunc(func(ctx context.Context) error {
		if err := sd.validate(); err != nil {
			return err
		}
		// Use "name" key as that is what manager.Server does as well.
		log := ctrl.Log.WithValues("name", name)
		log.Info("gRPC server starting")

		lis, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			return fmt.Errorf("gRPC server failed to listen - %w", err)
		}
		log.Info("gRPC server listening", "port", lis.Addr().(*net.TCPAddr).Port)
		return serveGRPC(ctx, log, srv, lis, sd)
	})
}

// GRPCServerOnListener converts the given gRPC server into a runnable serving on
// an already-bound listener. Mirrors manager.Server's Listener field: reserving
// the port in advance of the runnable starting removes the window in which
// another process can take a port that was selected but not yet bound.
// Takes ownership of the listener: grpc.Server.Serve closes it on return.
func GRPCServerOnListener(name string, srv *grpc.Server, lis net.Listener, sd GRPCShutdown) manager.Runnable {
	return manager.RunnableFunc(func(ctx context.Context) error {
		if err := sd.validate(); err != nil {
			return err
		}
		log := ctrl.Log.WithValues("name", name)
		log.Info("gRPC server starting")
		log.Info("gRPC server listening", "address", lis.Addr().String())
		return serveGRPC(ctx, log, srv, lis, sd)
	})
}

func serveGRPC(ctx context.Context, log logr.Logger, srv *grpc.Server, lis net.Listener, sd GRPCShutdown) error {
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(lis) }()

	select {
	case err := <-serveErr:
		return wrapServeErr(log, err)
	case <-ctx.Done():
	}
	// A Serve error that raced with cancellation is the real result.
	select {
	case err := <-serveErr:
		return wrapServeErr(log, err)
	default:
	}

	log.Info("gRPC server shutting down")
	return shutdownAndJoin(log, srv, serveErr, sd, time.Now())
}

func wrapServeErr(log logr.Logger, err error) error {
	if err != nil && !errors.Is(err, grpc.ErrServerStopped) {
		return fmt.Errorf("gRPC server failed - %w", err)
	}
	log.Info("gRPC server terminated")
	return nil
}

// shutdownAndJoin runs GracefulStop in a goroutine and joins the Serve
// goroutine. Deadlines are absolute from t0, the cancel wake-up: the
// graceful phase ends at t0+Bound-grpcShutdownReserve and Start returns by
// t0+Bound even if joining has to be abandoned. Unbounded waits for the
// graceful phase and the join with no deadline.
func shutdownAndJoin(log logr.Logger, srv *grpc.Server, serveErr <-chan error, sd GRPCShutdown, t0 time.Time) error {
	gracefulDone := make(chan struct{})
	go func() {
		srv.GracefulStop()
		close(gracefulDone)
	}()

	if sd.Unbounded {
		<-gracefulDone
		return wrapServeErr(log, <-serveErr)
	}

	force := time.NewTimer(time.Until(t0.Add(sd.Bound - grpcShutdownReserve)))
	defer force.Stop()
	select {
	case <-gracefulDone:
		return joinByBound(log, serveErr, sd, t0)
	case <-force.C:
	}

	log.Info("gRPC server shutdown bound exceeded, forcing stop",
		"bound", sd.Bound, "elapsed", time.Since(t0))
	// Stop runs in a goroutine: it can block waiting for connections to
	// drain even after closing them, and Start must return by the bound
	// regardless. OnForced stays on this goroutine, exactly once, before
	// the join wait, so it can never fire after Start returns.
	go srv.Stop()
	callOnForced(log, sd.OnForced)

	return joinByBound(log, serveErr, sd, t0)
}

// joinByBound waits for the Serve goroutine until t0+Bound. Past that it
// returns the bound error instead of blocking Start on a stuck join.
func joinByBound(log logr.Logger, serveErr <-chan error, sd GRPCShutdown, t0 time.Time) error {
	join := time.NewTimer(time.Until(t0.Add(sd.Bound)))
	defer join.Stop()
	select {
	case err := <-serveErr:
		return wrapServeErr(log, err)
	case <-join.C:
		log.Info("gRPC server did not terminate within shutdown bound, abandoning join",
			"bound", sd.Bound, "elapsed", time.Since(t0))
		return fmt.Errorf("gRPC server shutdown exceeded bound %v", sd.Bound)
	}
}

// callOnForced invokes the callback on the caller's goroutine. A panic is
// logged and swallowed so it cannot leak the join or mask the result.
func callOnForced(log logr.Logger, onForced func()) {
	if onForced == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Info("gRPC shutdown OnForced callback panicked", "panic", fmt.Sprint(r))
		}
	}()
	onForced()
}
