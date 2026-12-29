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
// SetBatch encode-before-compare, heartbeat encoding, no-op expiry, and
// aggregate refresh. All in-process: the syncer is never Started, so no
// sockets or goroutines are involved. Heartbeat therefore measures the
// encode+enqueue core with zero links (v1 gob path); the socket write is
// the stream sender's, not this path's.

var allocBenchSink any

type allocBenchFixture struct {
	syncer *P2PSyncer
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
	return &allocBenchFixture{syncer: s, spec: spec, ids: ids, raw: raw, now: time.Now()}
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
// refresh interval: every value is read and encoded before the byte
// comparison decides nothing is sent.
func BenchmarkSetBatchUnchanged(b *testing.B) {
	f := newAllocBenchFixture(b, 32)
	b.Run("endpoints=32", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			allocBenchSink = f.syncer.SetBatch(context.Background(), f.spec, f.ids, time.Second)
		}
	})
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

// BenchmarkExpireNoopLarge runs expiry over many endpoints and peers when
// nothing has expired: the maintenance tick runs every 50ms while values
// live for stateTTL (2s by default) and refresh far more often, so almost
// every tick is this no-op scan under recvMu.
func BenchmarkExpireNoopLarge(b *testing.B) {
	f := newAllocBenchFixture(b, 512)
	values := make(map[string][]byte, len(f.ids))
	for _, id := range f.ids {
		values[id] = f.raw
	}
	for peer := range 8 {
		f.syncer.apply(testStateKey, envelope{
			Replica: fmt.Sprintf("peer-%d", peer),
			Values:  values,
		}, f.now)
	}
	b.ReportAllocs()
	for b.Loop() {
		f.syncer.expire(f.now)
	}
}

// TestExpireWatermarkExact pins that skipping scans before the earliest
// deadline changes nothing: values survive until their TTL and are removed
// by the first expire after it, and a later insert with a sooner deadline
// is not hidden by an earlier watermark.
func TestExpireWatermarkExact(t *testing.T) {
	f := newAllocBenchFixture(t, 1)
	f.applyFromPeers()
	ttl := f.syncer.specs[testStateKey].ttl
	f.syncer.expire(f.now.Add(ttl - time.Millisecond))
	require.Len(t, f.syncer.received[testStateKey][f.ids[0]].byReplica, 8)
	f.syncer.expire(f.now.Add(ttl + time.Millisecond))
	require.Empty(t, f.syncer.received[testStateKey][f.ids[0]].byReplica)
	require.Empty(t, f.syncer.peers)
}

