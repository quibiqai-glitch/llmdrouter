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

	configapiv1 "github.com/llm-d/llm-d-router/apix/config/v1"
	"github.com/llm-d/llm-d-router/pkg/common/observability/logging"
	testutils "github.com/llm-d/llm-d-router/test/utils"
)

func TestValidateSchedulingProfilesScorerWeights(t *testing.T) {
	cfgWithWeights := func(weights ...*float64) *configapiv1.EndpointPickerConfig {
		cfg := &configapiv1.EndpointPickerConfig{}
		profile := configapiv1.SchedulingProfile{Name: "default"}
		for i, w := range weights {
			name := string(rune('a' + i))
			cfg.Plugins = append(cfg.Plugins, configapiv1.PluginSpec{Name: name, Type: "scorer"})
			profile.Plugins = append(profile.Plugins, configapiv1.SchedulingPlugin{PluginRef: name, Weight: w})
		}
		cfg.SchedulingProfiles = []configapiv1.SchedulingProfile{profile}
		return cfg
	}

	for _, tc := range []struct {
		name    string
		weights []*float64
		wantErr string
	}{
		{name: "positive", weights: []*float64{ptr.To(2.0), ptr.To(3.0)}},
		{name: "zero_disables_one_scorer", weights: []*float64{ptr.To(0.0), ptr.To(1.0)}},
		{name: "unset_defaults", weights: []*float64{nil, ptr.To(0.0)}},
		{name: "negative_inverts_scorer", weights: []*float64{ptr.To(-1.0)}, wantErr: "weight must be finite and non-negative"},
		{name: "nan_poisons_total", weights: []*float64{ptr.To(math.NaN())}, wantErr: "weight must be finite and non-negative"},
		{name: "inf_poisons_total", weights: []*float64{ptr.To(math.Inf(1))}, wantErr: "weight must be finite and non-negative"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateSchedulingProfiles(cfgWithWeights(tc.weights...))
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
}

func TestInstantiateRejectsAllZeroScorerWeights(t *testing.T) {
	registerTestPlugins(t)
	const text = "apiVersion: llm-d.ai/v1\nkind: EndpointPickerConfig\nplugins:\n- type: test-scorer\n- type: max-score-picker\nschedulingProfiles:\n- name: default\n  plugins:\n  - pluginRef: test-scorer\n    weight: 0\n  - pluginRef: max-score-picker\n"
	logger := logging.NewTestLogger()
	rawConfig, _, err := LoadRawConfig([]byte(text), logger)
	require.NoError(t, err)
	_, err = InstantiateAndConfigure(rawConfig, testutils.NewTestHandle(t.Context()), logger)
	require.ErrorContains(t, err, "all scorer weights are zero")
}
