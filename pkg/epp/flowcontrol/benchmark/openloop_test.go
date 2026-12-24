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

package benchmark

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/llm-d/llm-d-router/pkg/epp/flowcontrol/types"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/interface/flowcontrol"
)

// openLoopScenario is one coordinate of the open-loop tail benchmark. The arrival schedule is
// generated from a fixed seed, so base and PR runs offer the identical load; only the system
// under test differs.
type openLoopScenario struct {
	name string
	// limit is the egress concurrency limit L; 0 is free-flow (never saturated).
	limit egressConcurrencyLimit
	// rate is the mean offered arrival rate in requests per second.
	rate float64
	// requests is the total offered load per iteration. requests/rate is the arrival window;
	// scenarios are sized for a ~2s window so p99.9 rests on several samples, not one.
	requests int
	// service is how long a dispatched request holds its egress slot before Release. It sets
	// the drain capacity limit/service in the saturated scenario and is unused in free-flow,
	// where Release is a no-op and dispatch latency is the whole measurement.
	service time.Duration
	seed    uint64
}

// BenchmarkFlowController_OpenLoopTail measures dispatch-latency tail under open-loop load:
// arrivals follow a seeded Poisson process with periodic bursts, launched on schedule whether
// or not earlier requests have dispatched. Closed-loop benchmarks (b.RunParallel, the matrix)
// cannot see this tail because a stalled request stops offering load, which hides queueing
// behind the stall (coordinated omission).
//
// Latency is measured from each request's intended arrival time, not from when its goroutine
// actually ran, so generator lag under load counts against the tail instead of being omitted.
// Percentiles are exact (full sort, nearest-rank) over every request in every iteration.
//
// freeflow never saturates, so its tail is enqueue-to-dispatch cost including scheduler and
// GC pauses. saturated offers 1.2x the drain capacity (limit/service), so its tail is queue
// wait under sustained overload plus burst absorption.
//
// Custom metrics (microseconds unless noted):
//   - p50-us, p95-us, p99-us, p999-us, max-us: intended-arrival to dispatch latency.
//   - errors: requests that did not dispatch (rejected, expired, or errored). Must be 0.
//   - offered-rps: requests / arrival window, for checking the offered load was as intended.
func BenchmarkFlowController_OpenLoopTail(b *testing.B) {
	// Rates stay below the single processor loop's enqueue+dispatch throughput (one dispatch
	// per enqueue arrival, plus a 1ms tick): at 2000 rps on a shared 2-CPU runner the queue
	// forms in the enqueue channel and freeflow stops being free-flow. Saturated capacity is
	// limit/service = 500 rps, offered 600 rps.
	scenarios := []openLoopScenario{
		{name: "freeflow", limit: 0, rate: 800, requests: 1600, seed: 0x5eed0001},
		{name: "saturated", limit: 2, rate: 600, requests: 1200, service: 4 * time.Millisecond, seed: 0x5eed0002},
	}
	if testing.Short() {
		// Keep the shape, shrink the window: smoke runs check the harness, not the tail.
		for i := range scenarios {
			scenarios[i].requests /= 8
		}
	}
	for _, sc := range scenarios {
		b.Run(sc.name, func(b *testing.B) { runOpenLoopTail(b, sc) })
	}
}

func runOpenLoopTail(b *testing.B, sc openLoopScenario) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fc, detector := setupBenchmarkHarness(ctx, b, 4, sc.limit, nil, nil)

	// Warm up: block on one request until it dispatches, proving the dispatch loop is live
	// before the arrival schedule starts.
	warmup := &benchRequest{key: flowcontrol.FlowKey{ID: "warmup", Priority: 0}, byteSize: 512}
	if outcome, err := fc.EnqueueAndWait(ctx, warmup); outcome != types.QueueOutcomeDispatched {
		b.Fatalf("warmup request was not dispatched: outcome=%v, err=%v", outcome, err)
	}
	detector.Release()

	schedule := openLoopSchedule(sc)

	var latencies []time.Duration
	var errors atomic.Int64
	iters := 0
	for b.Loop() {
		iters++
		lat := make([]time.Duration, sc.requests)
		var wg sync.WaitGroup
		wg.Add(sc.requests)
		start := time.Now()
		for i, offset := range schedule {
			// Sleep until the intended arrival, then launch without waiting for completion:
			// offered load must not depend on how fast earlier requests dispatch.
			if d := time.Until(start.Add(offset)); d > 0 {
				time.Sleep(d)
			}
			go func(i int, intended time.Time) {
				defer wg.Done()
				req := &benchRequest{
					key: flowcontrol.FlowKey{
						ID:       fmt.Sprintf("flow-%d", i%64),
						Priority: i % 4,
					},
					byteSize: 512 + uint64(i%16)*512,
				}
				outcome, err := fc.EnqueueAndWait(ctx, req)
				lat[i] = time.Since(intended)
				if err != nil || outcome != types.QueueOutcomeDispatched {
					errors.Add(1)
					return
				}
				if sc.service > 0 {
					// Hold the egress slot for the service time; recorded latency ends at
					// dispatch, so this shapes capacity without inflating the sample.
					time.Sleep(sc.service)
					detector.Release()
				}
			}(i, start.Add(offset))
		}
		wg.Wait()
		latencies = append(latencies, lat...)
	}

	slices.Sort(latencies)
	us := func(d time.Duration) float64 { return float64(d) / float64(time.Microsecond) }
	b.ReportMetric(us(percentile(latencies, 50)), "p50-us")
	b.ReportMetric(us(percentile(latencies, 95)), "p95-us")
	b.ReportMetric(us(percentile(latencies, 99)), "p99-us")
	b.ReportMetric(us(percentile(latencies, 99.9)), "p999-us")
	b.ReportMetric(us(latencies[len(latencies)-1]), "max-us")
	b.ReportMetric(float64(errors.Load()), "errors")
	window := schedule[len(schedule)-1].Seconds()
	if window > 0 {
		b.ReportMetric(float64(sc.requests)/window, "offered-rps")
	}
	if n := errors.Load(); n > 0 {
		b.Errorf("%d of %d requests did not dispatch", n, sc.requests*iters)
	}
}

// openLoopSchedule returns intended arrival offsets for the scenario: exponential inter-arrival
// gaps (Poisson process) at the scenario rate, with a burst of 25 simultaneous arrivals every
// 500 requests. The PCG seed is fixed per scenario, so every run offers the identical schedule.
func openLoopSchedule(sc openLoopScenario) []time.Duration {
	rng := rand.New(rand.NewPCG(sc.seed, sc.seed^0x9e3779b97f4a7c15))
	schedule := make([]time.Duration, sc.requests)
	var t float64 // seconds since start
	for i := range schedule {
		if i > 0 && i%500 >= 25 {
			// Outside a burst window, advance by an exponential gap. The first 25 arrivals of
			// each 500-block share the previous intended time, modelling a burst landing at once.
			t += rng.ExpFloat64() / sc.rate
		}
		schedule[i] = time.Duration(t * float64(time.Second))
	}
	return schedule
}

// percentile returns the nearest-rank p-th percentile of sorted samples.
func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(math.Ceil(p / 100 * float64(len(sorted))))
	if rank < 1 {
		rank = 1
	}
	if rank > len(sorted) {
		rank = len(sorted)
	}
	return sorted[rank-1]
}
