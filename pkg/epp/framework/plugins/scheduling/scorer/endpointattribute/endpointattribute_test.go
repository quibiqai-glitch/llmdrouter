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

package endpointattribute

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	fwksched "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/scheduling"
	attrmetrics "github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/datalayer/attribute/metrics"
)

const testAttributeKey = "custom.queue_depth"

func TestEndpointAttributeScorerFactory(t *testing.T) {
	tests := []struct {
		name       string
		parameters string
		wantErr    string
	}{
		{
			name: "valid lower_is_better with defaulted adaptive range",
			parameters: `{"attributeKey": "custom.queue_depth",
				"algorithm": {"type": "linear_lower_is_better"}}`,
		},
		{
			name: "attributeKey and producer set separately",
			parameters: `{"attributeKey": "GPUUtilization", "producer": "dcgm-extractor",
				"algorithm": {"type": "linear_lower_is_better"}}`,
		},
		{
			// Guards the silent regression: the combined spelling built a key
			// matching nothing, so the scorer returned zero for every endpoint.
			name: "combined AttributeKey/Producer spelling is rejected",
			parameters: `{"attributeKey": "GPUUtilization/dcgm-extractor",
				"algorithm": {"type": "linear_lower_is_better"}}`,
			wantErr: `split it into attributeKey: "GPUUtilization" and producer: "dcgm-extractor"`,
		},
		{
			name: "explicit empty producer allows a slash in the attribute name",
			parameters: `{"attributeKey": "llm-d.ai/multicluster-queue-size", "producer": "",
				"algorithm": {"type": "linear_lower_is_better"}}`,
		},
		{
			name: "valid higher_is_better with explicit adaptive range",
			parameters: `{"attributeKey": "custom.tokens_per_second",
				"algorithm": {"type": "linear_higher_is_better",
					"normalization": {"adaptiveRange": {}}}}`,
		},
		{
			name: "valid fixed range",
			parameters: `{"attributeKey": "custom.kv_cache_utilization",
				"algorithm": {"type": "linear_lower_is_better",
					"normalization": {"fixedRange": {"min": 0, "max": 1}}}}`,
		},
		{
			name:       "missing attributeKey",
			parameters: `{"algorithm": {"type": "linear_lower_is_better"}}`,
			wantErr:    "attributeKey",
		},
		{
			name:       "missing algorithm type",
			parameters: `{"attributeKey": "custom.queue_depth"}`,
			wantErr:    "algorithm.type",
		},
		{
			name: "unsupported algorithm type",
			parameters: `{"attributeKey": "custom.queue_depth",
				"algorithm": {"type": "log_lower_is_better"}}`,
			wantErr: "algorithm.type",
		},
		{
			name: "both normalization strategies set",
			parameters: `{"attributeKey": "custom.queue_depth",
				"algorithm": {"type": "linear_lower_is_better",
					"normalization": {"fixedRange": {"min": 0, "max": 1}, "adaptiveRange": {}}}}`,
			wantErr: "at most one normalization strategy",
		},
		{
			name: "fixed range with min not less than max",
			parameters: `{"attributeKey": "custom.queue_depth",
				"algorithm": {"type": "linear_lower_is_better",
					"normalization": {"fixedRange": {"min": 1, "max": 1}}}}`,
			wantErr: "min < max",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			decoder := json.NewDecoder(strings.NewReader(test.parameters))
			plugin, err := EndpointAttributeScorerFactory("test-scorer", decoder, nil)
			if test.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), test.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, EndpointAttributeScorerType, plugin.TypedName().Type)
			assert.Equal(t, "test-scorer", plugin.TypedName().Name)
		})
	}
}

func newEndpointWithValue(value float64) fwksched.Endpoint {
	attrs := fwkdl.NewAttributes()
	attrs.Put(attrmetrics.ScalarMetricDataKey(testAttributeKey), attrmetrics.ScalarMetricValue(value))
	return fwksched.NewEndpoint(&fwkdl.EndpointMetadata{}, &fwkdl.Metrics{}, attrs)
}

func newEndpointWithoutValue() fwksched.Endpoint {
	return fwksched.NewEndpoint(&fwkdl.EndpointMetadata{}, &fwkdl.Metrics{}, nil)
}

