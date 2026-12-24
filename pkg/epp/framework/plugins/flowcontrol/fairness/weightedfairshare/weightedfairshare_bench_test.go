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

package weightedfairshare

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/llm-d/llm-d-router/pkg/epp/framework/interface/flowcontrol"
)

// Weighted fair share benchmarks: stall-per-sweep at forced frequency,
// plus Pick/completion hot-path tax (isPruned + publish gaugeMu) A/B.
// Compiles pre- and post-patch (no reference to patch-only fields); drain is
// by polling stale deletion plus a settle sleep, outside the timer. The
// settle sleep assumes a 10k sweep finishes well inside 50ms (measured
// <=2.2ms); on a host where that fails, after-arm numbers are contaminated.
func wfsSeed(p *weightedFairShare, n, expired int, now time.Time) {
	for i := 0; i < n; i++ {
		touched := now
		if i < expired {
			touched = now.Add(-2 * time.Hour)
		}
		p.stateFor(flowcontrol.FlowKey{ID: fmt.Sprintf("f-%d", i)}).charge(0, touched)
	}
}

func wfsBenchPrune(b *testing.B, n, expired int) {
	p := newPolicy(&testing.T{}, `{"idleTtlSeconds":3600,"sweepSeconds":300}`)
	now := time.Now()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		wfsSeed(p, n, expired, now)
		b.StartTimer()
		p.prune(now)
	}
}

func wfsBenchMaybePrune(b *testing.B, n, expired int) {
	p := newPolicy(&testing.T{}, `{"idleTtlSeconds":3600,"sweepSeconds":300}`)
	now := time.Now()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		wfsSeed(p, n, expired, now)
		p.lastSweep.Store(0)
		b.StartTimer()
		p.maybePrune(now)
		b.StopTimer()
		if expired > 0 {
			// Drain oracle is the full entry count, not f-0 alone: Range
			// order is arbitrary, so f-0 can go first while the sweep is
			// still deleting. The settle sleep then lets the sweep
			// goroutine clear its running flag (unreadable pre-patch), so
			// the next timed maybePrune spawns instead of busy-skipping.
			deadline := time.Now().Add(15 * time.Second)
			for {
				count := 0
				p.state.Range(func(_, _ any) bool { count++; return true })
				if count == n-expired {
					break
				}
				if time.Now().After(deadline) {
					b.Fatalf("sweep did not drain: %d entries, want %d", count, n-expired)
				}
				time.Sleep(time.Millisecond)
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func BenchmarkWFSPrune1kFresh(b *testing.B)       { wfsBenchPrune(b, 1000, 0) }
func BenchmarkWFSPrune1kStale(b *testing.B)       { wfsBenchPrune(b, 1000, 1000) }
func BenchmarkWFSPrune10kFresh(b *testing.B)      { wfsBenchPrune(b, 10000, 0) }
func BenchmarkWFSPrune10kMix1pct(b *testing.B)    { wfsBenchPrune(b, 10000, 100) }
func BenchmarkWFSPrune10kStale(b *testing.B)      { wfsBenchPrune(b, 10000, 10000) }
func BenchmarkWFSMaybePrune10kFresh(b *testing.B) { wfsBenchMaybePrune(b, 10000, 0) }
func BenchmarkWFSMaybePrune10kMix1pct(b *testing.B) {
	wfsBenchMaybePrune(b, 10000, 100)
}
func BenchmarkWFSMaybePrune10kStale(b *testing.B) { wfsBenchMaybePrune(b, 10000, 10000) }

// Hot-path tax: Pick over 100 active flows. Post-patch each candidate pays
// isPruned, and raised candidates publish under gaugeMu.
func BenchmarkWFSPick100(b *testing.B) {
	p := newPolicy(&testing.T{}, `{"idleTtlSeconds":3600,"sweepSeconds":300}`)
	now := time.Now()
	queues := make([]flowcontrol.FlowQueueAccessor, 100)
	for i := range queues {
		queues[i] = queue(fmt.Sprintf("pick-%d", i), 0, now, nil)
	}
	bd := band(queues...)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := p.Pick(context.Background(), bd); err != nil {
			b.Fatal(err)
		}
	}
}

// Hot-path tax: one completion (charge + gauge publish) for a live flow.
func BenchmarkWFSComplete1(b *testing.B) {
	p := newPolicy(&testing.T{}, `{"idleTtlSeconds":3600,"sweepSeconds":300}`)
	complete(p, "complete-1", 0, 10, 10)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		complete(p, "complete-1", 0, 10, 10)
	}
}

// Hot-path tax under contention: completions for 100 distinct flows in
// parallel, so every publish serialises on the policy-wide gauge mutex
// (post-patch) instead of only touching per-flow state (pre-patch).
// Compiles pre- and post-patch like the leaves above.
func BenchmarkWFSComplete100Parallel(b *testing.B) {
	p := newPolicy(&testing.T{}, `{"idleTtlSeconds":3600,"sweepSeconds":300}`)
	ids := make([]string, 100)
	for i := range ids {
		ids[i] = fmt.Sprintf("complete-par-%d", i)
		complete(p, ids[i], 0, 10, 10)
	}
	var next atomic.Int64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		id := ids[int(next.Add(1))%len(ids)]
		for pb.Next() {
			complete(p, id, 0, 10, 10)
		}
	})
}
