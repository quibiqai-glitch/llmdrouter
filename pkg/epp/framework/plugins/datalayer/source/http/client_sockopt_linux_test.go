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

package http

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/llm-d/llm-d-router/pkg/common/sockopt/sockopttest"
)

// TestBaseDialerSetsTCPUserTimeout is P3-06 site D4: the production datalayer
// HTTP dialer must apply sockopt.Control while keeping its dial timeout.
func TestBaseDialerSetsTCPUserTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	assert.Equal(t, dialTimeout, baseDialer.Timeout,
		"dial timeout must be preserved when Control is wired")
	require.NotNil(t, baseDialer.Control,
		"baseDialer must wire sockopt.Control")

	conn, err := baseDialer.DialContext(context.Background(), "tcp", ln.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	assert.Equal(t, 30*time.Second, sockopttest.UserTimeout(t, conn),
		"datalayer dialed connection must carry TCP_USER_TIMEOUT")
}