func TestEndpointAttributeScorerScoreAdaptiveRange(t *testing.T) {
	tests := []struct {
		name           string
		algorithmType  string
		endpoints      []fwksched.Endpoint
		expectedScores map[int]float64 // endpoint index to expected score
	}{
		{
			name:          "lower_is_better",
			algorithmType: AlgorithmLinearLowerIsBetter,
			endpoints: []fwksched.Endpoint{
				newEndpointWithValue(10),
				newEndpointWithValue(5),
				newEndpointWithValue(0),
			},
			expectedScores: map[int]float64{
				0: 0.0,
				1: 0.5,
				2: 1.0,
			},
		},
		{
			name:          "higher_is_better",
			algorithmType: AlgorithmLinearHigherIsBetter,
			endpoints: []fwksched.Endpoint{
				newEndpointWithValue(10),
				newEndpointWithValue(5),
				newEndpointWithValue(0),
			},
			expectedScores: map[int]float64{
				0: 1.0,
				1: 0.5,
				2: 0.0,
			},
		},
		{
			name:          "equal values get neutral score",
			algorithmType: AlgorithmLinearLowerIsBetter,
			endpoints: []fwksched.Endpoint{
				newEndpointWithValue(7),
				newEndpointWithValue(7),
			},
			expectedScores: map[int]float64{
				0: 1.0,
				1: 1.0,
			},
		},
		{
			name:          "endpoint missing the attribute scores zero",
			algorithmType: AlgorithmLinearLowerIsBetter,
			endpoints: []fwksched.Endpoint{
				newEndpointWithValue(10),
				newEndpointWithoutValue(),
				newEndpointWithValue(0),
			},
			expectedScores: map[int]float64{
				0: 0.0,
				1: 0.0,
				2: 1.0,
			},
		},
		{
			name:          "all endpoints missing the attribute score zero",
			algorithmType: AlgorithmLinearLowerIsBetter,
			endpoints: []fwksched.Endpoint{
				newEndpointWithoutValue(),
				newEndpointWithoutValue(),
			},
			expectedScores: map[int]float64{
				0: 0.0,
				1: 0.0,
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			scorer, err := NewEndpointAttributeScorer("test-scorer", parameters{
				AttributeKey: testAttributeKey,
				Algorithm: algorithmParameters{
					Type: test.algorithmType,
				},
			})
			require.NoError(t, err)

			scores := scorer.Score(context.Background(), &fwksched.InferenceRequest{}, test.endpoints)

			for i, endpoint := range test.endpoints {
				assert.InDelta(t, test.expectedScores[i], scores[endpoint], 0.0001,
					"endpoint %d should have score %f", i, test.expectedScores[i])
			}
		})
	}
}

