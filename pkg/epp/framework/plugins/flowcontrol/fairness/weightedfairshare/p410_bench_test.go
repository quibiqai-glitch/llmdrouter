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
	"testing"
	"time"

	"github.com/llm-d/llm-d-router/pkg/epp/framework/interface/flowcontrol"
)

// CI staging bench (P4-10): stall-per-sweep at forced frequency, never p99,
// plus Pick/completion hot-path tax (isPruned + publish gaugeMu) A/B.
// Compiles pre- and post-patch (no reference to patch-only fields); drain is
// by polling stale deletion plus a settle sleep, outside the timer. The
// settle sleep assumes a 10k sweep finishes well inside 50ms (measured
// <=2.2ms); on a host where that fails, after-arm numbers are contaminated.
func p410Seed(p *weightedFairShare, n, expired int, now time.Time) {
	for i := 0; i < n; i++ {
		touched := now
		if i < expired {
			touched = now.Add(-2 * time.Hour)
		}
		p.stateFor(flowcontrol.FlowKey{ID: fmt.Sprintf("f-%d", i)}).charge(0, touched)
	}
}

func p410BenchPrune(b *testing.B, n, expired int) {
	p := newPolicy(&testing.T{}, `{"idleTtlSeconds":3600,"sweepSeconds":300}`)
	now := time.Now()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		p410Seed(p, n, expired, now)
		b.StartTimer()
		p.prune(now)
	}
}

func p410BenchMaybePrune(b *testing.B, n, expired int) {
	p := newPolicy(&testing.T{}, `{"idleTtlSeconds":3600,"sweepSeconds":300}`)
	now := time.Now()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		p410Seed(p, n, expired, now)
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

func BenchmarkP410Prune1kFresh(b *testing.B)       { p410BenchPrune(b, 1000, 0) }
func BenchmarkP410Prune1kStale(b *testing.B)       { p410BenchPrune(b, 1000, 1000) }
func BenchmarkP410Prune10kFresh(b *testing.B)      { p410BenchPrune(b, 10000, 0) }
func BenchmarkP410Prune10kMix1pct(b *testing.B)    { p410BenchPrune(b, 10000, 100) }
func BenchmarkP410Prune10kStale(b *testing.B)      { p410BenchPrune(b, 10000, 10000) }
func BenchmarkP410MaybePrune10kFresh(b *testing.B) { p410BenchMaybePrune(b, 10000, 0) }
func BenchmarkP410MaybePrune10kMix1pct(b *testing.B) {
	p410BenchMaybePrune(b, 10000, 100)
}
func BenchmarkP410MaybePrune10kStale(b *testing.B) { p410BenchMaybePrune(b, 10000, 10000) }

// Hot-path tax: Pick over 100 active flows. Post-patch each candidate pays
// isPruned, and raised candidates publish under gaugeMu.
func BenchmarkP410Pick100(b *testing.B) {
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
func BenchmarkP410Complete1(b *testing.B) {
	p := newPolicy(&testing.T{}, `{"idleTtlSeconds":3600,"sweepSeconds":300}`)
	complete(p, "complete-1", 0, 10, 10)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		complete(p, "complete-1", 0, 10, 10)
	}
}
