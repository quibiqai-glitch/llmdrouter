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
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	logutil "github.com/llm-d/llm-d-router/pkg/common/observability/logging"
	"github.com/llm-d/llm-d-router/pkg/common/sockopt/sockopttest"
)

// TestExtProcListenerSetsTCPUserTimeout is L4: the ext-proc gRPC
// listener the runner binds itself (GrpcListener nil, the production path)
// must carry TCP_USER_TIMEOUT on the listening socket.
func TestExtProcListenerSetsTCPUserTimeout(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := probe.Addr().(*net.TCPAddr).Port
	require.NoError(t, probe.Close())

	r := NewDefaultExtProcServerRunner()
	r.SecureServing = false
	r.GrpcListener = nil
	r.GrpcPort = uint16(port)

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- r.AsRunnable(logutil.NewTestLogger()).Start(ctx) }()

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.True(c, r.Serving())
	}, 30*time.Second, 10*time.Millisecond, "Serving() stayed false after Start")

	assert.Equal(t, 30*time.Second, sockopttest.PortUserTimeout(t, port),
		"ext-proc listening socket must carry TCP_USER_TIMEOUT")

	cancel()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("server did not return after cancel")
	}
}
