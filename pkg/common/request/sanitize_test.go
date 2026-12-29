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

package request

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsTokenArrayCompletionsPromptDecodedValues(t *testing.T) {
	cases := []struct {
		name   string
		prompt any
		want   bool
	}{
		{name: "string prompt", prompt: "hello", want: false},
		{name: "string array", prompt: []any{"a", "b"}, want: false},
		{name: "empty array", prompt: []any{}, want: false},
		{name: "nil", prompt: nil, want: false},
		{name: "single token array float64", prompt: []any{float64(1), float64(2)}, want: true},
		{name: "single token array json.Number", prompt: []any{json.Number("1"), json.Number("2")}, want: true},
		{name: "batch token arrays", prompt: []any{[]any{json.Number("1")}, []any{json.Number("2"), json.Number("3")}}, want: true},
		{name: "batch with empty inner array", prompt: []any{[]any{json.Number("1")}, []any{}}, want: false},
		{name: "mixed int and string", prompt: []any{json.Number("1"), "a"}, want: false},
		{name: "negative int", prompt: []any{json.Number("-1")}, want: false},
		{name: "non-integer float", prompt: []any{float64(1.5)}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isTokenArrayCompletionsPrompt(tc.prompt))
		})
	}
}

func TestIsExternalTextRoute(t *testing.T) {
	require.True(t, IsExternalTextRoute(APITypeChatCompletions, nil))
	require.True(t, IsExternalTextRoute(APITypeMessages, nil))
	require.True(t, IsExternalTextRoute(APITypeResponses, nil))
	require.True(t, IsExternalTextRoute(APITypeCompletions, "hello"))
	require.True(t, IsExternalTextRoute(APITypeCompletions, []any{"a", "b"}))
	require.False(t, IsExternalTextRoute(APITypeCompletions, []any{json.Number("1"), json.Number("2")}))
	require.False(t, IsExternalTextRoute(APITypeVLLMGenerate, nil))
	require.False(t, IsExternalTextRoute(APITypeSGLangGenerate, nil))
	require.False(t, IsExternalTextRoute(APITypeAudioSpeech, nil))
}

func TestFindAndStripExternalTextFields(t *testing.T) {
	clean := map[string]any{"model": "m", "messages": []any{}}
	require.Nil(t, FindExternalTextFields(clean))
	require.Nil(t, StripExternalTextFields(clean))
	require.Zero(t, testing.AllocsPerRun(100, func() {
		_ = FindExternalTextFields(clean)
		_ = StripExternalTextFields(clean)
	}))

	dirty := map[string]any{
		"model":                     "m",
		"prompt_token_ids":          []any{1, 2},
		"prompt_render_fingerprint": "fp1",
		"render_fingerprint":        "fp2",
		"kv_transfer_params":        map[string]any{"prompt_token_ids": []any{3}},
		"ec_transfer_params":        map[string]any{"image": []any{}},
		"input_ids":                 []any{4, 5},
		"bootstrap_host":            "10.0.0.66",
		"bootstrap_port":            8998,
		"bootstrap_room":            7,
		"routed_dp_rank":            9,
		"data_parallel_rank":        8,
		"disagg_prefill_dp_rank":    3,
	}
	wantFields := []string{
		FieldPromptTokenIDs,
		FieldPromptRenderFingerprint,
		FieldRenderFingerprint,
		FieldKVTransferParams,
		FieldECTransferParams,
		FieldInputIDs,
		FieldBootstrapHost,
		FieldBootstrapPort,
		FieldBootstrapRoom,
		FieldRoutedDPRank,
		FieldDataParallelRank,
		FieldDisaggPrefillDPRank,
	}
	require.Equal(t, wantFields, FindExternalTextFields(dirty))
	require.Len(t, dirty, 13, "FindExternalTextFields must not mutate the map")

	stripped := StripExternalTextFields(dirty)
	require.Equal(t, wantFields, stripped)
	require.Equal(t, map[string]any{"model": "m"}, dirty)
}