// TestExpireWatermarkSoonerDeadlineInsert pins that an insert whose deadline
// is sooner than the current watermark lowers it. A retained peer's
// long-TTL value sets the watermark far out (the peer itself is excluded
// while retained); a short-TTL value then inserted by that existing peer
// must still expire at its own deadline, not the long one.
func TestExpireWatermarkSoonerDeadlineInsert(t *testing.T) {
	f := newAllocBenchFixture(t, 1)
	longKey := fwkdl.StateKey("inflight:long")
	longSpec := f.spec
	longSpec.StateKey = longKey
	longSpec.StateTTL = 2 * time.Minute
	require.Empty(t, f.syncer.SetBatch(context.Background(), longSpec, f.ids, time.Second))
	f.syncer.apply(longKey, envelope{
		Replica: "peer-0",
		Values:  map[string][]byte{f.ids[0]: f.raw},
	}, f.now)
	// Past stateTTL the peer is retained by its long-TTL value, so the scan
	// notes only that value's deadline: the watermark is far in the future.
	insertAt := f.now.Add(f.syncer.stateTTL + time.Second)
	f.syncer.expire(insertAt)
	require.True(t, f.syncer.nextExpire.Equal(f.now.Add(longSpec.StateTTL)))
	// A changed short-TTL value from the existing peer (no peer-creation
	// note) has a sooner deadline and must lower the watermark.
	changed, err := crossreplica.EncodeValue(&attrconcurrency.InFlightLoad{Requests: 6})
	require.NoError(t, err)
	f.syncer.apply(testStateKey, envelope{
		Replica: "peer-0",
		Values:  map[string][]byte{f.ids[0]: changed},
	}, insertAt)
	shortTTL := f.syncer.specs[testStateKey].ttl
	require.True(t, f.syncer.nextExpire.Equal(insertAt.Add(shortTTL)))
	f.syncer.expire(insertAt.Add(shortTTL + time.Second))
	require.Empty(t, f.syncer.received[testStateKey][f.ids[0]].byReplica)
	require.Len(t, f.syncer.received[longKey][f.ids[0]].byReplica, 1)
	f.syncer.expire(f.now.Add(longSpec.StateTTL + time.Second))
	require.Empty(t, f.syncer.received[longKey][f.ids[0]].byReplica)
	require.Empty(t, f.syncer.peers)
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
// refresh 0, SetBatch unchanged 611 for 32 endpoints (read and encode run
// before the byte comparison), heartbeat 23, expire no-op 0, aggregate
// refresh 12 for 8 peers. Race instrumentation raises the SetBatch and
// heartbeat floors deterministically, so those two ceilings are defined
// per build mode in alloc_budget_race_test.go and
// alloc_budget_norace_test.go. A failure means a refresh, heartbeat, or
// expiry path started allocating more per tick; fix the allocation or
// re-measure and justify the new ceiling in the commit.
func TestAllocBudgets(t *testing.T) {
	// minAllocs: AllocsPerRun is polluted by parallel package tests;
	// min of 5 measurements is the deterministic floor.
	minAllocs := func(runs int, fn func()) float64 {
		best := testing.AllocsPerRun(runs, fn)
		for i := 0; i < 4; i++ {
			if v := testing.AllocsPerRun(runs, fn); v < best {
				best = v
			}
		}
		return best
	}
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
		assertBudget(t, 2, minAllocs(50, func() {
			f.syncer.apply(testStateKey, env, f.now)
		}))
	})

	t.Run("setbatch_unchanged_endpoints32", func(t *testing.T) {
		f := newAllocBenchFixture(t, 32)
		assertBudget(t, setBatchAllocCeiling, minAllocs(50, func() {
			allocBenchSink = f.syncer.SetBatch(context.Background(), f.spec, f.ids, time.Second)
		}))
	})

	t.Run("send_heartbeat_no_links", func(t *testing.T) {
		f := newAllocBenchFixture(t, 1)
		assertBudget(t, heartbeatAllocCeiling, minAllocs(50, func() {
			f.syncer.sendHeartbeat()
		}))
	})

	t.Run("expire_noop_peers8", func(t *testing.T) {
		f := newAllocBenchFixture(t, 1)
		f.applyFromPeers()
		assertBudget(t, 2, minAllocs(50, func() {
			f.syncer.expire(f.now)
		}))
	})

	t.Run("refresh_aggregate_peers8", func(t *testing.T) {
		f := newAllocBenchFixture(t, 1)
		f.applyFromPeers()
		assertBudget(t, 14, minAllocs(50, func() {
			f.syncer.recvMu.Lock()
			f.syncer.refreshAggregateLocked(testStateKey, f.ids[0])
			f.syncer.recvMu.Unlock()
		}))
	})
}

// TestExpireWatermarkRetainedPeerAfterDelete pins that removing the value
// retaining a silent peer forces an expiry scan: the peer is deletable at
// once, not at the removed value's far deadline, and an insert after the
// removal cannot raise the watermark past that scan.
func TestExpireWatermarkRetainedPeerAfterDelete(t *testing.T) {
	f := newAllocBenchFixture(t, 1)
	longKey := fwkdl.StateKey("inflight:long")
	longSpec := f.spec
	longSpec.StateKey = longKey
	longSpec.StateTTL = 2 * time.Minute
	require.Empty(t, f.syncer.SetBatch(context.Background(), longSpec, f.ids, time.Second))
	f.syncer.apply(longKey, envelope{
		Replica: "peer-0",
		Values:  map[string][]byte{f.ids[0]: f.raw},
	}, f.now)
	deleteAt := f.now.Add(f.syncer.stateTTL + time.Second)
	f.syncer.expire(deleteAt)
	require.Len(t, f.syncer.peers, 1)
	require.NoError(t, f.syncer.Delete(context.Background(), longKey, f.ids[0]))
	f.syncer.apply(testStateKey, envelope{
		Replica: "peer-1",
		Values:  map[string][]byte{f.ids[0]: f.raw},
	}, deleteAt)
	f.syncer.expire(deleteAt.Add(time.Second))
	require.NotContains(t, f.syncer.peers, "peer-0")
	require.Contains(t, f.syncer.peers, "peer-1")
}

