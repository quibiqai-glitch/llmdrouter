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

package metrics

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
)

// pluginLatencyCountSum reads the live histogram series for one key.
func pluginLatencyCountSum(t *testing.T, extensionPoint, pluginType, pluginName string) (uint64, float64) {
	t.Helper()
	observer := llmdPluginProcessingLatencies.WithLabelValues(extensionPoint, pluginType, pluginName)
	metric, ok := observer.(prometheus.Metric)
	require.True(t, ok, "plugin latency observer must be a metric")
	var dtoMetric dto.Metric
	require.NoError(t, metric.Write(&dtoMetric))
	histogram := dtoMetric.GetHistogram()
	return histogram.GetSampleCount(), histogram.GetSampleSum()
}

func TestRecordPluginProcessingLatencyCacheParity(t *testing.T) {
	Reset()
	for range 3 {
		RecordPluginProcessingLatency("Scorer", "QueueScorer", "queue", 10*time.Millisecond)
	}
	RecordPluginProcessingLatency("Picker", "MaxScorePicker", "picker", 5*time.Millisecond)

	count, sum := pluginLatencyCountSum(t, "Scorer", "QueueScorer", "queue")
	require.Equal(t, uint64(3), count)
	require.InDelta(t, 0.03, sum, 1e-9)

	count, sum = pluginLatencyCountSum(t, "Picker", "MaxScorePicker", "picker")
	require.Equal(t, uint64(1), count)
	require.InDelta(t, 0.005, sum, 1e-9)
}

// TestRecordPluginProcessingLatencyAfterReset pins the cache/Reset pairing:
// a record after Reset must land in the live vector, not in the detached
// histogram resolved before the reset.
func TestRecordPluginProcessingLatencyAfterReset(t *testing.T) {
	Reset()
	RecordPluginProcessingLatency("Scorer", "QueueScorer", "queue", 10*time.Millisecond)
	RecordPluginProcessingLatency("Scorer", "QueueScorer", "queue", 10*time.Millisecond)

	Reset()
	RecordPluginProcessingLatency("Scorer", "QueueScorer", "queue", 20*time.Millisecond)

	count, sum := pluginLatencyCountSum(t, "Scorer", "QueueScorer", "queue")
	require.Equal(t, uint64(1), count)
	require.InDelta(t, 0.02, sum, 1e-9)
}

func TestRecordPluginProcessingLatencyConcurrentFirstTouch(t *testing.T) {
	Reset()
	const goroutines = 32
	const recordsPerGoroutine = 100
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range recordsPerGoroutine {
				RecordPluginProcessingLatency("Scorer", "QueueScorer", "queue", time.Millisecond)
				RecordPluginProcessingLatency("Scorer", "QueueScorer", fmt.Sprintf("queue-%d", g%4), time.Millisecond)
			}
		}()
	}
	wg.Wait()

	count, _ := pluginLatencyCountSum(t, "Scorer", "QueueScorer", "queue")
	require.Equal(t, uint64(goroutines*recordsPerGoroutine), count)
	for shard := range 4 {
		count, _ := pluginLatencyCountSum(t, "Scorer", "QueueScorer", fmt.Sprintf("queue-%d", shard))
		require.Equal(t, uint64(goroutines/4*recordsPerGoroutine), count)
	}
}

// BenchmarkRecordPluginProcessingLatency compares the cached record path
// against resolving the series through the metric vector on every call,
// which is what the record path did before the cache. The cycle
// sub-benchmarks record the eleven distinct plugin series a default-profile
// request records, in request order.
func BenchmarkRecordPluginProcessingLatency(b *testing.B) {
	keys := []pluginLatencyKey{
		{"RequestParsing", "Parser", "parser"},
		{"DataProducer", "ApproximatePrefix", "prefix-producer"},
		{"PreRequest", "ApproximatePrefix", "prefix-producer"},
		{"PreRequest", "EndpointHealth", "health"},
		{"ProfilePicker", "SingleProfile", "profile"},
		{"Filter", "EndpointHealth", "health"},
		{"Scorer", "QueueScorer", "queue"},
		{"Scorer", "KVCacheScorer", "kv-cache"},
		{"Scorer", "PrefixScorer", "prefix"},
		{"Picker", "MaxScorePicker", "picker"},
		{"ProfileResult", "SingleProfile", "profile"},
	}
	const duration = 10 * time.Microsecond

	b.Run("uncached_lookup", func(b *testing.B) {
		Reset()
		b.ReportAllocs()
		for b.Loop() {
			llmdPluginProcessingLatencies.WithLabelValues("Scorer", "QueueScorer", "queue").Observe(duration.Seconds())
		}
	})
	b.Run("cached_record", func(b *testing.B) {
		Reset()
		RecordPluginProcessingLatency("Scorer", "QueueScorer", "queue", duration)
		b.ReportAllocs()
		for b.Loop() {
			RecordPluginProcessingLatency("Scorer", "QueueScorer", "queue", duration)
		}
	})
	b.Run("uncached_cycle_11", func(b *testing.B) {
		Reset()
		b.ReportAllocs()
		for b.Loop() {
			for _, key := range keys {
				llmdPluginProcessingLatencies.WithLabelValues(key.extensionPoint, key.pluginType, key.pluginName).Observe(duration.Seconds())
			}
		}
	})
	b.Run("cached_cycle_11", func(b *testing.B) {
		Reset()
		for _, key := range keys {
			RecordPluginProcessingLatency(key.extensionPoint, key.pluginType, key.pluginName, duration)
		}
		b.ReportAllocs()
		for b.Loop() {
			for _, key := range keys {
				RecordPluginProcessingLatency(key.extensionPoint, key.pluginType, key.pluginName, duration)
			}
		}
	})
	b.Run("direct_observe_floor", func(b *testing.B) {
		Reset()
		observer := PluginProcessingLatencyObserver("Scorer", "QueueScorer", "queue")
		b.ReportAllocs()
		for b.Loop() {
			observer.Observe(duration.Seconds())
		}
	})
	b.Run("cached_parallel", func(b *testing.B) {
		Reset()
		RecordPluginProcessingLatency("Scorer", "QueueScorer", "queue", duration)
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				RecordPluginProcessingLatency("Scorer", "QueueScorer", "queue", duration)
			}
		})
	})
}