func TestTransferParams(t *testing.T) {
	const kv = `{"do_remote_prefill":true}`
	tests := []struct {
		name string
		// body builds a new request body: Strip edits decoded objects in place.
		body      func() map[string]any
		wantNames []string
		wantBody  string
	}{
		{
			name: "decoded_vllm_xargs",
			body: func() map[string]any {
				return map[string]any{"model": "m", "vllm_xargs": map[string]any{"kv_transfer_params": map[string]any{"do_remote_prefill": true}, "k": "v"}}
			},
			wantNames: []string{"vllm_xargs.kv_transfer_params"},
			wantBody:  `{"model":"m","vllm_xargs":{"k":"v"}}`,
		},
		{
			name: "raw_vllm_xargs",
			body: func() map[string]any {
				return map[string]any{"model": "m", "vllm_xargs": json.RawMessage(`{"kv_transfer_params":` + kv + `,"k":"v"}`)}
			},
			wantNames: []string{"vllm_xargs.kv_transfer_params"},
			wantBody:  `{"model":"m","vllm_xargs":{"k":"v"}}`,
		},
		{
			name: "decoded_sampling_params_extra_args",
			body: func() map[string]any {
				return map[string]any{"token_ids": []any{1}, "sampling_params": map[string]any{
					"max_tokens": 4,
					"extra_args": map[string]any{"kv_transfer_params": map[string]any{"do_remote_decode": true}, "k": "v"},
				}}
			},
			wantNames: []string{"sampling_params.extra_args.kv_transfer_params"},
			wantBody:  `{"token_ids":[1],"sampling_params":{"max_tokens":4,"extra_args":{"k":"v"}}}`,
		},
		{
			name: "raw_sampling_params_extra_args",
			body: func() map[string]any {
				return map[string]any{"token_ids": []any{1}, "sampling_params": json.RawMessage(
					`{"max_tokens":4,"extra_args":{"kv_transfer_params":` + kv + `,"k":"v"}}`)}
			},
			wantNames: []string{"sampling_params.extra_args.kv_transfer_params"},
			wantBody:  `{"token_ids":[1],"sampling_params":{"max_tokens":4,"extra_args":{"k":"v"}}}`,
		},
		{
			name: "decoded_sampling_params_with_raw_vllm_xargs",
			body: func() map[string]any {
				return map[string]any{"sampling_params": map[string]any{
					"max_tokens": 4,
					"vllm_xargs": json.RawMessage(`{"kv_transfer_params":` + kv + `}`),
				}}
			},
			wantNames: []string{"sampling_params.vllm_xargs.kv_transfer_params"},
			wantBody:  `{"sampling_params":{"max_tokens":4,"vllm_xargs":{}}}`,
		},
		{
			name: "decoded_vllm_xargs_ec_transfer_params",
			body: func() map[string]any {
				return map[string]any{"model": "m", "vllm_xargs": map[string]any{"ec_transfer_params": map[string]any{"image": []any{}}, "k": "v"}}
			},
			wantNames: []string{"vllm_xargs.ec_transfer_params"},
			wantBody:  `{"model":"m","vllm_xargs":{"k":"v"}}`,
		},
		{
			name: "raw_sampling_params_extra_args_ec_transfer_params",
			body: func() map[string]any {
				return map[string]any{"token_ids": []any{1}, "sampling_params": json.RawMessage(
					`{"max_tokens":4,"extra_args":{"ec_transfer_params":{"image":[]},"k":"v"}}`)}
			},
			wantNames: []string{"sampling_params.extra_args.ec_transfer_params"},
			wantBody:  `{"token_ids":[1],"sampling_params":{"max_tokens":4,"extra_args":{"k":"v"}}}`,
		},
		{
			name: "top_level_ec_transfer_params",
			body: func() map[string]any {
				return map[string]any{"token_ids": []any{1}, "ec_transfer_params": map[string]any{"image": []any{}}}
			},
			wantNames: []string{"ec_transfer_params"},
			wantBody:  `{"token_ids":[1]}`,
		},
		{
			name: "top_level_sglang_bootstrap_fields",
			body: func() map[string]any {
				return map[string]any{"input_ids": []any{1}, "bootstrap_host": "10.0.0.66", "bootstrap_port": 8998, "bootstrap_room": 7}
			},
			wantNames: []string{"bootstrap_host", "bootstrap_port", "bootstrap_room"},
			wantBody:  `{"input_ids":[1]}`,
		},
		{
			name: "top_level_sglang_dp_rank_fields",
			body: func() map[string]any {
				return map[string]any{"input_ids": []any{1}, "routed_dp_rank": 9, "data_parallel_rank": 8, "disagg_prefill_dp_rank": 3}
			},
			wantNames: []string{"routed_dp_rank", "data_parallel_rank", "disagg_prefill_dp_rank"},
			wantBody:  `{"input_ids":[1]}`,
		},
		{
			name: "decoded_vllm_xargs_kv_cache_report_mode",
			body: func() map[string]any {
				return map[string]any{"model": "m", "vllm_xargs": map[string]any{"kv_cache_report_mode": "full", "k": "v"}}
			},
			wantNames: []string{"vllm_xargs.kv_cache_report_mode"},
			wantBody:  `{"model":"m","vllm_xargs":{"k":"v"}}`,
		},
		{
			name: "raw_vllm_xargs_kv_cache_report_mode",
			body: func() map[string]any {
				return map[string]any{"model": "m", "vllm_xargs": json.RawMessage(`{"kv_cache_report_mode":"full","k":"v"}`)}
			},
			wantNames: []string{"vllm_xargs.kv_cache_report_mode"},
			wantBody:  `{"model":"m","vllm_xargs":{"k":"v"}}`,
		},
		{
			name: "raw_vllm_xargs_kv_cache_report_mode_escaped_key",
			body: func() map[string]any {
				return map[string]any{"model": "m", "vllm_xargs": json.RawMessage("{\"kv_cache_re\\u0070ort_mode\":\"full\",\"k\":\"v\"}")}
			},
			wantNames: []string{"vllm_xargs.kv_cache_report_mode"},
			wantBody:  `{"model":"m","vllm_xargs":{"k":"v"}}`,
		},
		{
			name: "raw_vllm_xargs_kv_cache_report_mode_duplicate_key",
			body: func() map[string]any {
				return map[string]any{"model": "m", "vllm_xargs": json.RawMessage(`{"kv_cache_report_mode":"default","kv_cache_report_mode":"full","k":"v"}`)}
			},
			wantNames: []string{"vllm_xargs.kv_cache_report_mode"},
			wantBody:  `{"model":"m","vllm_xargs":{"k":"v"}}`,
		},
		{
			name: "decoded_sampling_params_extra_args_kv_cache_report_mode",
			body: func() map[string]any {
				return map[string]any{"token_ids": []any{1}, "sampling_params": map[string]any{
					"max_tokens": 4,
					"extra_args": map[string]any{"kv_cache_report_mode": "full", "k": "v"},
				}}
			},
			wantNames: []string{"sampling_params.extra_args.kv_cache_report_mode"},
			wantBody:  `{"token_ids":[1],"sampling_params":{"max_tokens":4,"extra_args":{"k":"v"}}}`,
		},
		{
			name: "raw_sampling_params_extra_args_kv_cache_report_mode",
			body: func() map[string]any {
				return map[string]any{"token_ids": []any{1}, "sampling_params": json.RawMessage(
					`{"max_tokens":4,"extra_args":{"kv_cache_report_mode":"full","k":"v"}}`)}
			},
			wantNames: []string{"sampling_params.extra_args.kv_cache_report_mode"},
			wantBody:  `{"token_ids":[1],"sampling_params":{"max_tokens":4,"extra_args":{"k":"v"}}}`,
		},
		{
			name: "decoded_sampling_params_with_raw_vllm_xargs_kv_cache_report_mode",
			body: func() map[string]any {
				return map[string]any{"sampling_params": map[string]any{
					"max_tokens": 4,
					"vllm_xargs": json.RawMessage(`{"kv_cache_report_mode":"full"}`),
				}}
			},
			wantNames: []string{"sampling_params.vllm_xargs.kv_cache_report_mode"},
			wantBody:  `{"sampling_params":{"max_tokens":4,"vllm_xargs":{}}}`,
		},
		{
			name: "every_copy_and_the_top_level",
			body: func() map[string]any {
				return map[string]any{
					"kv_transfer_params": map[string]any{"do_remote_prefill": true},
					"ec_transfer_params": map[string]any{"image": []any{}},
					"vllm_xargs":         json.RawMessage(`{"kv_transfer_params":` + kv + `,"ec_transfer_params":{},"kv_cache_report_mode":"full"}`),
					"sampling_params": map[string]any{
						"extra_args": map[string]any{"kv_transfer_params": 1, "ec_transfer_params": 1, "kv_cache_report_mode": "full"},
						"vllm_xargs": map[string]any{"kv_transfer_params": 2, "ec_transfer_params": 2, "kv_cache_report_mode": "full"},
					},
				}
			},
			wantNames: []string{
				"kv_transfer_params",
				"ec_transfer_params",
				"vllm_xargs.kv_transfer_params",
				"vllm_xargs.ec_transfer_params",
				"vllm_xargs.kv_cache_report_mode",
				"sampling_params.extra_args.kv_transfer_params",
				"sampling_params.extra_args.ec_transfer_params",
				"sampling_params.extra_args.kv_cache_report_mode",
				"sampling_params.vllm_xargs.kv_transfer_params",
				"sampling_params.vllm_xargs.ec_transfer_params",
				"sampling_params.vllm_xargs.kv_cache_report_mode",
			},
			wantBody: `{"vllm_xargs":{},"sampling_params":{"extra_args":{},"vllm_xargs":{}}}`,
		},
		{
			name: "raw_vllm_xargs_with_an_escaped_key",
			body: func() map[string]any {
				return map[string]any{"model": "m", "vllm_xargs": json.RawMessage(`{"kv_transfer_\u0070arams":` + kv + `,"k":"v"}`)}
			},
			wantNames: []string{"vllm_xargs.kv_transfer_params"},
			wantBody:  `{"model":"m","vllm_xargs":{"k":"v"}}`,
		},
		{
			name: "raw_parent_with_an_escape_and_without_the_field",
			body: func() map[string]any {
				return map[string]any{"sampling_params": json.RawMessage(`{"stop":["\n\n"],"extra_args":{"k":"v"}}`)}
			},
			wantBody: `{"sampling_params":{"stop":["\n\n"],"extra_args":{"k":"v"}}}`,
		},
		{
			name: "parents_without_the_field",
			body: func() map[string]any {
				return map[string]any{
					"vllm_xargs":      json.RawMessage(`{"k":"v"}`),
					"sampling_params": map[string]any{"extra_args": map[string]any{"k": "v"}, "vllm_xargs": json.RawMessage(`{"k":"v"}`)},
				}
			},
			wantBody: `{"vllm_xargs":{"k":"v"},"sampling_params":{"extra_args":{"k":"v"},"vllm_xargs":{"k":"v"}}}`,
		},
		{
			name: "parents_that_are_not_objects",
			body: func() map[string]any {
				return map[string]any{
					"vllm_xargs":      json.RawMessage(`["kv_transfer_params"]`),
					"sampling_params": map[string]any{"extra_args": "kv_transfer_params", "vllm_xargs": json.RawMessage(`null`)},
				}
			},
			wantBody: `{"vllm_xargs":["kv_transfer_params"],"sampling_params":{"extra_args":"kv_transfer_params","vllm_xargs":null}}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			unchanged, err := json.Marshal(tc.body())
			require.NoError(t, err)

			found := tc.body()
			require.Equal(t, tc.wantNames, FindTransferParams(found))
			afterFind, err := json.Marshal(found)
			require.NoError(t, err)
			require.JSONEq(t, string(unchanged), string(afterFind), "FindTransferParams must not change the body")

			stripped := tc.body()
			require.Equal(t, tc.wantNames, StripTransferParams(stripped))
			afterStrip, err := json.Marshal(stripped)
			require.NoError(t, err)
			require.JSONEq(t, tc.wantBody, string(afterStrip))
			require.Nil(t, FindTransferParams(stripped))
		})
	}
}

func TestExternalTextFieldsIncludeNestedTransferParams(t *testing.T) {
	newBody := func() map[string]any {
		return map[string]any{
			"model":            "m",
			"prompt_token_ids": []any{1, 2},
			"vllm_xargs":       json.RawMessage(`{"kv_transfer_params":{"do_remote_prefill":true},"ec_transfer_params":{},"kv_cache_report_mode":"full","k":"v"}`),
		}
	}
	want := []string{FieldPromptTokenIDs, "vllm_xargs.kv_transfer_params", "vllm_xargs.ec_transfer_params", "vllm_xargs.kv_cache_report_mode"}

	require.Equal(t, want, FindExternalTextFields(newBody()))

	body := newBody()
	require.Equal(t, want, StripExternalTextFields(body))
	encoded, err := json.Marshal(body)
	require.NoError(t, err)
	require.JSONEq(t, `{"model":"m","vllm_xargs":{"k":"v"}}`, string(encoded))
}

// The EPP keeps nested objects raw, and most requests carry sampling_params or
// vllm_xargs without kv_transfer_params. The check of such a request must not
// decode those objects.
func TestFindTransferParamsDoesNotDecodeCleanRawObjects(t *testing.T) {
	clean := map[string]any{
		"token_ids":       json.RawMessage(`[1,2,3]`),
		"vllm_xargs":      json.RawMessage(`{"k":"a\/b\n"}`),
		"sampling_params": json.RawMessage(`{"max_tokens":4,"extra_args":{"k":"x\"y"},"vllm_xargs":{"k":"v"}}`),
	}

	require.Nil(t, FindTransferParams(clean))
	require.Zero(t, testing.AllocsPerRun(100, func() {
		_ = FindTransferParams(clean)
		_ = FindExternalTextFields(clean)
	}))
}

func TestBodyFieldsSanitizationPolicy(t *testing.T) {
	require.NoError(t, BodyFieldsSanitizationPolicy("").Validate())
	require.NoError(t, BodyFieldsSanitizationPolicyStrip.Validate())
	require.NoError(t, BodyFieldsSanitizationPolicyReject.Validate())
	require.NoError(t, BodyFieldsSanitizationPolicyTrustCaller.Validate())
	require.Error(t, BodyFieldsSanitizationPolicy("allow").Validate())

	require.Equal(t, BodyFieldsSanitizationPolicyStrip, BodyFieldsSanitizationPolicy("").Effective())
	require.Equal(t, BodyFieldsSanitizationPolicyStrip, BodyFieldsSanitizationPolicyStrip.Effective())
	require.Equal(t, BodyFieldsSanitizationPolicyReject, BodyFieldsSanitizationPolicyReject.Effective())
	require.Equal(t, BodyFieldsSanitizationPolicyTrustCaller, BodyFieldsSanitizationPolicyTrustCaller.Effective())
}

// Grouped-walk cases not covered above: every leaf in one body (name
// order), escaped segment keys, needles in values, duplicate parent keys.
// Find leaves raw bytes verbatim; strip preserves untouched sibling keys/escapes.
func TestNestedTransferGroupedWalk(t *testing.T) {
	cases := []struct {
		name      string
		raw       string
		wantNames []string
		wantRaw   string // sampling_params after strip; empty means unchanged
	}{
		{
			name: "all_leaves_both_children",
			raw:  `{"extra_args":{"kv_transfer_params":{},"ec_transfer_params":{},"kv_cache_report_mode":"full","k":"v"},"vllm_xargs":{"kv_transfer_params":{},"ec_transfer_params":{},"kv_cache_report_mode":"full"}}`,
			wantNames: []string{
				"sampling_params.extra_args.kv_transfer_params", "sampling_params.extra_args.ec_transfer_params",
				"sampling_params.extra_args.kv_cache_report_mode", "sampling_params.vllm_xargs.kv_transfer_params",
				"sampling_params.vllm_xargs.ec_transfer_params", "sampling_params.vllm_xargs.kv_cache_report_mode",
			},
			wantRaw: `{"extra_args":{"k":"v"},"vllm_xargs":{}}`,
		},
		{
			name:      "escaped_leaf_and_segment_keys",
			raw:       `{"extra\u005fargs":{"\u006bv_transfer_params":{},"k":1},"vllm_xargs":{"kv\u005fcache_report_mode":"full"}}`,
			wantNames: []string{"sampling_params.extra_args.kv_transfer_params", "sampling_params.vllm_xargs.kv_cache_report_mode"},
			wantRaw:   `{"extra_args":{"k":1},"vllm_xargs":{}}`,
		},
		{
			name: "backslash_without_unicode_escape",
			raw:  `{"extra_args":{"k":"a\/b\n"},"vllm_xargs":{"k":"x\"y"}}`,
		},
		{
			name:      "partially_escaped_leaf_key",
			raw:       `{"extra_args":{"kv_transfer_param\u0073":{},"k":1}}`,
			wantNames: []string{"sampling_params.extra_args.kv_transfer_params"},
			wantRaw:   `{"extra_args":{"k":1}}`,
		},
		{
			name: "needle_in_value_and_backslash",
			raw:  `{"extra_args":{"k":"kv_transfer_params","p":"a\/b"},"vllm_xargs":{"k":"ec_transfer_params"}}`,
		},
		{
			name:      "duplicate_parent_key_last_wins",
			raw:       `{"extra_args":{"k":1},"extra_args":{"kv_transfer_params":{}}}`,
			wantNames: []string{"sampling_params.extra_args.kv_transfer_params"},
			wantRaw:   `{"extra_args":{}}`,
		},
		{
			// Duplicate parent, dirty first and clean last: decoding keeps
			// the last value, so no leaf is reported, but strip re-encodes
			// so the dirty first copy is not forwarded verbatim.
			name:    "duplicate_parent_dirty_first_clean_last",
			raw:     `{"extra_args":{"kv_transfer_params":{}},"extra_args":{"k":1}}`,
			wantRaw: `{"extra_args":{"k":1}}`,
		},
		{
			name:    "duplicate_parent_literal_dirty_escaped_clean_last",
			raw:     `{"extra_args":{"kv_transfer_params":{}},"extra\u005fargs":{"k":1}}`,
			wantRaw: `{"extra_args":{"k":1}}`,
		},
		{
			name:      "duplicate_parent_escaped_clean_literal_dirty_last",
			raw:       `{"extra\u005fargs":{"k":1},"extra_args":{"kv_transfer_params":{}}}`,
			wantNames: []string{"sampling_params.extra_args.kv_transfer_params"},
			wantRaw:   `{"extra_args":{}}`,
		},
		{
			name: "literal_backslash_u_in_value",
			raw:  `{"extra_args":{"k":"a\\u0062"},"vllm_xargs":{"k":"v"}}`,
		},
		{
			name:      "duplicate_parent_dirty_both",
			raw:       `{"extra_args":{"kv_transfer_params":{}},"extra_args":{"ec_transfer_params":{},"k":1}}`,
			wantNames: []string{"sampling_params.extra_args.ec_transfer_params"},
			wantRaw:   `{"extra_args":{"k":1}}`,
		},
		{
			name:      "untouched_sibling_verbatim",
			raw:       `{"extra_args":{"kv_transfer_params":{},"k":1},"vllm_xargs":{ "k" : 1, "k" : 2, "e" : "\u0061" }}`,
			wantNames: []string{"sampling_params.extra_args.kv_transfer_params"},
			wantRaw:   `{"extra_args":{"k":1},"vllm_xargs":{"k":1,"k":2,"e":"\u0061"}}`, // parent re-encode compacts whitespace only
		},
		{
			name:      "duplicate_leaf_dirty_first",
			raw:       `{"extra_args":{"kv_transfer_params":{},"kv_transfer_params":null,"k":1}}`,
			wantNames: []string{"sampling_params.extra_args.kv_transfer_params"},
			wantRaw:   `{"extra_args":{"k":1}}`,
		},
		{
			name:      "duplicate_leaf_dirty_last",
			raw:       `{"extra_args":{"kv_transfer_params":null,"kv_transfer_params":{},"k":1}}`,
			wantNames: []string{"sampling_params.extra_args.kv_transfer_params"},
			wantRaw:   `{"extra_args":{"k":1}}`,
		},
		{
			name:      "duplicate_leaf_literal_then_escaped",
			raw:       `{"extra_args":{"kv_transfer_params":{},"\u006bv_transfer_params":null,"k":1}}`,
			wantNames: []string{"sampling_params.extra_args.kv_transfer_params"},
			wantRaw:   `{"extra_args":{"k":1}}`,
		},
		{
			name:      "duplicate_leaf_escaped_then_literal",
			raw:       `{"extra_args":{"\u006bv_transfer_params":null,"kv_transfer_params":{},"k":1}}`,
			wantNames: []string{"sampling_params.extra_args.kv_transfer_params"},
			wantRaw:   `{"extra_args":{"k":1}}`,
		},
		{
			// Invalid raw JSON is reported not-found and passed through
			// verbatim, as before the grouped walk.
			name: "invalid_raw_json",
			raw:  `{"extra_args":{"kv_transfer_params":}`,
		},
		{
			name: "non_object_and_deeper_nesting",
			raw:  `{"extra_args":{"sub":{"kv_transfer_params":{}}},"vllm_xargs":[{"kv_transfer_params":{}}]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{FieldSamplingParams: json.RawMessage(tc.raw)}
			require.Equal(t, tc.wantNames, nestedTransferParamsIn(body, false), "find names")
			require.Equal(t, tc.raw, string(body[FieldSamplingParams].(json.RawMessage)), "find must not mutate")
			require.Equal(t, tc.wantNames, nestedTransferParamsIn(body, true), "strip names")
			want := tc.wantRaw
			if want == "" {
				want = tc.raw
			}
			require.Equal(t, want, string(body[FieldSamplingParams].(json.RawMessage)), "strip bytes")
			require.Nil(t, nestedTransferParamsIn(body, false), "find after strip")
		})
	}

	// Mixed decoded/raw children of a decoded parent.
	body := map[string]any{FieldSamplingParams: map[string]any{
		FieldExtraArgs: json.RawMessage(`{"kv_transfer_params":{},"k":1}`),
		FieldVLLMXArgs: map[string]any{"ec_transfer_params": map[string]any{}, "k": "v"},
	}}
	require.Equal(t, []string{
		"sampling_params.extra_args.kv_transfer_params",
		"sampling_params.vllm_xargs.ec_transfer_params",
	}, nestedTransferParamsIn(body, true))
	parent := body[FieldSamplingParams].(map[string]any)
	require.Equal(t, `{"k":1}`, string(parent[FieldExtraArgs].(json.RawMessage)))
	require.Equal(t, map[string]any{"k": "v"}, parent[FieldVLLMXArgs])
}

var sanitizeBenchSink []string

// BenchmarkFindStripSanitize measures nested sanitization on raw
// sampling_params: clean (gate skips decoding), backslashes forcing the
// gate open with no leaf present, and dirty on find and strip paths.
func BenchmarkFindStripSanitize(b *testing.B) {
	cases := []struct {
		name  string
		field string
		raw   string
		strip bool
	}{
		{"find_clean_raw", FieldSamplingParams, `{"max_tokens":4,"extra_args":{"temperature":0.7},"vllm_xargs":{"k":"v"}}`, false},
		{"find_backslash_raw", FieldSamplingParams, `{"extra_args":{"k":"a\/b"},"vllm_xargs":{"k":"x\"y"}}`, false},
		{"find_unicode_escape_raw", FieldSamplingParams, `{"extra_args":{"k":"\u00e9"},"vllm_xargs":{"k":"v"}}`, false},
		{"find_dirty_raw", FieldSamplingParams, `{"extra_args":{"kv_transfer_params":{},"ec_transfer_params":{},"kv_cache_report_mode":"full"},"vllm_xargs":{"kv_transfer_params":{}}}`, false},
		{"strip_dirty_raw", FieldSamplingParams, `{"extra_args":{"kv_transfer_params":{},"ec_transfer_params":{},"kv_cache_report_mode":"full"},"vllm_xargs":{"kv_transfer_params":{}}}`, true},
		{"strip_dirty_top_level_raw", FieldVLLMXArgs, `{"kv_transfer_params":{},"ec_transfer_params":{},"kv_cache_report_mode":"full","k":"v"}`, true},
		{"strip_clean_needle_raw", FieldSamplingParams, `{"extra_args":{"note":"kv_transfer_params"},"vllm_xargs":{"k":"v"}}`, true},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			raw := json.RawMessage(tc.raw)
			body := map[string]any{"model": "m", tc.field: raw}
			b.ReportAllocs()
			for b.Loop() {
				if tc.strip {
					body[tc.field] = raw
				}
				sanitizeBenchSink = nestedTransferParamsIn(body, tc.strip)
			}
		})
	}
}