// TestExpireWatermarkInsertAfterEviction pins the eviction removal site: a
// silent peer retained only by an evicted value is deletable at the next
// expire, even when an insert after the eviction notes a far deadline.
func TestExpireWatermarkInsertAfterEviction(t *testing.T) {
	f := newAllocBenchFixture(t, 3)
	longKey := fwkdl.StateKey("inflight:long")
	longSpec := f.spec
	longSpec.StateKey = longKey
	longSpec.StateTTL = 2 * time.Minute
	require.Empty(t, f.syncer.SetBatch(context.Background(), longSpec, f.ids, time.Second))
	f.syncer.apply(longKey, envelope{
		Replica: "peer-0",
		Values:  map[string][]byte{f.ids[0]: f.raw},
	}, f.now)
	evictAt := f.now.Add(f.syncer.stateTTL + time.Second)
	f.syncer.expire(evictAt)
	require.Len(t, f.syncer.peers, 1)
	f.syncer.maxEntriesPerKey = 1
	f.syncer.apply(longKey, envelope{
		Replica: "peer-1",
		Values:  map[string][]byte{f.ids[1]: f.raw, f.ids[2]: f.raw},
	}, evictAt)
	require.Len(t, f.syncer.received[longKey], 1)
	require.Contains(t, f.syncer.received[longKey], f.ids[2])
	f.syncer.apply(longKey, envelope{
		Replica: "peer-2",
		Values:  map[string][]byte{f.ids[2]: f.raw},
	}, evictAt)
	f.syncer.expire(evictAt.Add(time.Second))
	require.NotContains(t, f.syncer.peers, "peer-0")
	require.Contains(t, f.syncer.peers, "peer-1")
	require.Contains(t, f.syncer.peers, "peer-2")
}

// TestExpireWatermarkInsertAfterPeerDelete pins the peer-delete removal
// site: a value expiring soon still expires on time when a far-deadline
// insert lands after an unrelated peer delete.
func TestExpireWatermarkInsertAfterPeerDelete(t *testing.T) {
	f := newAllocBenchFixture(t, 2)
	longKey := fwkdl.StateKey("inflight:long")
	longSpec := f.spec
	longSpec.StateKey = longKey
	longSpec.StateTTL = 2 * time.Minute
	require.Empty(t, f.syncer.SetBatch(context.Background(), longSpec, f.ids, time.Second))
	f.syncer.apply(testStateKey, envelope{
		Replica: "peer-0",
		Values:  map[string][]byte{f.ids[0]: f.raw},
	}, f.now)
	deleteAt := f.now.Add(10 * time.Second)
	f.syncer.apply(testStateKey, envelope{
		Replica: "peer-1",
		Values:  map[string][]byte{f.ids[1]: f.raw},
	}, deleteAt)
	f.syncer.apply(testStateKey, envelope{
		Replica: "peer-1",
		Deleted: []string{f.ids[1]},
	}, deleteAt)
	f.syncer.apply(longKey, envelope{
		Replica: "peer-2",
		Values:  map[string][]byte{f.ids[1]: f.raw},
	}, deleteAt)
	ttl := f.syncer.specs[testStateKey].ttl
	f.syncer.expire(f.now.Add(ttl + time.Second))
	require.Empty(t, f.syncer.received[testStateKey][f.ids[0]].byReplica)
	require.Len(t, f.syncer.received[longKey][f.ids[1]].byReplica, 1)
}

// TestExpireWatermarkInsertAfterSequencedClear pins the sequenced-epoch
// clear removal site, reached here through limit rejection: a value
// expiring soon still expires on time when a far-deadline insert lands
// after the clear.
func TestExpireWatermarkInsertAfterSequencedClear(t *testing.T) {
	f := newAllocBenchFixture(t, 2)
	longKey := fwkdl.StateKey("inflight:long")
	longSpec := f.spec
	longSpec.StateKey = longKey
	longSpec.StateTTL = 2 * time.Minute
	require.Empty(t, f.syncer.SetBatch(context.Background(), longSpec, f.ids, time.Second))
	f.syncer.apply(testStateKey, envelope{
		Replica: "peer-0",
		Values:  map[string][]byte{f.ids[0]: f.raw},
	}, f.now)
	clearAt := f.now.Add(10 * time.Second)
	rv := &receivedValue{value: &attrconcurrency.InFlightLoad{}, receivedAt: f.now, seq: &sequencedState{epoch: 7}}
	f.syncer.recvMu.Lock()
	f.syncer.rejectSequencedEpochLocked("peer-1", rv, testStateKey, f.ids[1], dropSequenceWindow, clearAt)
	f.syncer.recvMu.Unlock()
	f.syncer.apply(longKey, envelope{
		Replica: "peer-2",
		Values:  map[string][]byte{f.ids[1]: f.raw},
	}, clearAt)
	ttl := f.syncer.specs[testStateKey].ttl
	f.syncer.expire(f.now.Add(ttl + time.Second))
	require.Empty(t, f.syncer.received[testStateKey][f.ids[0]].byReplica)
	require.Len(t, f.syncer.received[longKey][f.ids[1]].byReplica, 1)
}
