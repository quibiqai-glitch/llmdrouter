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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	attrconcurrency "github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/datalayer/attribute/concurrency"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/datalayer/cross_plugin/internal/crossreplica"
)

// Allocation benchmarks for the steady-state paths that run on every refresh
// tick even when nothing changed: unchanged peer refreshes under recvMu,
// SetBatch unchanged republication, heartbeat encoding, no-op expiry, and
// aggregate refresh. All in-process: the syncer is never Started, so no
// sockets or goroutines are involved. Heartbeat therefore measures the
// encode+enqueue core with zero links (v1 gob path); the socket write is
// the stream sender's, not this path's.

var allocBenchSink any

type allocBenchFixture struct {
	syncer *P2PSyncer
	loads  *loads
	spec   fwkdl.CrossReplicaSpec
	ids    []string
	raw    []byte
	now    time.Time
}

// newAllocBenchFixture returns a syncer that has published endpoints local
// values (registering the spec and cache entries apply requires) but has no
// peer links.
func newAllocBenchFixture(tb testing.TB, endpoints int) *allocBenchFixture {
	tb.Helper()
	s := newP2PSyncer(context.Background(), "p2p", "a", "", "", 30*time.Second, 10*time.Second)
	loads := newLoads()
	ids := make([]string, endpoints)
	for i := range ids {
		ids[i] = fmt.Sprintf("vortex/backend-rank-%d", i)
		loads.set(ids[i], 5)
	}
	spec := loads.spec()
	require.Empty(tb, s.SetBatch(context.Background(), spec, ids, time.Second))
	raw, err := crossreplica.EncodeValue(&attrconcurrency.InFlightLoad{Requests: 5})
	require.NoError(tb, err)
	return &allocBenchFixture{syncer: s, loads: loads, spec: spec, ids: ids, raw: raw, now: time.Now()}
}

// applyFromPeers stores the same value from peers replicas for ids[0].
func (f *allocBenchFixture) applyFromPeers() {
	peers := 8
	for p := range peers {
		f.syncer.apply(testStateKey, envelope{
			Replica: fmt.Sprintf("peer-%d", p),
			Values:  map[string][]byte{f.ids[0]: f.raw},
		}, f.now)
	}
}

// BenchmarkApplyUnchangedRefresh re-applies one peer envelope whose values
// are byte-identical to what is stored: the recvMu hot path on every refresh.
func BenchmarkApplyUnchangedRefresh(b *testing.B) {
	f := newAllocBenchFixture(b, 32)
	values := make(map[string][]byte, len(f.ids))
	for _, id := range f.ids {
		values[id] = f.raw
	}
	env := envelope{Replica: "peer-0", Values: values}
	f.syncer.apply(testStateKey, env, f.now)
	b.ReportAllocs()
	for b.Loop() {
		f.syncer.apply(testStateKey, env, f.now)
	}
}

// BenchmarkSetBatchUnchanged republishes unchanged local values inside the
// refresh interval: every value is read and compared against the clone of
// the last sent value, so nothing is encoded or sent.
func BenchmarkSetBatchUnchanged(b *testing.B) {
	f := newAllocBenchFixture(b, 32)
	b.Run("endpoints=32", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			allocBenchSink = f.syncer.SetBatch(context.Background(), f.spec, f.ids, time.Second)
		}
	})
}

// BenchmarkSetBatchChanged is the negative control for
// BenchmarkSetBatchUnchanged: every value changes on every cycle, so the
// unchanged check must not add material cost to the encode-and-send path.
func BenchmarkSetBatchChanged(b *testing.B) {
	benchmarkSetBatchChurn(b, 32)
}

// BenchmarkSetBatchMixed changes half the endpoints per cycle.
func BenchmarkSetBatchMixed(b *testing.B) {
	benchmarkSetBatchChurn(b, 16)
}

