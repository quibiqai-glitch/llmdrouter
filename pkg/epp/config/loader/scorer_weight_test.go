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

package loader

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	"github.com/llm-d/llm-d-router/pkg/common/observability/logging"
	testutils "github.com/llm-d/llm-d-router/test/utils"
)

// Weights are set on the parsed config because a configuration file cannot
// hold NaN or Inf values. The picker weight case guards the documented
// contract that Weight applies only to scorers.
func TestInstantiateScorerWeights(t *testing.T) {
	const text = "apiVersion: llm-d.ai/v1\nkind: EndpointPickerConfig\nplugins:\n- name: scorer-a\n  type: test-scorer\n- name: scorer-b\n  type: test-scorer\n- type: max-score-picker\nschedulingProfiles:\n- name: default\n  plugins:\n  - pluginRef: scorer-a\n  - pluginRef: scorer-b\n  - pluginRef: max-score-picker\n"

	for _, tc := range []struct {
		name         string
		scorerA      *float64
		scorerB      *float64
		pickerWeight *float64
		wantErr      string
	}{
		{name: "positive", scorerA: ptr.To(2.0), scorerB: ptr.To(3.0)},
		{name: "zero_disables_one_scorer", scorerA: ptr.To(0.0), scorerB: ptr.To(1.0)},
		{name: "unset_defaults", scorerB: ptr.To(0.0)},
		{name: "picker_weight_ignored", scorerA: ptr.To(1.0), scorerB: ptr.To(1.0), pickerWeight: ptr.To(math.NaN())},
		{name: "negative_inverts_scorer", scorerA: ptr.To(-1.0), scorerB: ptr.To(1.0), wantErr: "weight must be finite and non-negative"},
		{name: "nan_poisons_total", scorerA: ptr.To(math.NaN()), scorerB: ptr.To(1.0), wantErr: "weight must be finite and non-negative"},
		{name: "inf_poisons_total", scorerA: ptr.To(math.Inf(1)), scorerB: ptr.To(1.0), wantErr: "weight must be finite and non-negative"},
		{name: "neg_inf_poisons_total", scorerA: ptr.To(math.Inf(-1)), scorerB: ptr.To(1.0), wantErr: "weight must be finite and non-negative"},
		{name: "all_zero_scorers", scorerA: ptr.To(0.0), scorerB: ptr.To(0.0), wantErr: "all scorer weights are zero"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registerTestPlugins(t)
			logger := logging.NewTestLogger()
			rawConfig, _, err := LoadRawConfig([]byte(text), logger)
			require.NoError(t, err)
			for i := range rawConfig.SchedulingProfiles[0].Plugins {
				plugin := &rawConfig.SchedulingProfiles[0].Plugins[i]
				switch plugin.PluginRef {
				case "scorer-a":
					plugin.Weight = tc.scorerA
				case "scorer-b":
					plugin.Weight = tc.scorerB
				case "max-score-picker":
					plugin.Weight = tc.pickerWeight
				}
			}
			_, err = InstantiateAndConfigure(rawConfig, testutils.NewTestHandle(t.Context()), logger)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
}
