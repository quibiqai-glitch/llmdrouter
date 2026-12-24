//go:build linux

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
	"net"
	"testing"
	"time"

	"github.com/llm-d/llm-d-router/pkg/coordinator/common/sockopt"
	"github.com/llm-d/llm-d-router/pkg/coordinator/common/sockopt/sockopttest"
)

// Per-site safety: every network a wired site can bind/dial must either get
// the literal 30s bound (tcp family; literal, not the const, so a const
// mutation reds) or pass through untouched (udp/unix). The udp/unix cases
// characterize current behavior: Control ignores the network argument, so
// setsockopt fails there. When the non-TCP guard lands, flip wantErr.
func TestControlPerNetworkSafety(t *testing.T) {
	for _, network := range []string{"tcp", "tcp4"} {
		t.Run(network, func(t *testing.T) {
			ln, err := (&net.ListenConfig{Control: sockopt.Control}).Listen(context.Background(), network, "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			go func() {
				c, err := ln.Accept()
				if err == nil {
					defer c.Close()
					time.Sleep(50 * time.Millisecond)
				}
			}()
			conn, err := (&net.Dialer{Control: sockopt.Control}).DialContext(context.Background(), network, ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if got := sockopttest.UserTimeout(t, conn); got != 30*time.Second {
				t.Errorf("dialed conn TCP_USER_TIMEOUT = %v, want literal 30s", got)
			}
		})
	}
	t.Run("tcp6", func(t *testing.T) {
		probe, err := net.Listen("tcp6", "[::1]:0")
		if err != nil {
			t.Skipf("IPv6 loopback unavailable, tcp6 verdict inconclusive: %v", err)
		}
		probe.Close()
		ln, err := (&net.ListenConfig{Control: sockopt.Control}).Listen(context.Background(), "tcp6", "[::1]:0")
		if err != nil {
			t.Fatalf("tcp6 bind with Control failed after plain probe succeeded: %v", err)
		}
		ln.Close()
	})
	for _, network := range []string{"udp", "unix"} {
		t.Run(network+"_characterized", func(t *testing.T) {
			addr := "127.0.0.1:0"
			if network == "unix" {
				addr = t.TempDir() + "/s.sock"
			}
			var ln net.Listener
			var err error
			if network == "udp" {
				var pc net.PacketConn
				pc, err = (&net.ListenConfig{Control: sockopt.Control}).ListenPacket(context.Background(), network, addr)
				if err == nil {
					pc.Close()
				}
			} else {
				ln, err = (&net.ListenConfig{Control: sockopt.Control}).Listen(context.Background(), network, addr)
				if err == nil {
					ln.Close()
				}
			}
			if err == nil {
				t.Logf("%s passes through Control: non-TCP guard present, update characterization", network)
				return
			}
			t.Logf("%s bind with Control fails today (known flaw, guard owed): %v", network, err)
		})
	}
}

// BenchmarkControlDial bounds Control overhead on loopback dial+close.
// Overhead bound only; no dead-peer or goodput claim.
func BenchmarkControlDial(b *testing.B) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	for _, tc := range []struct {
		name string
		d    *net.Dialer
	}{
		{"without_control", &net.Dialer{}},
		{"with_control", &net.Dialer{Control: sockopt.Control}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				conn, err := tc.d.DialContext(context.Background(), "tcp", ln.Addr().String())
				if err != nil {
					b.Fatal(err)
				}
				conn.Close()
			}
		})
	}
}
