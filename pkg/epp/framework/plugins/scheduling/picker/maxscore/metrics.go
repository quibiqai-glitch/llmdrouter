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

package maxscore

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	compbasemetrics "k8s.io/component-base/metrics"

	metricsutil "github.com/llm-d/llm-d-router/pkg/common/observability/metrics"
)

// Label values for the picker counters. The sets are fixed, so the series
// count is bounded by the number of configured plugin names.
var (
	pickPathLabels = [pickPathCount]string{
		"argmax",
		"sort_return_all",
		"sort_max_num_of_endpoints",
		"sort_nan",
		"sort_oversized_first_tier",
		"sort_oversized_later_tier",
	}
	poolSizeLabels = [10]string{"0", "1", "2-8", "9-16", "17-32", "33-64", "65-128", "129-256", "257-512", ">512"}
	topTierLabels  = [topTierBucketCount]string{"1", "2-8", "9-64", ">64", "unknown"}
)

func pickerDesc(name, help string, labels ...string) *prometheus.Desc {
	return prometheus.NewDesc(
		prometheus.BuildFQName("", metricsutil.LLMDRouterEndpointPickerSubsystem, name),
		metricsutil.HelpMsgWithStability(help, compbasemetrics.ALPHA),
		labels, nil)
}

// pickerStatsCollector exports the PickerStats of every registered picker.
// Collect reads the atomic counters at scrape time, so Pick records nothing
// beyond the counters it already maintains. Pickers sharing a plugin name
// are summed, which keeps the exported counters monotonic when a
// configuration reload replaces a picker with a new instance of the same
// name before the replaced instance is unregistered.
type pickerStatsCollector struct {
	mu      sync.Mutex
	pickers map[*MaxScorePicker]struct{}

	picksDesc       *prometheus.Desc
	poolSizeDesc    *prometheus.Desc
	topTierDesc     *prometheus.Desc
	tieAtCutoffDesc *prometheus.Desc
}

var pickerStatsCollectorInstance = &pickerStatsCollector{
	pickers: map[*MaxScorePicker]struct{}{},
	picksDesc: pickerDesc("max_score_picker_picks_total",
		"Picks served by the max-score picker, by plugin name and selection path: argmax is tier-by-tier selection, the sort paths name the reason sorting served the pick.",
		"plugin_name", "path"),
	poolSizeDesc: pickerDesc("max_score_picker_pool_size_picks_total",
		"Picks served by the max-score picker, by plugin name, selection kind, and candidate pool size bucket.",
		"plugin_name", "selection", "pool_size"),
	topTierDesc: pickerDesc("max_score_picker_top_tier_picks_total",
		"Picks served by the max-score picker, by plugin name and size bucket of the highest-scoring tier; unknown counts sorted picks where tier selection did not establish the size.",
		"plugin_name", "top_tier_size"),
	tieAtCutoffDesc: pickerDesc("max_score_picker_tie_at_cutoff_total",
		"Tier-selected picks by the max-score picker where the last selected tier was larger than the remaining slots, so rotation decided which tied endpoints were picked.",
		"plugin_name"),
}

// registerMetrics registers the picker stats collector on registerer and
// adds picker to the pickers it exports. A nil registerer is a no-op and
// the picker is not exported. Registering again, as factories do on
// configuration reload against the same registry, is tolerated.
func registerMetrics(registerer prometheus.Registerer, picker *MaxScorePicker) error {
	if registerer == nil {
		return nil
	}
	if err := registerer.Register(pickerStatsCollectorInstance); err != nil {
		var alreadyRegistered prometheus.AlreadyRegisteredError
		if !errors.As(err, &alreadyRegistered) || alreadyRegistered.ExistingCollector != pickerStatsCollectorInstance {
			return fmt.Errorf("register max-score picker metric: %w", err)
		}
	}
	pickerStatsCollectorInstance.register(picker)
	return nil
}

func (c *pickerStatsCollector) register(picker *MaxScorePicker) {
	c.mu.Lock()
	c.pickers[picker] = struct{}{}
	c.mu.Unlock()
}

func (c *pickerStatsCollector) unregister(picker *MaxScorePicker) {
	c.mu.Lock()
	delete(c.pickers, picker)
	c.mu.Unlock()
}

func (c *pickerStatsCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.picksDesc
	ch <- c.poolSizeDesc
	ch <- c.topTierDesc
	ch <- c.tieAtCutoffDesc
}

func (c *pickerStatsCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	pickers := slices.Collect(maps.Keys(c.pickers))
	c.mu.Unlock()

	byName := map[string]PickerStats{}
	for _, picker := range pickers {
		name := picker.typedName.Name
		sum := byName[name]
		stats := picker.Stats()
		sum.Argmax += stats.Argmax
		sum.SortReturnAll += stats.SortReturnAll
		sum.SortMaxNumOfEndpoints += stats.SortMaxNumOfEndpoints
		sum.SortNaN += stats.SortNaN
		sum.SortOversizedFirstTier += stats.SortOversizedFirstTier
		sum.SortOversizedLaterTier += stats.SortOversizedLaterTier
		for i := range sum.PoolSizeArgmax {
			sum.PoolSizeArgmax[i] += stats.PoolSizeArgmax[i]
			sum.PoolSizeSort[i] += stats.PoolSizeSort[i]
		}
		sum.TopTierOne += stats.TopTierOne
		sum.TopTier2To8 += stats.TopTier2To8
		sum.TopTier9To64 += stats.TopTier9To64
		sum.TopTierOver64 += stats.TopTierOver64
		sum.TopTierUnknown += stats.TopTierUnknown
		sum.TieAtCutoff += stats.TieAtCutoff
		byName[name] = sum
	}

	for _, name := range slices.Sorted(maps.Keys(byName)) {
		stats := byName[name]
		paths := [pickPathCount]uint64{
			stats.Argmax, stats.SortReturnAll, stats.SortMaxNumOfEndpoints,
			stats.SortNaN, stats.SortOversizedFirstTier, stats.SortOversizedLaterTier,
		}
		for path, count := range paths {
			ch <- prometheus.MustNewConstMetric(c.picksDesc, prometheus.CounterValue, float64(count), name, pickPathLabels[path])
		}
		for bucket, label := range poolSizeLabels {
			ch <- prometheus.MustNewConstMetric(c.poolSizeDesc, prometheus.CounterValue, float64(stats.PoolSizeArgmax[bucket]), name, "argmax", label)
			ch <- prometheus.MustNewConstMetric(c.poolSizeDesc, prometheus.CounterValue, float64(stats.PoolSizeSort[bucket]), name, "sort", label)
		}
		topTier := [topTierBucketCount]uint64{
			stats.TopTierOne, stats.TopTier2To8, stats.TopTier9To64, stats.TopTierOver64, stats.TopTierUnknown,
		}
		for bucket, count := range topTier {
			ch <- prometheus.MustNewConstMetric(c.topTierDesc, prometheus.CounterValue, float64(count), name, topTierLabels[bucket])
		}
		ch <- prometheus.MustNewConstMetric(c.tieAtCutoffDesc, prometheus.CounterValue, float64(stats.TieAtCutoff), name)
	}
}