func TestEndpointAttributeScorerScoreFixedRange(t *testing.T) {
	tests := []struct {
		name           string
		algorithmType  string
		min            float64
		max            float64
		endpoints      []fwksched.Endpoint
		expectedScores map[int]float64 // endpoint index to expected score
	}{
		{
			name:          "lower_is_better",
			algorithmType: AlgorithmLinearLowerIsBetter,
			min:           0,
			max:           10,
			endpoints: []fwksched.Endpoint{
				newEndpointWithValue(10),
				newEndpointWithValue(5),
				newEndpointWithValue(0),
			},
			expectedScores: map[int]float64{
				0: 0.0,
				1: 0.5,
				2: 1.0,
			},
		},
		{
			name:          "higher_is_better",
			algorithmType: AlgorithmLinearHigherIsBetter,
			min:           0,
			max:           10,
			endpoints: []fwksched.Endpoint{
				newEndpointWithValue(10),
				newEndpointWithValue(5),
				newEndpointWithValue(0),
			},
			expectedScores: map[int]float64{
				0: 1.0,
				1: 0.5,
				2: 0.0,
			},
		},
		{
			name:          "equal values score by range position, not neutrally",
			algorithmType: AlgorithmLinearLowerIsBetter,
			min:           0,
			max:           10,
			endpoints: []fwksched.Endpoint{
				newEndpointWithValue(7),
				newEndpointWithValue(7),
			},
			expectedScores: map[int]float64{
				0: 0.3,
				1: 0.3,
			},
		},
		{
			name:          "values outside the range are clamped",
			algorithmType: AlgorithmLinearLowerIsBetter,
			min:           0,
			max:           10,
			endpoints: []fwksched.Endpoint{
				newEndpointWithValue(15),
				newEndpointWithValue(-5),
			},
			expectedScores: map[int]float64{
				0: 0.0,
				1: 1.0,
			},
		},
		{
			name:          "endpoint missing the attribute scores zero",
			algorithmType: AlgorithmLinearHigherIsBetter,
			min:           0,
			max:           10,
			endpoints: []fwksched.Endpoint{
				newEndpointWithValue(10),
				newEndpointWithoutValue(),
			},
			expectedScores: map[int]float64{
				0: 1.0,
				1: 0.0,
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			scorer, err := NewEndpointAttributeScorer("test-scorer", parameters{
				AttributeKey: testAttributeKey,
				Algorithm: algorithmParameters{
					Type: test.algorithmType,
					Normalization: normalizationParameters{
						FixedRange: &fixedRangeParameters{Min: test.min, Max: test.max},
					},
				},
			})
			require.NoError(t, err)

			scores := scorer.Score(context.Background(), &fwksched.InferenceRequest{}, test.endpoints)

			for i, endpoint := range test.endpoints {
				assert.InDelta(t, test.expectedScores[i], scores[endpoint], 0.0001,
					"endpoint %d should have score %f", i, test.expectedScores[i])
			}
		})
	}
}

func TestEndpointAttributeScorerScoreInto(t *testing.T) {
	nan, inf := math.NaN(), math.Inf(1)
	tests := []struct {
		name      string
		algorithm string
		fixed     bool
		values    []*float64 // nil means the attribute is missing
		want      []float64
	}{
		{"adaptive_higher", AlgorithmLinearHigherIsBetter, false, []*float64{floatPtr(0), floatPtr(5), floatPtr(10), nil}, []float64{0, 0.5, 1, 0}},
		{"adaptive_lower_inverts", AlgorithmLinearLowerIsBetter, false, []*float64{floatPtr(0), floatPtr(5), floatPtr(10)}, []float64{1, 0.5, 0}},
		{"adaptive_all_equal_lower_not_inverted", AlgorithmLinearLowerIsBetter, false, []*float64{floatPtr(3), floatPtr(3), nil}, []float64{1, 1, 0}},
		{"adaptive_nan_with_equal_values_scores_one", AlgorithmLinearHigherIsBetter, false, []*float64{floatPtr(nan), floatPtr(3), floatPtr(3)}, []float64{1, 1, 1}},
		{"adaptive_nan_with_equal_values_lower_scores_one", AlgorithmLinearLowerIsBetter, false, []*float64{floatPtr(nan), floatPtr(3), floatPtr(3)}, []float64{1, 1, 1}},
		{"adaptive_nan_with_all_inf_scores_one", AlgorithmLinearHigherIsBetter, false, []*float64{floatPtr(nan), floatPtr(inf), floatPtr(inf)}, []float64{1, 1, 1}},
		{"adaptive_nan_only_stays_nan", AlgorithmLinearHigherIsBetter, false, []*float64{floatPtr(nan)}, []float64{nan}},
		{"adaptive_nan_and_missing", AlgorithmLinearHigherIsBetter, false, []*float64{floatPtr(nan), nil}, []float64{nan, 0}},
		{"adaptive_nan_with_distinct_values_stays_nan", AlgorithmLinearHigherIsBetter, false, []*float64{floatPtr(nan), floatPtr(0), floatPtr(10)}, []float64{nan, 0, 1}},
		{"adaptive_positive_inf_with_finite", AlgorithmLinearHigherIsBetter, false, []*float64{floatPtr(inf), floatPtr(0), floatPtr(10)}, []float64{nan, 0, 0}},
		{"adaptive_negative_inf_with_finite", AlgorithmLinearHigherIsBetter, false, []*float64{floatPtr(-inf), floatPtr(0), floatPtr(10)}, []float64{nan, nan, nan}},
		{"adaptive_all_missing", AlgorithmLinearLowerIsBetter, false, []*float64{nil, nil}, []float64{0, 0}},
		{"fixed_lower_clamps_and_missing_not_inverted", AlgorithmLinearLowerIsBetter, true, []*float64{floatPtr(-1), floatPtr(0.25), floatPtr(2), nil}, []float64{1, 0.75, 0, 0}},
		{"fixed_nan_stays_nan", AlgorithmLinearHigherIsBetter, true, []*float64{floatPtr(nan), floatPtr(0.5)}, []float64{nan, 0.5}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			params := parameters{AttributeKey: testAttributeKey, Algorithm: algorithmParameters{Type: test.algorithm}}
			if test.fixed {
				params.Algorithm.Normalization.FixedRange = &fixedRangeParameters{Min: 0, Max: 1}
			}
			scorer, err := NewEndpointAttributeScorer("test-scorer", params)
			require.NoError(t, err)
			endpoints := make([]fwksched.Endpoint, len(test.values))
			for i, value := range test.values {
				if value == nil {
					endpoints[i] = newEndpointWithoutValue()
				} else {
					endpoints[i] = newEndpointWithValue(*value)
				}
			}
			out := make([]float64, len(endpoints))
			for i := range out {
				out[i] = 9 // stale scratch must be overwritten at every index
			}
			scorer.ScoreInto(context.Background(), &fwksched.InferenceRequest{}, endpoints, out)
			for i, want := range test.want {
				if math.IsNaN(want) {
					assert.True(t, math.IsNaN(out[i]), "index %d: got %v, want NaN", i, out[i])
				} else {
					assert.Equal(t, want, out[i], "index %d", i)
				}
			}
		})
	}
}

