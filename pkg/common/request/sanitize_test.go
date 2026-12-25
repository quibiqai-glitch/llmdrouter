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
	"strings"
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
		"vllm_xargs":      json.RawMessage(`{"k":"v"}`),
		"sampling_params": json.RawMessage(`{"max_tokens":4,"extra_args":{"k":"v"},"vllm_xargs":{"k":"v"}}`),
	}

	require.Nil(t, FindTransferParams(clean))
	require.Zero(t, testing.AllocsPerRun(100, func() {
		_ = FindTransferParams(clean)
		_ = FindExternalTextFields(clean)
	}))
}

func TestNestedTransferStatsPrevalence(t *testing.T) {
	delta := func(before NestedTransferStats) NestedTransferStats {
		after := NestedTransferStatsSnapshot()
		return NestedTransferStats{
			RawGroups:   after.RawGroups - before.RawGroups,
			RawFastPath: after.RawFastPath - before.RawFastPath,
			RawDecoded:  after.RawDecoded - before.RawDecoded,
			MapGroups:   after.MapGroups - before.MapGroups,
			LeavesFound: after.LeavesFound - before.LeavesFound,
		}
	}

	before := NestedTransferStatsSnapshot()
	require.Nil(t, FindTransferParams(map[string]any{"model": "m"}))
	require.Equal(t, NestedTransferStats{}, delta(before), "no nested group, no count")

	before = NestedTransferStatsSnapshot()
	cleanRaw := map[string]any{
		"sampling_params": json.RawMessage(`{"max_tokens":4,"extra_args":{"k":"v"}}`),
	}
	require.Nil(t, FindTransferParams(cleanRaw))
	require.Equal(t, NestedTransferStats{RawGroups: 1, RawFastPath: 1}, delta(before))

	before = NestedTransferStatsSnapshot()
	dirtyRaw := map[string]any{
		"sampling_params": json.RawMessage(`{"extra_args":{"kv_transfer_params":{},"k":"v"}}`),
	}
	require.Equal(t, []string{"sampling_params.extra_args.kv_transfer_params"}, StripTransferParams(dirtyRaw))
	require.Equal(t, NestedTransferStats{RawGroups: 2, RawDecoded: 2, LeavesFound: 1}, delta(before))

	before = NestedTransferStatsSnapshot()
	dirtyMap := map[string]any{
		"vllm_xargs": map[string]any{"ec_transfer_params": map[string]any{}, "k": "v"},
	}
	require.Equal(t, []string{"vllm_xargs.ec_transfer_params"}, FindTransferParams(dirtyMap))
	require.Equal(t, NestedTransferStats{MapGroups: 1, LeavesFound: 1}, delta(before))

	stats := NestedTransferStatsSnapshot()
	require.Equal(t, stats.RawGroups, stats.RawFastPath+stats.RawDecoded)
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

// oracleNestedKey is the per-entry walk that preceded the grouped walk,
// kept as the reference for the differential tests below. It must not be
// edited to match the grouped walk.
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

func oracleNestedIn(body map[string]any, strip bool) []string {
	var found []string
	paths := [][]string{{FieldVLLMXArgs}, {FieldSamplingParams, FieldExtraArgs}, {FieldSamplingParams, FieldVLLMXArgs}}
	for _, parents := range paths {
		for _, key := range []string{FieldKVTransferParams, FieldECTransferParams, FieldKVCacheReportMode} {
			if _, ok := oracleNestedKey(body, parents, key, strip); ok {
				found = append(found, strings.Join(parents, ".")+"."+key)
			}
		}
	}
	return found
}

// sanitizeSnapshot renders the nested parents with raw values verbatim, so
// whitespace, duplicate keys, and escapes in untouched objects are compared
// byte for byte rather than as decoded JSON.
func sanitizeSnapshot(t *testing.T, body map[string]any) string {
	t.Helper()
	var b strings.Builder
	for _, key := range []string{FieldVLLMXArgs, FieldSamplingParams} {
		value, ok := body[key]
		if !ok {
			continue
		}
		b.WriteString(key + "=")
		if raw, ok := value.(json.RawMessage); ok {
			b.Write(raw)
		} else {
			encoded, err := json.Marshal(value)
			require.NoError(t, err)
			b.Write(encoded)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func checkSanitizeDifferential(t *testing.T, build func() map[string]any) {
	t.Helper()
	body, oracle := build(), build()
	before := sanitizeSnapshot(t, body)
	require.Equal(t, oracleNestedIn(oracle, false), nestedTransferParamsIn(body, false), "find names")
	require.Equal(t, before, sanitizeSnapshot(t, body), "find must not mutate the body")
	require.Equal(t, oracleNestedIn(oracle, true), nestedTransferParamsIn(body, true), "strip names")
	require.Equal(t, sanitizeSnapshot(t, oracle), sanitizeSnapshot(t, body), "strip bytes")
	require.Nil(t, nestedTransferParamsIn(body, false), "find after strip")
}

func TestSanitizeDifferentialSeeds(t *testing.T) {
	sampling := []string{
		`{"extra_args":{"kv_transfer_params":{},"ec_transfer_params":{},"kv_cache_report_mode":"full","k":"v"},"vllm_xargs":{"kv_transfer_params":{},"ec_transfer_params":{},"kv_cache_report_mode":"full"}}`,
		`{"extra_args":{"\u006bv_transfer_params":{},"k":1},"vllm_xargs":{"kv\u005fcache_report_mode":"full"}}`,
		`{"extra\u005fargs":{"kv_transfer_params":{}},"vllm\u005fxargs":{"ec_transfer_params":{}}}`,
		`{"extra_args":{"k":"a\/b"},"vllm_xargs":{"k":"x\"y"}}`,
		`{"extra_args":{"k":"kv_transfer_params"},"vllm_xargs":{"k":"ec_transfer_params"}}`,
		`{"extra_args":{"kv_transfer_params":null,"kv_transfer_params":{"evil":1}}}`,
		`{"extra_args":{"kv_transfer_params":{"evil":1},"kv_transfer_params":null}}`,
		`{"extra_args":{"k":1},"extra_args":{"kv_transfer_params":{}}}`,
		`{"extra_args":{"kv_transfer_params":{}},"extra_args":{"k":1}}`,
		`{"extra_args":"{\"kv_transfer_params\":{}}","vllm_xargs":[1,2]}`,
		`{"extra_args":null,"vllm_xargs":42}`,
		`{"extra_args":{"kv_transfer_params":}}`,
		`{}`, `null`, ``, `{"extra_args":{}}`,
		`{"extra_args":{"KV_TRANSFER_PARAMS":{},"ｋv_transfer_params":{}}}`,
		`{"extra_args":{"sub":{"kv_transfer_params":{}}},"vllm_xargs":[{"kv_transfer_params":{}}]}`,
		`{"extra_args":{"kv_transfer_params":{},"k":1},"vllm_xargs":{ "k" : 1, "k" : 2, "e" : "\u0061" }}`,
		`{"extra_args":{"k":"\ud83d\ude00\ud83d","kv_transfer_params":{}}}`,
		"{\"extra_args\":{\"k\":\"\xff\",\"kv_transfer_params\":{}}}",
	}
	for _, raw := range sampling {
		checkSanitizeDifferential(t, func() map[string]any { return map[string]any{FieldSamplingParams: json.RawMessage(raw)} })
	}
	xargs := []string{
		`{"kv_transfer_params":{},"ec_transfer_params":{},"kv_cache_report_mode":"full","k":"v"}`,
		`{"\u006bv_transfer_params":{}}`, `{"kv_transfer_params":null,"kv_transfer_params":{}}`,
		`{"k":"a\\b"}`, `null`, `[]`, `{"sub":{"kv_transfer_params":{}}}`,
	}
	for _, raw := range xargs {
		checkSanitizeDifferential(t, func() map[string]any { return map[string]any{FieldVLLMXArgs: json.RawMessage(raw)} })
	}
	bodies := []func() map[string]any{
		func() map[string]any {
			return map[string]any{FieldSamplingParams: map[string]any{FieldExtraArgs: json.RawMessage(`{"kv_transfer_params":{},"k":1}`), FieldVLLMXArgs: map[string]any{"ec_transfer_params": map[string]any{}, "k": "v"}}}
		},
		func() map[string]any {
			return map[string]any{FieldVLLMXArgs: map[string]any{"kv_transfer_params": map[string]any{}, "k": "v"}, FieldSamplingParams: "not an object"}
		},
		func() map[string]any {
			return map[string]any{FieldVLLMXArgs: map[string]any{"kv_cache_report_mode": "full"}, FieldSamplingParams: json.RawMessage(`{"extra_args":{"kv_transfer_params":{}}}`)}
		},
	}
	for _, build := range bodies {
		checkSanitizeDifferential(t, build)
	}
}

// The gate only ever sees complete objects from a decoded envelope. Splitting
// a seed at every offset documents that parity: the reassembled object gives
// the unsplit verdict, and every proper prefix is absent and untouched.
func TestSanitizeChunkSplitParity(t *testing.T) {
	raw := `{"extra_args":{"\u006bv_transfer_params":{"k":"\ud83d\ude00"}},"vllm_xargs":{"k":1}}`
	for split := 0; split <= len(raw); split++ {
		joined := raw[:split] + raw[split:]
		checkSanitizeDifferential(t, func() map[string]any { return map[string]any{FieldSamplingParams: json.RawMessage(joined)} })
		prefix := raw[:split]
		checkSanitizeDifferential(t, func() map[string]any { return map[string]any{FieldSamplingParams: json.RawMessage(prefix)} })
	}
}

func FuzzSanitizeDifferential(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7})
	f.Add([]byte{9, 8, 7, 6, 5, 4, 3, 2})
	fragments := []string{
		`"kv_transfer_params":{}`, `"ec_transfer_params":null`, `"kv_cache_report_mode":"full"`,
		`"\u006bv_transfer_params":{}`, `"k":"kv_transfer_params"`, `"k":"a\/b"`, `"k":1`,
		`"sub":{"kv_transfer_params":{}}`, `"KV_TRANSFER_PARAMS":{}`, `"k":"\ud83d"`,
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		pick := func(offset int) string {
			parts := make([]string, 0, 4)
			for i := range 4 {
				var b byte
				if offset+i < len(data) {
					b = data[offset+i]
				}
				parts = append(parts, fragments[int(b)%len(fragments)])
			}
			return "{" + strings.Join(parts, ",") + "}"
		}
		extra, xargs := pick(0), pick(4)
		checkSanitizeDifferential(t, func() map[string]any {
			return map[string]any{
				FieldSamplingParams: json.RawMessage(`{"extra_args":` + extra + `,"vllm_xargs":` + xargs + `}`),
				FieldVLLMXArgs:      json.RawMessage(xargs),
			}
		})
	})
}
