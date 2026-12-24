/*
Copyright 2025 The llm-d Authors.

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

package proxy

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/llm-d/llm-d-router/pkg/common/sockopt/sockopttest"
)

// TestProxyListenerSetsTCPUserTimeout is L9: the main proxy
// listener startHTTP binds itself (HTTPListener nil, the production path;
// data-parallel clones reuse it) must carry TCP_USER_TIMEOUT.
func TestProxyListenerSetsTCPUserTimeout(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := probe.Addr().(*net.TCPAddr).Port
	require.NoError(t, probe.Close())

	s := NewProxy(Config{Port: strconv.Itoa(port)})
	s.logger = logr.Discard()
	s.handler = http.NotFoundHandler()

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- s.startHTTP(ctx) }()

	select {
	case <-s.readyCh:
	case err := <-done:
		t.Fatalf("startHTTP returned early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the proxy listener")
	}

	assert.Equal(t, 30*time.Second, sockopttest.PortUserTimeout(t, port),
		"sidecar proxy listening socket must carry TCP_USER_TIMEOUT")

	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("startHTTP did not return after cancel")
	}
}
