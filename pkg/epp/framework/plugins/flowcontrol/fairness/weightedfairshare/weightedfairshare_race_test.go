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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/llm-d/llm-d-router/pkg/epp/framework/interface/flowcontrol"
)

func requirePruned(t *testing.T, p *weightedFairShare, key flowcontrol.FlowKey) {
	t.Helper()
	require.Eventually(t, func() bool {
		_, ok := p.state.Load(key)
		return !ok && !p.pruning.Load()
	}, 5*time.Second, time.Millisecond)
}

func TestMaybePruneRunsInBackground(t *testing.T) {
	p := newPolicy(t, `{"idleTtlSeconds":3600,"sweepSeconds":300}`)
	spawnTime := time.Now().Add(-2 * time.Hour)
	key := flowcontrol.FlowKey{ID: "old"}
	p.stateFor(key).charge(0, spawnTime)
	p.stateFor(flowcontrol.FlowKey{ID: "fresh"}).charge(0, time.Now())

	// A running sweep does not consume the next sweep interval.
	p.pruning.Store(true)
	p.maybePrune(spawnTime)
	require.Zero(t, p.lastSweep.Load())
	p.pruning.Store(false)

	// Holding gaugeMu blocks the sweep; maybePrune must still return.
	// Expiry uses the time the sweep runs, not spawnTime.
	p.gaugeMu.Lock()
	done := make(chan struct{})
	go func() { defer close(done); p.maybePrune(spawnTime) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		p.gaugeMu.Unlock()
		t.Fatal("maybePrune blocked on the background sweep")
	}
	p.gaugeMu.Unlock()

	requirePruned(t, p, key)
	_, ok := p.state.Load(flowcontrol.FlowKey{ID: "fresh"})
	require.True(t, ok)
}

func TestClaimedFlowRetriesOnFreshState(t *testing.T) {
	p := newPolicy(t, `{"idleTtlSeconds":3600,"sweepSeconds":300}`)
	now := time.Now()
	key := flowcontrol.FlowKey{ID: "returning"}
	old := p.stateFor(key)
	old.charge(900, now.Add(-2*time.Hour))
	require.True(t, old.claimIfIdle(now, time.Hour))
	_, chargeOK := old.tryCharge(5, now)
	require.False(t, chargeOK)
	_, _, catchUpOK := old.tryCatchUp(0, now)
	require.False(t, catchUpOK)

	vs, fresh := p.chargeFlow(key, 5, now)
	require.Equal(t, 5.0, vs)
	require.NotSame(t, old, fresh)
	p.publishVService(key, fresh, vs)
	p.publishVService(key, old, 900)
	p.deleteClaimed(key, old)

	cur, ok := p.state.Load(key)
	require.True(t, ok)
	require.Same(t, fresh, cur.(*flowState))
	require.Equal(t, 5.0, testutil.ToFloat64(p.vserviceGauge.WithLabelValues(key.ID, "0")))
	require.Equal(t, 1, testutil.CollectAndCount(p.weightGauge))

	catchUpKey := flowcontrol.FlowKey{ID: "returning-catchup"}
	claimed := p.stateFor(catchUpKey)
	claimed.charge(900, now.Add(-2*time.Hour))
	require.True(t, claimed.claimIfIdle(now, time.Hour))
	vs, raised, fresh := p.catchUpFlow(catchUpKey, 100, now)
	require.Equal(t, 100.0, vs)
	require.True(t, raised)
	require.NotSame(t, claimed, fresh)
}

func TestPublishAfterPruneDoesNotRecreateSeries(t *testing.T) {
	p := newPolicy(t, `{"idleTtlSeconds":3600,"sweepSeconds":300}`)
	now := time.Now()
	key := flowcontrol.FlowKey{ID: "orphan"}
	vs, st := p.chargeFlow(key, 42, now.Add(-2*time.Hour))
	p.publishVService(key, st, vs)
	p.prune(now)
	require.Zero(t, testutil.CollectAndCount(p.vserviceGauge))
	require.Zero(t, testutil.CollectAndCount(p.weightGauge))

	p.publishVService(key, st, vs)
	require.Zero(t, testutil.CollectAndCount(p.vserviceGauge))
	require.Zero(t, testutil.CollectAndCount(p.weightGauge))
}

func TestClaimIfIdleBoundary(t *testing.T) {
	now := time.Now()
	atTTL := &flowState{lastSeen: now.Add(-time.Hour)}
	require.False(t, atTTL.claimIfIdle(now, time.Hour))
	pastTTL := &flowState{lastSeen: now.Add(-time.Hour - time.Nanosecond)}
	require.True(t, pastTTL.claimIfIdle(now, time.Hour))
	require.False(t, pastTTL.claimIfIdle(now, time.Hour))
	require.False(t, (&flowState{}).claimIfIdle(now.Add(24*time.Hour), time.Hour))
}

func TestConcurrentPickChargeAndPrune(t *testing.T) {
	p := newPolicy(t, `{"idleTtlSeconds":0.001,"sweepSeconds":0.001}`)
	for i := range 50 {
		p.stateFor(flowcontrol.FlowKey{ID: fmt.Sprintf("stale-%d", i)}).
			charge(0, time.Now().Add(-time.Second))
	}
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 100 {
				id := fmt.Sprintf("live-%d", (g+i)%8)
				_, err := p.Pick(context.Background(), band(queue(id, g%2, time.Now(), nil)))
				if err != nil {
					t.Error(err)
					return
				}
				p.chargeFlow(flowcontrol.FlowKey{ID: id, Priority: g % 2}, 1, time.Now())
			}
		}()
	}
	wg.Wait()
	p.lastSweep.Store(0)
	_, err := p.Pick(context.Background(), band(queue("final", 0, time.Now(), nil)))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		stale := 0
		p.state.Range(func(k, _ any) bool {
			if fk, ok := k.(flowcontrol.FlowKey); ok && strings.HasPrefix(fk.ID, "stale-") {
				stale++
			}
			return true
		})
		return stale == 0 && !p.pruning.Load()
	}, 5*time.Second, time.Millisecond)
}