// TestEndpointAttributeScorerScoreIntoParityWithScore checks every tuple of
// up to four values drawn from {missing, NaN, +Inf, -Inf, 0, 3, 10} under
// adaptive and fixed normalization in both directions: ScoreInto must write
// exactly the raw score Score returns for that position, NaN included, so
// enabling the map path (collector, tracing, or debug logging) cannot change
// the weighted scores. Repeated endpoint objects are checked separately
// because Score collapses them into one map entry.
func TestEndpointAttributeScorerScoreIntoParityWithScore(t *testing.T) {
	alphabet := []*float64{nil, floatPtr(math.NaN()), floatPtr(math.Inf(1)), floatPtr(math.Inf(-1)), floatPtr(0), floatPtr(3), floatPtr(10)}
	configs := []struct {
		name      string
		algorithm string
		fixed     bool
	}{
		{"adaptive_higher", AlgorithmLinearHigherIsBetter, false},
		{"adaptive_lower", AlgorithmLinearLowerIsBetter, false},
		{"fixed_higher", AlgorithmLinearHigherIsBetter, true},
		{"fixed_lower", AlgorithmLinearLowerIsBetter, true},
	}
	cases := 0
	for _, config := range configs {
		params := parameters{AttributeKey: testAttributeKey, Algorithm: algorithmParameters{Type: config.algorithm}}
		if config.fixed {
			params.Algorithm.Normalization.FixedRange = &fixedRangeParameters{Min: 0, Max: 1}
		}
		scorer, err := NewEndpointAttributeScorer("test-scorer", params)
		require.NoError(t, err)
		check := func(endpoints []fwksched.Endpoint) {
			cases++
			scores := scorer.Score(context.Background(), &fwksched.InferenceRequest{}, endpoints)
			out := make([]float64, len(endpoints))
			for i := range out {
				out[i] = 9 // stale scratch must be overwritten at every index
			}
			scorer.ScoreInto(context.Background(), &fwksched.InferenceRequest{}, endpoints, out)
			for i, endpoint := range endpoints {
				want, ok := scores[endpoint]
				require.True(t, ok, "%s case %d index %d: Score has no entry", config.name, cases, i)
				if math.IsNaN(want) {
					require.True(t, math.IsNaN(out[i]), "%s case %d index %d: ScoreInto=%v, Score=NaN", config.name, cases, i, out[i])
				} else {
					require.Equal(t, want, out[i], "%s case %d index %d", config.name, cases, i)
				}
			}
		}
		for length := 0; length <= 4; length++ {
			tuples := 1
			for range length {
				tuples *= len(alphabet)
			}
			for tuple := 0; tuple < tuples; tuple++ {
				endpoints := make([]fwksched.Endpoint, length)
				for i, rest := 0, tuple; i < length; i, rest = i+1, rest/len(alphabet) {
					if value := alphabet[rest%len(alphabet)]; value == nil {
						endpoints[i] = newEndpointWithoutValue()
					} else {
						endpoints[i] = newEndpointWithValue(*value)
					}
				}
				check(endpoints)
			}
		}
		if !config.fixed {
			nanEndpoint := newEndpointWithValue(math.NaN())
			threeEndpoint := newEndpointWithValue(3)
			missingEndpoint := newEndpointWithoutValue()
			for _, endpoints := range [][]fwksched.Endpoint{
				{nanEndpoint, nanEndpoint},
				{nanEndpoint, threeEndpoint, nanEndpoint},
				{threeEndpoint, threeEndpoint},
				{missingEndpoint, missingEndpoint, threeEndpoint},
			} {
				check(endpoints)
			}
		}
	}
	// 2,801 tuples per config, plus 4 duplicate cases in each adaptive config.
	require.Equal(t, 4*2801+8, cases)
}