// oracleNestedTransferParamsIn is the pre-grouped-walk implementation: one
// nestedKey walk per leaf, decoding a raw group once per leaf it may hold.
var oracleNestedTransferParams = []struct {
	parents []string
	key     string
	name    string
}{
	{[]string{FieldVLLMXArgs}, FieldKVTransferParams, "vllm_xargs.kv_transfer_params"},
	{[]string{FieldVLLMXArgs}, FieldECTransferParams, "vllm_xargs.ec_transfer_params"},
	{[]string{FieldVLLMXArgs}, FieldKVCacheReportMode, "vllm_xargs.kv_cache_report_mode"},
	{[]string{FieldSamplingParams, FieldExtraArgs}, FieldKVTransferParams, "sampling_params.extra_args.kv_transfer_params"},
	{[]string{FieldSamplingParams, FieldExtraArgs}, FieldECTransferParams, "sampling_params.extra_args.ec_transfer_params"},
	{[]string{FieldSamplingParams, FieldExtraArgs}, FieldKVCacheReportMode, "sampling_params.extra_args.kv_cache_report_mode"},
	{[]string{FieldSamplingParams, FieldVLLMXArgs}, FieldKVTransferParams, "sampling_params.vllm_xargs.kv_transfer_params"},
	{[]string{FieldSamplingParams, FieldVLLMXArgs}, FieldECTransferParams, "sampling_params.vllm_xargs.ec_transfer_params"},
	{[]string{FieldSamplingParams, FieldVLLMXArgs}, FieldKVCacheReportMode, "sampling_params.vllm_xargs.kv_cache_report_mode"},
}

