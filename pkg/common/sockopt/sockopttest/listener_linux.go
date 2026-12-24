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

package sockopttest

import (
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// ListenerUserTimeout returns the TCP_USER_TIMEOUT of the listening socket.
func ListenerUserTimeout(t testing.TB, ln net.Listener) time.Duration {
	t.Helper()
	sc, ok := ln.(syscall.Conn)
	require.True(t, ok, "%T does not expose its socket", ln)
	raw, err := sc.SyscallConn()
	require.NoError(t, err)
	return rawUserTimeout(t, raw)
}

// PortUserTimeout returns the TCP_USER_TIMEOUT of this process's listening
// socket(s) bound to port, for production listeners the test cannot reach
// directly. Every matching in-process listener must agree; a port held by
// another process (probe-port race lost) fails distinctly instead of
// reading a stranger's socket.
func PortUserTimeout(t testing.TB, port int) time.Duration {
	t.Helper()
	inodes := map[string]bool{}
	for _, path := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		data, err := os.ReadFile(path) //#nosec G304 -- path is one of the two fixed /proc literals above
		require.NoError(t, err)
		for _, line := range strings.Split(string(data), "\n")[1:] {
			fields := strings.Fields(line)
			if len(fields) < 10 || fields[3] != "0A" { // 0A = LISTEN
				continue
			}
			local := fields[1]
			colon := strings.LastIndex(local, ":")
			if colon < 0 {
				continue
			}
			p, err := strconv.ParseInt(local[colon+1:], 16, 32)
			if err == nil && int(p) == port {
				inodes[fields[9]] = true
			}
		}
	}
	require.NotEmpty(t, inodes, "no listening socket found for port %d", port)

	entries, err := os.ReadDir("/proc/self/fd")
	require.NoError(t, err)
	var found []time.Duration
	for _, entry := range entries {
		target, err := os.Readlink("/proc/self/fd/" + entry.Name())
		if err != nil {
			continue
		}
		inode, ok := strings.CutPrefix(target, "socket:[")
		if !ok || !inodes[strings.TrimSuffix(inode, "]")] {
			continue
		}
		fd, err := strconv.Atoi(entry.Name())
		require.NoError(t, err)
		// Dup before reading: the dup pins whatever socket fd referred to
		// at dup time, and re-checking the dup's inode against the scan
		// target proves it is the listener found above. Without this, fd
		// close/reuse between the /proc scan and getsockopt could read a
		// stranger socket. A mismatch means the scanned fd was closed and
		// reused, so it is no longer that listener: skip it (the NotEmpty
		// guard below still fails if no listener remains).
		dup, err := unix.Dup(fd)
		require.NoError(t, err)
		dupTarget, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(dup))
		require.NoError(t, err)
		if dupTarget != target {
			_ = unix.Close(dup)
			continue
		}
		ms, err := unix.GetsockoptInt(dup, unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT)
		_ = unix.Close(dup)
		require.NoError(t, err)
		found = append(found, time.Duration(ms)*time.Millisecond)
	}
	require.NotEmpty(t, found,
		"port %d is listened on by another process, not this test (or its fd was reused during scan)", port)
	for _, v := range found[1:] {
		require.Equal(t, found[0], v,
			"listeners on port %d disagree on TCP_USER_TIMEOUT", port)
	}
	return found[0]
}

func rawUserTimeout(t testing.TB, raw syscall.RawConn) time.Duration {
	t.Helper()
	var ms int
	var sockErr error
	require.NoError(t, raw.Control(func(fd uintptr) {
		ms, sockErr = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT)
	}))
	require.NoError(t, sockErr)
	return time.Duration(ms) * time.Millisecond
}