// TestEndpointAttributeScorerScoreIntoParityLargeN extends the tuple parity
// check across the presence-bitset word boundary (63/64/65) and the
// fixed-size bitset boundary (512/513), where a word-index or presence-bit
// error would flip missing and present-NaN positions that small tuples
// cannot reach. Values cycle through {missing, NaN, +Inf, -Inf, 0, 3, 10}
// so boundary positions carry missing, NaN, and infinite values.
func TestEndpointAttributeScorerScoreIntoParityLargeN(t *testing.T) {
	alphabet := []*float64{nil, floatPtr(math.NaN()), floatPtr(math.Inf(1)), floatPtr(math.Inf(-1)), floatPtr(0), floatPtr(3), floatPtr(10)}
	configs := []struct {
		name      string
		algorithm string
		fixed     bool
	}{
		{"adaptive_higher", AlgorithmLinearHigherIsBetter, false},
		{"adaptive_lower", AlgorithmLinearLowerIsBetter, false},
		{"fixed_higher", AlgorithmLinearHigherIsBetter, true},
		{"fixed_lower", AlgorithmLinearLowerIsBetter, true},
	}
	for _, config := range configs {
		params := parameters{AttributeKey: testAttributeKey, Algorithm: algorithmParameters{Type: config.algorithm}}
		if config.fixed {
			params.Algorithm.Normalization.FixedRange = &fixedRangeParameters{Min: 0, Max: 1}
		}
		scorer, err := NewEndpointAttributeScorer("test-scorer", params)
		require.NoError(t, err)
		for _, n := range []int{63, 64, 65, 512, 513} {
			endpoints := make([]fwksched.Endpoint, n)
			for i := range endpoints {
				if value := alphabet[i%len(alphabet)]; value == nil {
					endpoints[i] = newEndpointWithoutValue()
				} else {
					endpoints[i] = newEndpointWithValue(*value)
				}
			}
			scores := scorer.Score(context.Background(), &fwksched.InferenceRequest{}, endpoints)
			out := make([]float64, n)
			for i := range out {
				out[i] = 9 // stale scratch must be overwritten at every index
			}
			scorer.ScoreInto(context.Background(), &fwksched.InferenceRequest{}, endpoints, out)
			for i, endpoint := range endpoints {
				want, ok := scores[endpoint]
				require.True(t, ok, "%s n=%d index %d: Score has no entry", config.name, n, i)
				if math.IsNaN(want) {
					require.True(t, math.IsNaN(out[i]), "%s n=%d index %d: ScoreInto=%v, Score=NaN", config.name, n, i, out[i])
				} else {
					require.Equal(t, want, out[i], "%s n=%d index %d", config.name, n, i)
				}
			}
		}
	}
}

func floatPtr(v float64) *float64 { return &v }
