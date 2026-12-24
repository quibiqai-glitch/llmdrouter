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

// CI staging (weighted fair share, post-patch only): concurrent Pick in 2 bands + charge
// racing forced background sweeps; oracle is the race detector plus eventual
// stale removal and no leaked sweep goroutine (pruning returns to false).
func TestWFSCIContention(t *testing.T) {
	p := newPolicy(t, `{"idleTtlSeconds":0.001,"sweepSeconds":0.001}`)
	for i := 0; i < 200; i++ {
		id := fmt.Sprintf("stale-%d", i)
		p.stateFor(flowcontrol.FlowKey{ID: id}).charge(0, time.Now().Add(-time.Second))
	}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				id := fmt.Sprintf("live-%d", (g+i)%16)
				now := time.Now()
				_, err := p.Pick(context.Background(), band(queue(id, g%2, now, nil)))
				if err != nil {
					t.Error(err)
					return
				}
				p.chargeFlow(flowcontrol.FlowKey{ID: id, Priority: g % 2}, 1, time.Now())
				if i%20 == 0 {
					p.lastSweep.Store(0)
				}
			}
		}(g)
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

// Sweep-due Pick must not pay the sweep inline: stale flows are removed
// eventually by the background goroutine, fresh flows kept.
func TestWFSCIAsyncSweepEventual(t *testing.T) {
	p := newPolicy(t, `{"idleTtlSeconds":3600,"sweepSeconds":300}`)
	now := time.Now()
	for i := 0; i < 500; i++ {
		p.stateFor(flowcontrol.FlowKey{ID: fmt.Sprintf("old-%d", i)}).charge(0, now.Add(-2*time.Hour))
	}
	p.stateFor(flowcontrol.FlowKey{ID: "fresh"}).charge(0, now)
	p.lastSweep.Store(0)
	p.maybePrune(now)
	// All 500 stale entries must go, not just old-0: a Range that stopped
	// early would pass a single-key check and leak the rest.
	require.Eventually(t, func() bool {
		n := 0
		p.state.Range(func(_, _ any) bool { n++; return true })
		_, freshOK := p.state.Load(flowcontrol.FlowKey{ID: "fresh"})
		return n == 1 && freshOK && !p.pruning.Load()
	}, 5*time.Second, time.Millisecond)
}

// R1: a busy skip must not consume the sweep interval. With a sweep marked
// running, maybePrune leaves lastSweep untouched, so the first Pick after
// the sweep finishes retries immediately instead of waiting sweepSeconds.
func TestWFSBusySkipDoesNotConsumeInterval(t *testing.T) {
	p := newPolicy(t, `{"idleTtlSeconds":3600,"sweepSeconds":300}`)
	now := time.Now()
	p.stateFor(flowcontrol.FlowKey{ID: "old"}).charge(0, now.Add(-2*time.Hour))
	p.lastSweep.Store(0)
	p.pruning.Store(true) // simulate a sweep still running
	p.maybePrune(now)
	require.Equal(t, int64(0), p.lastSweep.Load(), "busy skip consumed the interval")
	p.pruning.Store(false)
	p.maybePrune(now) // retry must spawn now, not after another 300s
	require.Eventually(t, func() bool {
		_, ok := p.state.Load(flowcontrol.FlowKey{ID: "old"})
		return !ok && !p.pruning.Load()
	}, 5*time.Second, time.Millisecond)
}

// R1: once a sweep claims a flow, charge/catchUp on the claimed state refuse
// to mutate it, and chargeFlow lands the charge on a fresh state instead of
// losing it on the state being deleted.
func TestWFSClaimedFlowChargeRetriesOnFreshState(t *testing.T) {
	p := newPolicy(t, `{"idleTtlSeconds":3600,"sweepSeconds":300}`)
	now := time.Now()
	key := flowcontrol.FlowKey{ID: "returning"}
	st := p.stateFor(key)
	st.charge(900, now.Add(-2*time.Hour))
	require.True(t, st.claimIfIdle(now, time.Hour))
	if _, ok := st.tryCharge(5, now); ok {
		t.Fatal("tryCharge mutated a claimed state")
	}
	if _, _, ok := st.tryCatchUp(0, now); ok {
		t.Fatal("tryCatchUp mutated a claimed state")
	}
	vs, _ := p.chargeFlow(key, 5, now)
	require.Equal(t, 5.0, vs, "charge must land on fresh state, not the claimed 900")
	fresh, ok := p.state.Load(key)
	require.True(t, ok)
	require.NotSame(t, st, fresh.(*flowState))
	// The sweep's compare-and-delete must not remove the fresh state.
	require.False(t, p.state.CompareAndDelete(key, st))
	_, ok = p.state.Load(key)
	require.True(t, ok, "fresh state deleted by stale sweep claim")
}

