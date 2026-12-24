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
)

// BenchmarkBaseDialerDialContext measures the datalayer HTTP dial path
// (loopback connect + close) through the production baseDialer. It imports
// nothing from pkg/common/sockopt, so it compiles and runs on the unpatched
// pin for the before measurement and unchanged after the patch for the after
// measurement; benchstat compares the two in one quiet window, count >= 10.
func BenchmarkBaseDialerDialContext(b *testing.B) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	addr := ln.Addr().String()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		conn, dialErr := baseDialer.DialContext(ctx, "tcp", addr)
		if dialErr != nil {
			b.Fatal(dialErr)
		}
		_ = conn.Close()
	}
}