func benchmarkSetBatchChurn(b *testing.B, changing int) {
	b.Helper()
	f := newAllocBenchFixture(b, 32)
	b.Run(fmt.Sprintf("endpoints=32/changing=%d", changing), func(b *testing.B) {
		b.ReportAllocs()
		requests := int64(5)
		for b.Loop() {
			b.StopTimer()
			requests = 11 - requests
			for _, id := range f.ids[:changing] {
				f.loads.set(id, requests)
			}
			b.StartTimer()
			allocBenchSink = f.syncer.SetBatch(context.Background(), f.spec, f.ids, time.Second)
		}
	})
}

// TestSentCloneRetention bounds what the unchanged check retains: one clone
// and one encoded copy per endpoint and spec.
func TestSentCloneRetention(t *testing.T) {
	f := newAllocBenchFixture(t, 32)
	// One unchanged republication establishes the retained clones.
	require.Empty(t, f.syncer.SetBatch(context.Background(), f.spec, f.ids, time.Second))
	sent := f.syncer.sent[testStateKey]
	require.Len(t, sent, 32)
	dataBytes := 0
	for _, prev := range sent {
		require.NotNil(t, prev.value, "every sent value keeps its clone")
		require.NotEmpty(t, prev.data, "every sent value keeps its encoded copy for the byte-compare fallback")
		dataBytes += len(prev.data)
	}
	t.Logf("retained clones=32 encodedBytes=%d perEndpoint=%d", dataBytes, dataBytes/32)
	require.Less(t, dataBytes, 32*256)
}

// BenchmarkSendHeartbeat encodes and enqueues a heartbeat with no links:
// the per-refresh-interval cost paid even with nothing to say.
func BenchmarkSendHeartbeat(b *testing.B) {
	f := newAllocBenchFixture(b, 1)
	b.ReportAllocs()
	for b.Loop() {
		f.syncer.sendHeartbeat()
	}
}

// BenchmarkExpireNoop runs expiry when nothing has expired: the maintenance
// tick cost, including the retained-peer map allocated per call.
func BenchmarkExpireNoop(b *testing.B) {
	f := newAllocBenchFixture(b, 1)
	f.applyFromPeers()
	b.Run("peers=8", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			f.syncer.expire(f.now)
		}
	})
}

// BenchmarkRefreshAggregate recomputes one endpoint's peer aggregate from
// the stored peer values, as apply does for every changed endpoint.
func BenchmarkRefreshAggregate(b *testing.B) {
	f := newAllocBenchFixture(b, 1)
	f.applyFromPeers()
	b.Run("peers=8", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			f.syncer.recvMu.Lock()
			f.syncer.refreshAggregateLocked(testStateKey, f.ids[0])
			f.syncer.recvMu.Unlock()
		}
	})
}