// R1-deep: catchUpFlow has the same claimed-state retry as chargeFlow; a
// returning flow is raised to the floor on a fresh state, not on the
// claimed generation's 900.
func TestWFSCatchUpFlowRetriesOnFreshState(t *testing.T) {
	p := newPolicy(t, `{"idleTtlSeconds":3600,"sweepSeconds":300}`)
	now := time.Now()
	key := flowcontrol.FlowKey{ID: "returning-catchup"}
	st := p.stateFor(key)
	st.charge(900, now.Add(-2*time.Hour))
	require.True(t, st.claimIfIdle(now, time.Hour))
	vs, raised, fresh := p.catchUpFlow(key, 100, now)
	require.Equal(t, 100.0, vs)
	require.True(t, raised)
	require.NotSame(t, st, fresh)
}

// R1-deep: a publish delayed past the idle TTL must not recreate the
// series the sweep deleted. Without the identity check in publishVService
// this leaves an orphan vservice series with no state or weight series.
func TestWFSPublishAfterPruneNoOrphan(t *testing.T) {
	p := newPolicy(t, `{"idleTtlSeconds":3600,"sweepSeconds":300}`)
	now := time.Now()
	key := flowcontrol.FlowKey{ID: "orphan"}
	vs, st := p.chargeFlow(key, 42, now.Add(-2*time.Hour))
	p.publishVService(key, st, vs)
	require.Equal(t, 1, testutil.CollectAndCount(p.vserviceGauge))
	p.prune(now) // claims, deletes state and both series
	require.Equal(t, 0, testutil.CollectAndCount(p.vserviceGauge))
	require.Equal(t, 0, testutil.CollectAndCount(p.weightGauge))
	p.publishVService(key, st, vs) // the delayed publish
	require.Equal(t, 0, testutil.CollectAndCount(p.vserviceGauge), "orphan series recreated")
	require.Equal(t, 0, testutil.CollectAndCount(p.weightGauge))
}

// R1-deep: a delayed publish from a pruned generation must not overwrite
// the fresh generation's gauge, and a completion for a claimed flow lands
// on the fresh state through the real ResponseBody path.
func TestWFSStalePublishDoesNotOverwriteFresh(t *testing.T) {
	p := newPolicy(t, `{"idleTtlSeconds":3600,"sweepSeconds":300}`)
	now := time.Now()
	key := flowcontrol.FlowKey{ID: "stale-publish"}
	old := p.stateFor(key)
	old.charge(900, now.Add(-2*time.Hour))
	require.True(t, old.claimIfIdle(now, time.Hour))
	complete(p, "stale-publish", 0, 10, 0) // cost 10, weight 1, fresh state
	require.Equal(t, 10.0, testutil.ToFloat64(p.vserviceGauge.WithLabelValues("stale-publish", "0")))
	p.publishVService(key, old, 900)
	require.Equal(t, 10.0, testutil.ToFloat64(p.vserviceGauge.WithLabelValues("stale-publish", "0")),
		"pruned generation overwrote fresh gauge")
}

// R2/3: maybePrune must return while the sweep it spawned is still blocked.
// Holding gaugeMu blocks the sweep inside deleteClaimed; a synchronous
// prune on the Pick path would block here instead of returning.
func TestWFSMaybePruneReturnsWhileSweepBlocked(t *testing.T) {
	p := newPolicy(t, `{"idleTtlSeconds":3600,"sweepSeconds":300}`)
	now := time.Now()
	p.stateFor(flowcontrol.FlowKey{ID: "blocked-old"}).charge(0, now.Add(-2*time.Hour))
	p.lastSweep.Store(0)
	p.gaugeMu.Lock()
	done := make(chan struct{})
	go func() { defer close(done); p.maybePrune(now) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		p.gaugeMu.Unlock()
		t.Fatal("maybePrune blocked on the sweep: prune is synchronous on the Pick path")
	}
	p.gaugeMu.Unlock()
	require.Eventually(t, func() bool {
		_, ok := p.state.Load(flowcontrol.FlowKey{ID: "blocked-old"})
		return !ok && !p.pruning.Load()
	}, 5*time.Second, time.Millisecond)
}