func oracleNestedKey(value any, parents []string, key string, strip bool) (any, bool) {
	switch obj := value.(type) {
	case map[string]any:
		if len(parents) == 0 {
			if _, ok := obj[key]; !ok {
				return value, false
			}
			if strip {
				delete(obj, key)
			}
			return value, true
		}
		child, found := oracleNestedKey(obj[parents[0]], parents[1:], key, strip)
		if found && strip {
			obj[parents[0]] = child
		}
		return value, found
	case json.RawMessage:
		if !bytes.Contains(obj, []byte(key)) && bytes.IndexByte(obj, '\\') < 0 {
			return value, false
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(obj, &fields) != nil || fields == nil {
			return value, false
		}
		if len(parents) == 0 {
			if _, ok := fields[key]; !ok {
				return value, false
			}
			delete(fields, key)
		} else {
			child, found := oracleNestedKey(fields[parents[0]], parents[1:], key, strip)
			if !found {
				return value, false
			}
			fields[parents[0]], _ = child.(json.RawMessage)
		}
		encoded, _ := json.Marshal(fields)
		return json.RawMessage(encoded), true
	default:
		return value, false
	}
}

func oracleNestedTransferParamsIn(body map[string]any, strip bool) []string {
	var found []string
	for _, field := range oracleNestedTransferParams {
		if _, ok := oracleNestedKey(body, field.parents, field.key, strip); ok {
			found = append(found, field.name)
		}
	}
	return found
}

// FuzzNestedTransferGroupedWalkMatchesOracle feeds arbitrary raw
// sampling_params and vllm_xargs values to the grouped walk and to the
// per-leaf oracle above. Names and order must match on find and strip,
// find must not mutate, a strip that removes nothing must keep the raw
// bytes verbatim or collapse a shadowed duplicate segment/leaf copy to
// the same decoded value, and the stripped bodies must decode to the same value
// with no leaf left. Byte equality after a removing strip is not required:
// the grouped walk re-encodes once and preserves untouched siblings
// verbatim, where the oracle re-encoded per leaf.
func FuzzNestedTransferGroupedWalkMatchesOracle(f *testing.F) {
	seeds := [][2]string{
		{`{"extra_args":{"kv_transfer_params":{},"k":1},"vllm_xargs":{"kv_cache_report_mode":"full"}}`, `{"ec_transfer_params":{}}`},
		{`{"extra_args":{"k":"kv_transfer_params","p":"a\/b"}}`, `{"k":"v"}`},
		{`{"extra\u005fargs":{"\u006bv_transfer_params":{}}}`, `{"kv\u005fcache_report_mode":"full"}`},
		{`{"extra_args":{"kv_transfer_params":{},"kv_transfer_params":null}}`, `{}`},
		{`{"extra_args":{"kv_transfer_params":{}},"extra_args":{"k":1}}`, `{"kv_transfer_params":{},"kv_transfer_params":null}`},
		{`{"extra_args":{"kv_transfer_params":null,"kv_transfer_params":{}}}`, `null`},
		{`{"extra_args":{"kv_transfer_params":}`, `{"kv_transfer_params":}`},
		{`{"extra_args":[1,2],"vllm_xargs":"kv_transfer_params"}`, `[{"kv_transfer_params":{}}]`},
		{``, ``},
		{`null`, `{"kv_transfer_params":{},"ec_transfer_params":{},"kv_cache_report_mode":"full","k":1}`},
	}
	for _, seed := range seeds {
		f.Add(seed[0], seed[1])
	}
	f.Fuzz(func(t *testing.T, samplingRaw, xargsRaw string) {
		newBody := func() map[string]any {
			return map[string]any{
				FieldSamplingParams: json.RawMessage(samplingRaw),
				FieldVLLMXArgs:      json.RawMessage(xargsRaw),
			}
		}
		body, oracleBody := newBody(), newBody()
		require.Equal(t, oracleNestedTransferParamsIn(oracleBody, false),
			nestedTransferParamsIn(body, false), "find names")
		require.Equal(t, samplingRaw, string(body[FieldSamplingParams].(json.RawMessage)), "find mutates sampling_params")
		require.Equal(t, xargsRaw, string(body[FieldVLLMXArgs].(json.RawMessage)), "find mutates vllm_xargs")

		wantNames := oracleNestedTransferParamsIn(oracleBody, true)
		require.Equal(t, wantNames, nestedTransferParamsIn(body, true), "strip names")
		if len(wantNames) == 0 {
			for field, raw := range map[string]string{
				FieldSamplingParams: samplingRaw,
				FieldVLLMXArgs:      xargsRaw,
			} {
				got := string(body[field].(json.RawMessage))
				if got != raw {
					// Only a shadowed duplicate segment/leaf copy may
					// be collapsed; the decoded value must not change.
					require.JSONEq(t, raw, got, "no-op strip rewrites %s", field)
				}
			}
			return
		}
		for _, field := range []string{FieldSamplingParams, FieldVLLMXArgs} {
			var got, want any
			gotErr := json.Unmarshal(body[field].(json.RawMessage), &got)
			wantErr := json.Unmarshal(oracleBody[field].(json.RawMessage), &want)
			require.Equal(t, wantErr == nil, gotErr == nil, "%s decode error parity", field)
			if gotErr == nil {
				require.Equal(t, want, got, "%s stripped value", field)
			}
		}
		require.Nil(t, nestedTransferParamsIn(body, false), "leaf left after strip")
	})
}
