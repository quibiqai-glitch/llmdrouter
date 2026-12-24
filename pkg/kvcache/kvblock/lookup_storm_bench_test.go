/*
Copyright 2025 The llm-d Authors.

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

package kvblock

import (
	"context"
	"os"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Lookup storm harness: concurrent Lookup convoy p99,
// old vs patched, same job/machine serial A/B. Compiles against unpatched
// bd03302 (no new symbols). Discard logger: TRACE test logger measures zap,
// not the lock. Writer: 10k-key Add bursts (ristretto Wait convoy source).
// Reader: full-hit Lookup of 256 hot keys. Kill bar pre-registered:
// p99 improvement <5x = timing claim not proven (cap stands); race fail or
// alloc regression = kill-or-fix. 2-vCPU queue labelled: writer+reader+
// ristretto processor contend for 2 cores, so this is a relative convoy
// signal, not a production p99.

func lookup-stormStormSetup(tb testing.TB) (*CostAwareMemoryIndex, []BlockHash, PodEntry) {
	tb.Helper()
	cfg := DefaultCostAwareMemoryIndexConfig()
	cfg.Size = "64MiB"
	cfg.NumCounters = 1_000_000
	index, err := NewCostAwareMemoryIndex(cfg)
	require.NoError(tb, err)
	hot := make([]BlockHash, 256)
	for i := range hot {
		hot[i] = BlockHash(uint64(i + 1))
	}
	entry := PodEntry{PodIdentifier: "pod", DeviceTier: "gpu"}
	ctx := log.IntoContext(tb.Context(), logr.Discard())
	require.NoError(tb, index.Add(ctx, nil, hot, []PodEntry{entry}))
	return index, hot, entry
}

func lookup-stormStormWriter(index *CostAwareMemoryIndex, entry PodEntry, stop <-chan struct{}, bursts *atomic.Int64, wg *sync.WaitGroup) {
	defer wg.Done()
	ctx := log.IntoContext(context.Background(), logr.Discard())
	base := uint64(1_000_000)
	for {
		select {
		case <-stop:
			return
		default:
		}
		burst := make([]BlockHash, 10_000)
		for i := range burst {
			burst[i] = BlockHash(base + uint64(i))
		}
		base += 10_000
		_ = index.Add(ctx, nil, burst, []PodEntry{entry})
		bursts.Add(1)
	}
}

func BenchmarkLookupStormLookupDuringAddStorm(b *testing.B) {
	index, hot, entry := lookup-stormStormSetup(b)
	ctx := log.IntoContext(b.Context(), logr.Discard())
	stop := make(chan struct{})
	var bursts atomic.Int64
	var wg sync.WaitGroup
	wg.Add(1)
	go lookup-stormStormWriter(index, entry, stop, &bursts, &wg)
	lat := make([]time.Duration, 0, b.N)
	b.ResetTimer()
	for range b.N {
		start := time.Now()
		res, err := index.Lookup(ctx, hot, sets.New[string]())
		lat = append(lat, time.Since(start))
		if err != nil || len(res) != len(hot) {
			b.Fatalf("lookup err=%v hits=%d/%d (hot evicted or error; regime invalid)", err, len(res), len(hot))
		}
	}
	b.StopTimer()
	close(stop)
	wg.Wait()
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	n := len(lat)
	b.ReportMetric(float64(lat[n/2])/1e6, "p50-ms")
	b.ReportMetric(float64(lat[min(n*99/100, n-1)])/1e6, "p99-ms")
	b.ReportMetric(float64(lat[n-1])/1e6, "max-ms")
	b.ReportMetric(float64(bursts.Load()), "bursts")
}

func TestLookupStormLookupLatencyDuringAddStorm(t *testing.T) {
	if os.Getenv("CAT04_STORM") != "1" {
		t.Skip("set CAT04_STORM=1")
	}
	budgetS, _ := strconv.Atoi(os.Getenv("CAT04_STORM_BUDGET_S"))
	if budgetS <= 0 {
		budgetS = 45
	}
	maxSamples, _ := strconv.Atoi(os.Getenv("CAT04_STORM_SAMPLES"))
	if maxSamples <= 0 {
		maxSamples = 300
	}
	index, hot, entry := lookup-stormStormSetup(t)
	ctx := log.IntoContext(t.Context(), logr.Discard())
	stop := make(chan struct{})
	var bursts atomic.Int64
	var wg sync.WaitGroup
	wg.Add(1)
	go lookup-stormStormWriter(index, entry, stop, &bursts, &wg)
	lat := make([]time.Duration, 0, maxSamples)
	deadline := time.Now().Add(time.Duration(budgetS) * time.Second)
	for len(lat) < maxSamples && time.Now().Before(deadline) {
		start := time.Now()
		res, err := index.Lookup(ctx, hot, sets.New[string]())
		lat = append(lat, time.Since(start))
		require.NoError(t, err)
		require.Len(t, res, len(hot), "hot evicted mid-storm; regime invalid")
	}
	close(stop)
	wg.Wait()
	require.GreaterOrEqual(t, len(lat), 50, "too few samples for p99")
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	n := len(lat)
	t.Logf("storm regime: logger=discard hot=256 writer=10000-key bursts burstsDone=%d samples=%d/%d budget=%ds truncated=%t p50=%s p99=%s max=%s",
		bursts.Load(), n, maxSamples, budgetS, n < maxSamples, lat[n/2], lat[min(n*99/100, n-1)], lat[n-1])
}