// R2/3: expiry is judged when the sweep runs, not at the maybePrune
// argument. The argument here is 2h stale: judged at the argument the flow
// (touched then) is fresh and survives; judged at run time it is expired.
func TestWFSSweepJudgesExpiryAtRunTime(t *testing.T) {
	p := newPolicy(t, `{"idleTtlSeconds":3600,"sweepSeconds":300}`)
	spawnArg := time.Now().Add(-2 * time.Hour)
	p.stateFor(flowcontrol.FlowKey{ID: "just-expired"}).charge(0, spawnArg)
	p.lastSweep.Store(0)
	p.maybePrune(spawnArg)
	require.Eventually(t, func() bool {
		_, ok := p.state.Load(flowcontrol.FlowKey{ID: "just-expired"})
		return !ok && !p.pruning.Load()
	}, 5*time.Second, time.Millisecond)
}

// R2/3: claim boundary is strict (idle == TTL survives, TTL+1ns claims),
// a zero lastSeen (created, not yet read by Pick) is never claimed, and a
// second claim on the same state fails.
func TestWFSClaimBoundaryAndZeroLastSeen(t *testing.T) {
	now := time.Now()
	atTTL := &flowState{lastSeen: now.Add(-time.Hour)}
	require.False(t, atTTL.claimIfIdle(now, time.Hour), "idle exactly TTL must survive")
	require.False(t, atTTL.isPruned())
	pastTTL := &flowState{lastSeen: now.Add(-time.Hour - time.Nanosecond)}
	require.True(t, pastTTL.claimIfIdle(now, time.Hour))
	require.True(t, pastTTL.isPruned())
	require.False(t, pastTTL.claimIfIdle(now, time.Hour), "double claim")
	fresh := &flowState{}
	require.False(t, fresh.claimIfIdle(now.Add(24*time.Hour), time.Hour), "zero lastSeen claimed")
}

// R2/3: the sweep's delete step must not remove a fresh generation swapped
// in after the claim, nor its gauge series. Replacing the compare-and-
// delete in deleteClaimed with an unconditional Delete fails this.
func TestWFSDeleteClaimedKeepsFreshGeneration(t *testing.T) {
	p := newPolicy(t, `{"idleTtlSeconds":3600,"sweepSeconds":300}`)
	now := time.Now()
	key := flowcontrol.FlowKey{ID: "swapped"}
	old := p.stateFor(key)
	old.charge(900, now.Add(-2*time.Hour))
	require.True(t, old.claimIfIdle(now, time.Hour))
	vs, fresh := p.chargeFlow(key, 5, now) // helps old out, creates fresh
	p.publishVService(key, fresh, vs)
	p.deleteClaimed(key, old) // the sweep's delayed delete step
	cur, ok := p.state.Load(key)
	require.True(t, ok, "fresh state deleted by stale sweep")
	require.Same(t, fresh, cur.(*flowState))
	require.Equal(t, 5.0, testutil.ToFloat64(p.vserviceGauge.WithLabelValues("swapped", "0")))
	require.Equal(t, 1, testutil.CollectAndCount(p.weightGauge), "fresh weight series deleted")
}

// R2/3: concurrent charges on one live flow conserve exactly, and a prune
// judged at now never claims a flow being charged at now.
func TestWFSConcurrentChargeConservation(t *testing.T) {
	p := newPolicy(t, `{"idleTtlSeconds":3600,"sweepSeconds":300}`)
	key := flowcontrol.FlowKey{ID: "hot"}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 250; i++ {
				p.chargeFlow(key, 1, time.Now())
				if i%50 == 0 {
					p.prune(time.Now())
				}
			}
		}()
	}
	wg.Wait()
	vs, _ := p.chargeFlow(key, 0, time.Now())
	require.Equal(t, 2000.0, vs, "lost charge under concurrency")
}
