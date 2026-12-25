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
	"encoding/json"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/llm-d/llm-d-router/pkg/common/request"
)

func TestNestedTransferCollectors(t *testing.T) {
	reg := prometheus.NewRegistry()
	for _, c := range NestedTransferCollectors("llm_d_test") {
		require.NoError(t, reg.Register(c))
	}
	gather := func() map[string]float64 {
		families, err := reg.Gather()
		require.NoError(t, err)
		out := map[string]float64{}
		for _, f := range families {
			require.Len(t, f.GetMetric(), 1, f.GetName())
			out[f.GetName()] = f.GetMetric()[0].GetCounter().GetValue()
		}
		return out
	}

	before := gather()
	require.Len(t, before, 5)
	// One clean raw group (fast path), then one dirty raw parent whose child
	// group decodes and yields one leaf.
	require.Nil(t, request.FindTransferParams(map[string]any{
		"sampling_params": json.RawMessage(`{"max_tokens":4,"extra_args":{"k":"v"}}`),
	}))
	require.Equal(t,
		[]string{"sampling_params.extra_args.kv_transfer_params"},
		request.StripTransferParams(map[string]any{
			"sampling_params": json.RawMessage(`{"extra_args":{"kv_transfer_params":{},"k":"v"}}`),
		}))
	require.Equal(t,
		[]string{"vllm_xargs.ec_transfer_params"},
		request.FindTransferParams(map[string]any{
			"vllm_xargs": map[string]any{"ec_transfer_params": map[string]any{}},
		}))

	after := gather()
	delta := func(name string) float64 {
		return after["llm_d_test_"+name] - before["llm_d_test_"+name]
	}
	require.Equal(t, 3.0, delta("nested_transfer_raw_groups_total"))
	require.Equal(t, 1.0, delta("nested_transfer_raw_fast_path_total"))
	require.Equal(t, 2.0, delta("nested_transfer_raw_decoded_total"))
	require.Equal(t, 1.0, delta("nested_transfer_map_groups_total"))
	require.Equal(t, 2.0, delta("nested_transfer_leaves_found_total"))
}
