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

// snapshotReconnectEnvs returns a fixture where seven peers already hold
// values for every endpoint, plus two alternating snapshots from an eighth
// peer in which every endpoint value changed. Applying either snapshot after
// the other is the apply shape after a peer restarts with a new replica ID
// or a partition outlasts the state TTL: the unchanged-value check cannot
// fire, so every endpoint is decoded, stored, and its aggregate refreshed.
func snapshotReconnectEnvs(tb testing.TB, endpoints int) (*allocBenchFixture, [2]envelope) {
	tb.Helper()
	f := newAllocBenchFixture(tb, endpoints)
	values := make(map[string][]byte, len(f.ids))
	for _, id := range f.ids {
		values[id] = f.raw
	}
	for p := range 7 {
		f.syncer.apply(testStateKey, envelope{
			Replica: fmt.Sprintf("peer-%d", p),
			Values:  values,
		}, f.now)
	}
	rawAlt, err := crossreplica.EncodeValue(&attrconcurrency.InFlightLoad{Requests: 6})
	require.NoError(tb, err)
	alt := make(map[string][]byte, len(f.ids))
	for _, id := range f.ids {
		alt[id] = rawAlt
	}
	envs := [2]envelope{
		{Replica: "peer-7", Values: values},
		{Replica: "peer-7", Values: alt},
	}
	f.syncer.apply(testStateKey, envs[0], f.now)
	return f, envs
}

// BenchmarkApplySnapshotReconnect applies one changed peer snapshot over
// every endpoint, as on reconnect. Alternating two payloads keeps every
// iteration on the changed path without growing the peer or endpoint sets.
func BenchmarkApplySnapshotReconnect(b *testing.B) {
	for _, endpoints := range []int{32, 512} {
		b.Run(fmt.Sprintf("endpoints=%d/peers=8", endpoints), func(b *testing.B) {
			f, envs := snapshotReconnectEnvs(b, endpoints)
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				i++
				f.syncer.apply(testStateKey, envs[i%2], f.now)
			}
		})
	}
}

// Allocation budgets: ceilings are the measured steady-state allocs/op plus
// small headroom for toolchain variation. Measured values: apply unchanged
// refresh 0, SetBatch unchanged 611 for 32 endpoints (read and encode run
// before the byte comparison), heartbeat 23, expire no-op 0, aggregate
// refresh 12 for 8 peers, changed snapshot apply 5793 for 32 endpoints and
// 92677 for 512 endpoints with 8 peers (181 allocs per endpoint, dominated
// by per-value decoding). A failure means a refresh, heartbeat, or expiry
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
		assertBudget(t, 640, testing.AllocsPerRun(50, func() {
			allocBenchSink = f.syncer.SetBatch(context.Background(), f.spec, f.ids, time.Second)
		}))
	})

	t.Run("send_heartbeat_no_links", func(t *testing.T) {
		f := newAllocBenchFixture(t, 1)
		assertBudget(t, 26, testing.AllocsPerRun(50, func() {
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
	t.Run("apply_snapshot_reconnect_endpoints32_peers8", func(t *testing.T) {
		f, envs := snapshotReconnectEnvs(t, 32)
		i := 0
		assertBudget(t, 6100, testing.AllocsPerRun(20, func() {
			i++
			f.syncer.apply(testStateKey, envs[i%2], f.now)
		}))
	})

	t.Run("apply_snapshot_reconnect_endpoints512_peers8", func(t *testing.T) {
		f, envs := snapshotReconnectEnvs(t, 512)
		i := 0
		assertBudget(t, 97500, testing.AllocsPerRun(20, func() {
			i++
			f.syncer.apply(testStateKey, envs[i%2], f.now)
		}))
	})
}