// Allocation budgets: ceilings are the measured steady-state allocs/op plus
// small headroom for toolchain variation. Measured values: apply unchanged
// refresh 0, SetBatch unchanged 34 for 32 endpoints (one Read allocation
// per endpoint plus the failures map and recent-values slice; unchanged
// values are recognised against the clone of the last sent value, so
// nothing is encoded), heartbeat 23, expire no-op 0, aggregate
// refresh 12 for 8 peers. A failure means a refresh, heartbeat, or expiry
// path started allocating more per tick; fix the allocation or re-measure
// and justify the new ceiling in the commit.
func TestAllocBudgets(t *testing.T) {
	assertBudget := func(t *testing.T, ceiling, allocs float64) {
		t.Helper()
		t.Logf("allocs/op=%.1f ceiling=%.1f", allocs, ceiling)
		require.LessOrEqual(t, allocs, ceiling)
	}

	t.Run("apply_unchanged_refresh_endpoints32", func(t *testing.T) {
		f := newAllocBenchFixture(t, 32)
		values := make(map[string][]byte, len(f.ids))
		for _, id := range f.ids {
			values[id] = f.raw
		}
		env := envelope{Replica: "peer-0", Values: values}
		f.syncer.apply(testStateKey, env, f.now)
		assertBudget(t, 2, testing.AllocsPerRun(50, func() {
			f.syncer.apply(testStateKey, env, f.now)
		}))
	})

	t.Run("setbatch_unchanged_endpoints32", func(t *testing.T) {
		f := newAllocBenchFixture(t, 32)
		assertBudget(t, setBatchAllocCeiling, testing.AllocsPerRun(50, func() {
			allocBenchSink = f.syncer.SetBatch(context.Background(), f.spec, f.ids, time.Second)
		}))
	})

	t.Run("send_heartbeat_no_links", func(t *testing.T) {
		f := newAllocBenchFixture(t, 1)
		assertBudget(t, heartbeatAllocCeiling, testing.AllocsPerRun(50, func() {
			f.syncer.sendHeartbeat()
		}))
	})

	t.Run("expire_noop_peers8", func(t *testing.T) {
		f := newAllocBenchFixture(t, 1)
		f.applyFromPeers()
		assertBudget(t, 2, testing.AllocsPerRun(50, func() {
			f.syncer.expire(f.now)
		}))
	})

	t.Run("refresh_aggregate_peers8", func(t *testing.T) {
		f := newAllocBenchFixture(t, 1)
		f.applyFromPeers()
		assertBudget(t, 14, testing.AllocsPerRun(50, func() {
			f.syncer.recvMu.Lock()
			f.syncer.refreshAggregateLocked(testStateKey, f.ids[0])
			f.syncer.recvMu.Unlock()
		}))
	})
}

// bandShapedValue mirrors the small all-integer snapshot values some
// contributors publish (two uint64 counters), so the unchanged and
// changed rows below price a small value next to the larger in-flight
// load fixture above.
type bandShapedValue struct {
	Queued uint64
	Bytes  uint64
}

func (v *bandShapedValue) Clone() fwkdl.Cloneable {
	cp := *v
	return &cp
}

func benchmarkSetBatchBandShaped(b *testing.B, changing int) {
	b.Helper()
	s := newP2PSyncer(context.Background(), "p2p", "a", "", "", 30*time.Second, 10*time.Second)
	ids := make([]string, 32)
	values := make(map[string]uint64, len(ids))
	for i := range ids {
		ids[i] = fmt.Sprintf("vortex/backend-rank-%d", i)
		values[ids[i]] = 5
	}
	spec := fwkdl.CrossReplicaSpec{
		StateKey: testStateKey,
		Read: func(endpointID string) fwkdl.Cloneable {
			return &bandShapedValue{Queued: values[endpointID], Bytes: 100}
		},
		Aggregate: func(vals []any) any {
			total := &bandShapedValue{}
			for _, v := range vals {
				if band, ok := v.(*bandShapedValue); ok {
					total.Queued += band.Queued
					total.Bytes += band.Bytes
				}
			}
			return total
		},
	}
	require.Empty(b, s.SetBatch(context.Background(), spec, ids, time.Second))
	b.Run(fmt.Sprintf("endpoints=32/changing=%d", changing), func(b *testing.B) {
		b.ReportAllocs()
		queued := uint64(5)
		for b.Loop() {
			if changing > 0 {
				b.StopTimer()
				queued = 11 - queued
				for _, id := range ids[:changing] {
					values[id] = queued
				}
				b.StartTimer()
			}
			allocBenchSink = s.SetBatch(context.Background(), spec, ids, time.Second)
		}
	})
}

// BenchmarkSetBatchUnchangedBandShaped republishes unchanged small
// integer values: nothing is encoded or sent.
func BenchmarkSetBatchUnchangedBandShaped(b *testing.B) {
	benchmarkSetBatchBandShaped(b, 0)
}

// BenchmarkSetBatchChangedBandShaped changes every small integer value
// on every cycle, pricing the unchanged check and clone retention on
// the encode-and-send path for a small value.
func BenchmarkSetBatchChangedBandShaped(b *testing.B) {
	benchmarkSetBatchBandShaped(b, 32)
}
