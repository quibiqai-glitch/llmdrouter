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

// Package sockopt sets TCP socket options on llm-d-router connections.
package sockopt

import (
	"context"
	"net"
	"time"
)

// UserTimeout bounds how long sent data may stay unacknowledged before the
// kernel closes the connection. Streaming responses have no write deadline,
// and keepalive does not probe a connection with data in flight, so without
// it a vanished peer holds the connection for the full retransmission
// timeout (tcp_retries2, about 15 minutes).
const UserTimeout = 30 * time.Second

// Listen binds network/address with Control applied, so the listening
// socket and the connections accepted from it carry TCP_USER_TIMEOUT.
// Non-TCP networks bind unchanged (Control is a no-op there). A cancelled
// ctx fails the bind: ListenConfig alone would ignore ctx for literal
// addresses (it only bounds name resolution), binding a socket the caller
// is already shutting down.
func Listen(ctx context.Context, network, address string) (net.Listener, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return (&net.ListenConfig{Control: Control}).Listen(ctx, network, address)
}
