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

package kvevents //nolint:testpackage // tests use unexported queueIndexForKey

import (
	"fmt"
	"hash/fnv"
	"strings"
	"testing"
)

// Queue assignment is an ordering contract: every message from one source
// endpoint must land on the same worker. The inline hash must therefore
// select the same queue as hash/fnv for every key, not merely a stable one.
func TestQueueIndexForKeyMatchesFNV(t *testing.T) {
	keys := []string{
		"",
		"a",
		"10.0.0.1:8000",
		"pod-7f9c5d6b48-x2k1p.default.svc.cluster.local:5557",
		"tcp://192.168.1.20:5557",
		strings.Repeat("endpoint-", 64),
		"ünïcode-endpoint-✓",
	}
	for i := range 256 {
		keys = append(keys, fmt.Sprintf("10.1.%d.%d:8000", i/16, i%16))
	}
	for _, concurrency := range []int{1, 2, 3, 4, 7, 8, 16, 64} {
		for _, key := range keys {
			h := fnv.New32a()
			_, _ = h.Write([]byte(key))
			want := int(h.Sum32() % uint32(concurrency)) //nolint:gosec // test concurrency is positive
			if got := queueIndexForKey(key, concurrency); got != want {
				t.Errorf("queueIndexForKey(%q, %d) = %d, want %d", key, concurrency, got, want)
			}
		}
	}
}

var queueIndexSink int

func BenchmarkQueueIndexForKey(b *testing.B) {
	keys := []string{
		"10.0.0.1:8000",
		"pod-7f9c5d6b48-x2k1p.default.svc.cluster.local:5557",
		"10.1.2.3:8000",
		"tcp://192.168.1.20:5557",
	}
	b.ReportAllocs()
	for b.Loop() {
		for _, key := range keys {
			queueIndexSink = queueIndexForKey(key, 8)
		}
	}
}
