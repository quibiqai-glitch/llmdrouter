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

package p2p

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/llm-d/llm-d-router/pkg/common/sockopt/sockopttest"
)

// TestP2PListenerSetsTCPUserTimeout is P3-06 site L8: the peer listener bound
// in Start must carry TCP_USER_TIMEOUT on the listening socket (accepted peer
// connections inherit it).
func TestP2PListenerSetsTCPUserTimeout(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	syncer := newP2PSyncer(ctx, "p2p", "a", "127.0.0.1:0", "", time.Second, 100*time.Millisecond)
	t.Cleanup(syncer.close)
	require.NoError(t, syncer.Start(ctx))
	require.NotNil(t, syncer.listener)

	// syncer.listener is netutil.LimitListener(peerListener(TCPListener)):
	// neither wrapper exposes syscall.Conn, so read the socket by port
	// (Addr is promoted through both embedded net.Listeners).
	addr, ok := syncer.listener.Addr().(*net.TCPAddr)
	require.True(t, ok, "p2p listener Addr is %T, want *net.TCPAddr", syncer.listener.Addr())
	require.NotZero(t, addr.Port)
	assert.Equal(t, 30*time.Second,
		sockopttest.PortUserTimeout(t, addr.Port),
		"p2p listening socket must carry TCP_USER_TIMEOUT")
}
