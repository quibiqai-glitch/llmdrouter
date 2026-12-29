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

package scheduling

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	k8stypes "k8s.io/apimachinery/pkg/types"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/llm-d/llm-d-router/pkg/epp/datalayer"
	fwkrequest "github.com/llm-d/llm-d-router/pkg/epp/framework/common/request"
	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	fwkplugin "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/plugin"
	fwksched "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/scheduling"
	attrmetrics "github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/datalayer/attribute/metrics"
	attrprefix "github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/datalayer/attribute/prefix"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/scheduling/picker"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/scheduling/picker/maxscore"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/scheduling/profilehandler/single"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/scheduling/scorer/endpointattribute"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/scheduling/scorer/kvcacheutilization"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/scheduling/scorer/loraaffinity"
	schedprefix "github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/scheduling/scorer/prefix"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/scheduling/scorer/queuedepth"
	"github.com/llm-d/llm-d-router/pkg/epp/scheduling/decisionhistory"
)

// silenceBenchLogger installs a discard controller-runtime logger before
// any Schedule call. Without it, the one-time "log.SetLogger(...) was
// never called" warning fires mid-benchmark and steps allocs/op between
// samples (observed 68->62 and 43->41), so exact-alloc A/A cannot pass.
// SetLogger only fulfils the delegation once; in a bench-only run
// (-run='^$') this call is first. Precedent:
// pkg/epp/flowcontrol/benchmark/helpers_test.go init().
func silenceBenchLogger() {
	ctrllog.SetLogger(logr.Discard())
}

// BenchmarkSchedule measures the per-request cost of the scheduler hot path
// (Scheduler.Schedule → ProfileHandler.Pick → SchedulerProfile.Run →
// filter/score/pick) at a few representative fleet sizes. Use this as the
// baseline before optimizing per-request allocations or CPU in the scheduler
// framework code.
//
// Plugin stack mirrors the production-ish defaults used in TestSchedule:
// queue-depth + KV-cache-utilization + prefix-cache + LoRA-affinity scorers
// behind a max-score picker, all under a single profile handler. Plugins
// themselves are not the optimization target here, but they're real so the
// benchmark reflects realistic call-graph shapes and allocator pressure.
//
// Run:
//
//	go test -run='^$' -bench=BenchmarkSchedule -benchmem -count=10 \
//	    ./pkg/epp/scheduling/ | tee bench.out
//	benchstat bench.out
func BenchmarkSchedule(b *testing.B) {
	silenceBenchLogger()
	ctx := context.Background()

	kvCacheUtilizationScorer := kvcacheutilization.NewKVCacheUtilizationScorer()
	queueingScorer := queuedepth.NewQueueScorer()
	prefixCacheScorer, err := schedprefix.New(ctx, schedprefix.PrefixCacheScorerPluginType, "")
	if err != nil {
		b.Fatalf("prefix scorer setup: %v", err)
	}
	loraAffinityScorer := loraaffinity.NewLoraAffinityScorer()
	datalayer.RegisterScopeSpecs([]fwkplugin.Plugin{
		kvCacheUtilizationScorer, queueingScorer, prefixCacheScorer, loraAffinityScorer,
	})

	scheduler := newBenchmarkScheduler(
		NewWeightedScorer(kvCacheUtilizationScorer, 1),
		NewWeightedScorer(queueingScorer, 1),
		NewWeightedScorer(prefixCacheScorer, 1),
		NewWeightedScorer(loraAffinityScorer, 1),
	)
	req := benchmarkRequest()

	// Fleet sizes chosen to cover small-team (5), medium-cluster (25), and
	// large-fleet (100) regimes; each tests different parts of the per-request
	// cost curve (constant scheduler overhead vs O(N) work in scoring/picking).
	for _, n := range []int{5, 25, 100} {
		b.Run(fmt.Sprintf("endpoints=%d", n), func(b *testing.B) {
			runScheduleBenchmark(b, scheduler, req, makeBenchmarkEndpoints(n))
		})
	}
}

// newBenchmarkScheduler builds a single-profile scheduler with the given
// weighted scorers behind a max-score picker.
func newBenchmarkScheduler(scorers ...*WeightedScorer) *Scheduler {
	profile := NewSchedulerProfile().
		WithScorers(scorers...).
		WithPicker(maxscore.NewMaxScorePicker(picker.DefaultMaxNumOfEndpoints))
	cfg := NewSchedulerConfig(
		single.NewSingleProfileHandler(),
		map[string]fwksched.SchedulerProfile{"default": profile},
	)
	return NewSchedulerWithConfig(cfg)
}

// benchmarkRequest is a representative request: non-empty prompt so the
// prefix scorer does real work; a target model that matches some endpoints'
// ActiveModels so lora-affinity has a non-zero signal.
func benchmarkRequest() *fwksched.InferenceRequest {
	return &fwksched.InferenceRequest{
		RequestID:   uuid.NewString(),
		TargetModel: "critical",
		Body: &fwkrequest.InferenceRequestBody{
			Completions: &fwkrequest.CompletionsRequest{
				Prompt: fwkrequest.Prompt{Raw: strings.Repeat("the quick brown fox jumps over the lazy dog. ", 8)},
			},
		},
	}
}

func runScheduleBenchmark(b *testing.B, scheduler *Scheduler, req *fwksched.InferenceRequest, endpoints []fwksched.Endpoint) {
	b.Helper()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		result, err := scheduler.Schedule(ctx, req, endpoints)
		if err != nil {
			b.Fatalf("schedule failed: %v", err)
		}
		if result == nil {
			b.Fatal("nil result")
		}
	}
}

