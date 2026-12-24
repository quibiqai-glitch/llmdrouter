/*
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

package server

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/llm-d/llm-d-router/pkg/common/sockopt/sockopttest"
	"github.com/llm-d/llm-d-router/pkg/coordinator/config"
	"github.com/llm-d/llm-d-router/pkg/coordinator/gateway"
	"github.com/llm-d/llm-d-router/pkg/coordinator/pipeline"
)

// freePorts returns n distinct currently-free loopback ports. The probe
// listeners are held simultaneously so the ports cannot collide.
func freePorts(t *testing.T, n int) []int {
	t.Helper()
	held := make([]net.Listener, 0, n)
	ports := make([]int, 0, n)
	for range n {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		held = append(held, ln)
		ports = append(ports, ln.Addr().(*net.TCPAddr).Port)
	}
	for _, ln := range held {
		require.NoError(t, ln.Close())
	}
	return ports
}

// TestCallbackListenerSetsTCPUserTimeoutOnAcceptedConns is L2:
// the generation-callback listener bound inside Serve must apply
// sockopt.Control, proven on the accepted connection, not by bind success.
func TestCallbackListenerSetsTCPUserTimeoutOnAcceptedConns(t *testing.T) {
	ports := freePorts(t, 3)
	publicAddr := fmt.Sprintf("127.0.0.1:%d", ports[0])
	frontendAddr := fmt.Sprintf("127.0.0.1:%d", ports[1])
	callbackAddr := fmt.Sprintf("127.0.0.1:%d", ports[2])

	srv, err := New(
		config.ServerConfig{
			ListenAddr: publicAddr,
			Loopback: config.FrontendLoopbackConfig{
				Engine:       config.LoopbackEngineVLLM,
				FrontendAddr: frontendAddr,
				CallbackAddr: callbackAddr,
			},
		},
		pipeline.New([]pipeline.Step{stubStep{name: "stub"}}),
		gateway.NewWithTransport(nil, "http://gateway-stub.invalid"),
		WithWorkerProtocol(config.WorkerProtocolGRPC),
	)
	require.NoError(t, err)
	require.NotNil(t, srv.callbackServer)

	accepted := make(chan net.Conn, 1)
	srv.callbackServer.ConnState = func(c net.Conn, state http.ConnState) {
		if state == http.StateNew {
			select {
			case accepted <- c:
			default:
			}
		}
	}

	var serveErr error
	served := make(chan struct{})
	go func() {
		defer close(served)
		serveErr = srv.ListenAndServe(t.Context())
	}()
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		<-served
		assert.ErrorIs(t, serveErr, http.ErrServerClosed)
	})

	var client net.Conn
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		conn, dialErr := net.Dial("tcp", callbackAddr)
		if assert.NoError(c, dialErr) {
			client = conn
		}
	}, 5*time.Second, 10*time.Millisecond)
	t.Cleanup(func() { _ = client.Close() })

	select {
	case conn := <-accepted:
		assert.Equal(t, 30*time.Second, sockopttest.UserTimeout(t, conn),
			"callback accepted connection must carry TCP_USER_TIMEOUT")
	case <-served:
		t.Fatalf("ListenAndServe returned early: %v", serveErr)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the accepted callback connection")
	}
}
