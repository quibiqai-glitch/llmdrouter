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

package sockopt_test

import (
	"context"
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/llm-d/llm-d-router/pkg/common/sockopt"
	"github.com/llm-d/llm-d-router/pkg/common/sockopt/sockopttest"
)

func TestListenBindsAndSetsTCPUserTimeout(t *testing.T) {
	assert.Equal(t, 30*time.Second, sockopt.UserTimeout)
	ln, err := sockopt.Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	assert.Equal(t, 30*time.Second, sockopttest.ListenerUserTimeout(t, ln))

	accepted := make(chan net.Conn, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr == nil {
			accepted <- conn
		}
	}()

	client, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	select {
	case conn := <-accepted:
		t.Cleanup(func() { _ = conn.Close() })
		assert.Equal(t, 30*time.Second, sockopttest.UserTimeout(t, conn))
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the accepted connection")
	}
}

func TestListenTCPUserTimeoutCancelledContextFailsBind(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ln, err := sockopt.Listen(ctx, "tcp", "127.0.0.1:0")
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, ln)
}

func TestListenTCPUserTimeoutUnixPassesThrough(t *testing.T) {
	addr := fmt.Sprintf("@sockopt-%d", os.Getpid()) // abstract socket: no sun_path length limit
	ln, err := sockopt.Listen(context.Background(), "unix", addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	accepted := make(chan net.Conn, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr == nil {
			accepted <- conn
		}
	}()

	dialer := &net.Dialer{Control: sockopt.Control}
	client, err := dialer.DialContext(context.Background(), "unix", addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	select {
	case conn := <-accepted:
		t.Cleanup(func() { _ = conn.Close() })
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the accepted unix connection")
	}
}

func TestListenTCPUserTimeoutTCP6SetsTimeout(t *testing.T) {
	probe, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable; tcp6 branch untestable here: %v", err)
	}
	_ = probe.Close()

	ln, err := sockopt.Listen(context.Background(), "tcp6", "[::1]:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	assert.Equal(t, 30*time.Second, sockopttest.ListenerUserTimeout(t, ln))
}

func TestControlTCPUserTimeoutUDPPassesThrough(t *testing.T) {
	lc := &net.ListenConfig{Control: sockopt.Control}
	pc, err := lc.ListenPacket(context.Background(), "udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = pc.Close() })

	dialer := &net.Dialer{Control: sockopt.Control}
	conn, err := dialer.DialContext(context.Background(), "udp", pc.LocalAddr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	_, err = conn.Write([]byte("ping"))
	require.NoError(t, err)
	require.NoError(t, pc.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf := make([]byte, 16)
	n, _, err := pc.ReadFrom(buf)
	require.NoError(t, err)
	assert.Equal(t, "ping", string(buf[:n]))
}