// makeBenchmarkEndpoints builds n endpoints with varied but realistic metrics
// so scorers produce differentiated outputs (matters for the picker's work).
// The mix below loosely models a heterogeneous fleet: queue depths span a
// range, KV-cache utilization is distributed, and ~1/3 of pods have the
// benchmark's target model loaded so lora-affinity has something to find.
func makeBenchmarkEndpoints(n int) []fwksched.Endpoint {
	scrapedAt := time.Now()
	endpoints := make([]fwksched.Endpoint, n)
	for i := 0; i < n; i++ {
		active := map[string]int{"baseline": 1}
		// Spread the target model across ~1/3 of the fleet.
		if i%3 == 0 {
			active["critical"] = 1
		}
		endpoints[i] = fwksched.NewEndpoint(
			&fwkdl.EndpointMetadata{
				ID: k8stypes.NamespacedName{Name: fmt.Sprintf("pod%d", i)},
			},
			scrapedMetrics(&fwkdl.Metrics{
				WaitingQueueSize:    i % 8,              // 0..7
				KVCacheUsagePercent: float64(i%10) / 10, // 0.0..0.9
				MaxActiveModels:     2,
				ActiveModels:        active,
				UpdateTime:          scrapedAt,
			}),
			fwkdl.NewAttributes(),
		)
	}
	return endpoints
}

// BenchmarkScheduleIndexedScorers measures Schedule with only the two
// scorers that can write scores by endpoint index (endpoint-attribute and
// prefix-cache), with the attribute and prefix match data present on every
// endpoint. BenchmarkSchedule mixes one such scorer with three map-returning
// scorers and no prefix match data, so it dilutes the per-scorer score-map
// cost this benchmark isolates.
//
// Sizes cover the small-fleet floor (1, 10), the usual regimes (25, 100,
// 500), and the endpoint-attribute presence-bitset boundary: 511/512 stay
// within its fixed-size storage, 513 is the first heap-allocated size, so
// allocs/op must step by at most that one allocation across 512 -> 513.
// The mixed sub-benchmarks chain one indexed scorer with one map-returning
// scorer (queue-depth), and the collector sub-benchmark enables the
// decision-history recorder, which forces the map path for every scorer;
// it is the fences-on control and must not move with indexed-path changes.
func BenchmarkScheduleIndexedScorers(b *testing.B) {
	silenceBenchLogger()
	ctx := context.Background()

	attributePlugin, err := endpointattribute.EndpointAttributeScorerFactory(
		"queue-depth",
		json.NewDecoder(strings.NewReader(
			`{"attributeKey": "custom.queue_depth", "algorithm": {"type": "linear_lower_is_better"}}`)),
		nil,
	)
	if err != nil {
		b.Fatalf("endpoint-attribute scorer setup: %v", err)
	}
	attributeScorer, ok := attributePlugin.(fwksched.Scorer)
	if !ok {
		b.Fatalf("endpoint-attribute plugin is %T, want fwksched.Scorer", attributePlugin)
	}
	prefixCacheScorer, err := schedprefix.New(ctx, schedprefix.PrefixCacheScorerPluginType, "")
	if err != nil {
		b.Fatalf("prefix scorer setup: %v", err)
	}
	queueingScorer := queuedepth.NewQueueScorer()
	datalayer.RegisterScopeSpecs([]fwkplugin.Plugin{attributeScorer, prefixCacheScorer, queueingScorer})

	req := benchmarkRequest()
	indexed := newBenchmarkScheduler(
		NewWeightedScorer(attributeScorer, 1),
		NewWeightedScorer(prefixCacheScorer, 1),
	)
	for _, n := range []int{1, 10, 25, 100, 500, 511, 512, 513} {
		b.Run(fmt.Sprintf("endpoints=%d", n), func(b *testing.B) {
			runScheduleBenchmark(b, indexed, req, makeIndexedBenchmarkEndpoints(n))
		})
	}

	mixed := newBenchmarkScheduler(
		NewWeightedScorer(attributeScorer, 1),
		NewWeightedScorer(queueingScorer, 1),
	)
	for _, n := range []int{10, 100} {
		b.Run(fmt.Sprintf("mixed/endpoints=%d", n), func(b *testing.B) {
			runScheduleBenchmark(b, mixed, req, makeIndexedBenchmarkEndpoints(n))
		})
	}

	collector := newBenchmarkScheduler(
		NewWeightedScorer(attributeScorer, 1),
		NewWeightedScorer(prefixCacheScorer, 1),
	).WithDecisionRecorder(decisionhistory.NewRecorder(1, 5))
	b.Run("collector/endpoints=100", func(b *testing.B) {
		runScheduleBenchmark(b, collector, req, makeIndexedBenchmarkEndpoints(100))
	})
}

// makeIndexedBenchmarkEndpoints is makeBenchmarkEndpoints plus the
// endpoint-attribute value and prefix match info the indexed scorers read.
func makeIndexedBenchmarkEndpoints(n int) []fwksched.Endpoint {
	endpoints := makeBenchmarkEndpoints(n)
	for i, endpoint := range endpoints {
		endpoint.Put(
			attrmetrics.ScalarMetricDataKey("custom.queue_depth"),
			attrmetrics.ScalarMetricValue(float64(i%16)),
		)
		endpoint.Put(
			attrprefix.PrefixCacheMatchInfoDataKey,
			attrprefix.NewPrefixCacheMatchInfo(i%10, 10, 16),
		)
	}
	return endpoints
}
