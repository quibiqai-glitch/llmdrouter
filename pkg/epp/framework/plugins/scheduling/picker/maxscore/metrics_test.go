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
	"context"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	fwkplugin "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/plugin"
)

// gatherValues returns counter values keyed by metric name and its labels
// other than plugin_name, for series whose plugin_name matches. Gathered
// labels are sorted by label name, so keys are built from label names
// rather than descriptor position.
func gatherValues(t *testing.T, registry *prometheus.Registry, pluginName string) map[string]float64 {
	t.Helper()
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	values := map[string]float64{}
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			var key strings.Builder
			key.WriteString(family.GetName())
			matched := false
			for _, label := range metric.GetLabel() {
				if label.GetName() == "plugin_name" {
					matched = label.GetValue() == pluginName
					continue
				}
				key.WriteString("|")
				key.WriteString(label.GetName())
				key.WriteString("=")
				key.WriteString(label.GetValue())
			}
			if matched {
				values[key.String()] = metric.GetCounter().GetValue()
			}
		}
	}
	return values
}

func TestPickerStatsMetricsRegistered(t *testing.T) {
	registry := prometheus.NewRegistry()
	picker := NewMaxScorePicker(2).WithName("metrics-test-picker")
	if err := registerMetrics(registry, picker); err != nil {
		t.Fatalf("registerMetrics: %v", err)
	}
	defer pickerStatsCollectorInstance.unregister(picker)
	// Registering the same collector again is tolerated, as factories run
	// again on configuration reload against the same registry.
	if err := registerMetrics(registry, picker); err != nil {
		t.Fatalf("registerMetrics again: %v", err)
	}
	if err := registerMetrics(nil, NewMaxScorePicker(1)); err != nil {
		t.Fatalf("registerMetrics nil: %v", err)
	}

	// One tier-selected pick with a tie at the cutoff, one sorted pick
	// because every candidate is returned.
	picker.Pick(context.Background(), scoredWithScores(90, 30, 30, 30, 10))
	picker.Pick(context.Background(), scoredWithScores(50, 40))

	values := gatherValues(t, registry, "metrics-test-picker")
	want := map[string]float64{
		"llm_d_epp_max_score_picker_picks_total|path=argmax":                               1,
		"llm_d_epp_max_score_picker_picks_total|path=sort_return_all":                      1,
		"llm_d_epp_max_score_picker_picks_total|path=sort_nan":                             0,
		"llm_d_epp_max_score_picker_pool_size_picks_total|pool_size=2-8|selection=argmax":  1,
		"llm_d_epp_max_score_picker_pool_size_picks_total|pool_size=2-8|selection=sort":    1,
		"llm_d_epp_max_score_picker_pool_size_picks_total|pool_size=>512|selection=argmax": 0,
		"llm_d_epp_max_score_picker_top_tier_picks_total|top_tier_size=1":                  1,
		"llm_d_epp_max_score_picker_top_tier_picks_total|top_tier_size=unknown":            1,
		"llm_d_epp_max_score_picker_top_tier_picks_total|top_tier_size=>64":                0,
		"llm_d_epp_max_score_picker_tie_at_cutoff_total":                                   1,
	}
	for key, wantValue := range want {
		if got, ok := values[key]; !ok || got != wantValue {
			t.Errorf("%s = %v (present %v), want %v; all values %v", key, got, ok, wantValue, values)
		}
	}
	// Every path, pool bucket, and top-tier bucket is exported, including
	// zero series, so shares keep their denominator.
	if len(values) != 6+2*10+5+1 {
		t.Errorf("exported %d series, want %d: %v", len(values), 6+2*10+5+1, values)
	}

	// A second picker with the same plugin name is summed into the same
	// series; unregistering it drops back to the first picker's counters.
	second := NewMaxScorePicker(1).WithName("metrics-test-picker")
	if err := registerMetrics(registry, second); err != nil {
		t.Fatalf("registerMetrics second: %v", err)
	}
	second.Pick(context.Background(), scoredWithScores(90, 10))
	values = gatherValues(t, registry, "metrics-test-picker")
	if got := values["llm_d_epp_max_score_picker_picks_total|path=argmax"]; got != 2 {
		t.Errorf("summed argmax picks = %v, want 2; all values %v", got, values)
	}
	pickerStatsCollectorInstance.unregister(second)
	values = gatherValues(t, registry, "metrics-test-picker")
	if got := values["llm_d_epp_max_score_picker_picks_total|path=argmax"]; got != 1 {
		t.Errorf("argmax picks after unregister = %v, want 1; all values %v", got, values)
	}
}

func TestPickerStatsMetricsFactory(t *testing.T) {
	registry := prometheus.NewRegistry()
	handle := fwkplugin.NewEppHandle(context.Background(), nil, fwkplugin.WithMetricsRecorder(registry))
	plugin, err := MaxScorePickerFactory("factory-picker", nil, handle)
	if err != nil {
		t.Fatalf("MaxScorePickerFactory: %v", err)
	}
	picker, ok := plugin.(*MaxScorePicker)
	if !ok {
		t.Fatalf("factory returned %T, want *MaxScorePicker", plugin)
	}
	defer pickerStatsCollectorInstance.unregister(picker)
	picker.Pick(context.Background(), scoredWithScores(distinctScores(10)...))
	values := gatherValues(t, registry, "factory-picker")
	if got := values["llm_d_epp_max_score_picker_picks_total|path=argmax"]; got != 1 {
		t.Errorf("factory picker argmax picks = %v, want 1; all values %v", got, values)
	}
	// A factory without a handle still constructs a picker.
	if _, err := MaxScorePickerFactory("no-handle-picker", nil, nil); err != nil {
		t.Fatalf("MaxScorePickerFactory without handle: %v", err)
	}
}
