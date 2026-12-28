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

/*
Copyright 2025 The llm-d Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package openai

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/llm-d/llm-d-router/pkg/epp/framework/common/request"
)

// Regression test for #981: extractResponse must not panic when an upstream
// response uses non-conforming types for usage fields. Before the fix,
// each vector below crashed the goroutine processing the response via an
// unchecked type assertion.
func TestExtractUsage_MalformedFields_NoPanic(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "usage_field_is_string",
			body: `{"object":"chat.completion","usage":"oops"}`,
		},
		{
			name: "prompt_tokens_details_is_number",
			body: `{"object":"chat.completion","usage":{"prompt_tokens_details":0,"prompt_tokens":7}}`,
		},
		{
			name: "prompt_tokens_is_string",
			body: `{"object":"chat.completion","usage":{"prompt_tokens":"1024"}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("extractResponse panicked on %q: %v", tc.body, r)
				}
			}()
			_, _ = extractResponse([]byte(tc.body))
		})
	}
}

// Some non-conforming providers emit numeric usage fields as JSON strings;
// usage.Count coerces these rather than panicking.
func TestExtractUsage_StringCoercion(t *testing.T) {
	body := `{"object":"chat.completion","usage":{"prompt_tokens":"1024","completion_tokens":"7","total_tokens":"1031"}}`
	resp, err := extractResponse([]byte(body))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp == nil || resp.Usage == nil {
		t.Fatal("usage is nil")
	}
	u := resp.Usage
	if u.PromptTokens != 1024 {
		t.Errorf("PromptTokens = %d, want 1024", u.PromptTokens)
	}
	if u.CompletionTokens != 7 {
		t.Errorf("CompletionTokens = %d, want 7", u.CompletionTokens)
	}
	if u.TotalTokens != 1031 {
		t.Errorf("TotalTokens = %d, want 1031", u.TotalTokens)
	}
}

// The details object's cached count takes the same string form.
func TestExtractUsage_StringCachedTokens(t *testing.T) {
	body := `{"object":"chat.completion","usage":{"prompt_tokens":1024,"prompt_tokens_details":{"cached_tokens":"512"}}}`
	resp, err := extractResponse([]byte(body))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.Usage == nil || resp.Usage.PromptTokenDetails == nil {
		t.Fatal("usage or prompt token details is nil")
	}
	if resp.Usage.PromptTokenDetails.CachedTokens != 512 {
		t.Errorf("CachedTokens = %d, want 512", resp.Usage.PromptTokenDetails.CachedTokens)
	}
}

// A chat completion stream chunk reports usage in the same string form a
// non-streaming response does; both paths read it through usage.Count.
func TestExtractUsageStreaming_StringCoercion(t *testing.T) {
	body := "data: {\"id\":\"1\",\"choices\":[],\"usage\":{\"prompt_tokens\":\"1024\",\"completion_tokens\":\"7\",\"total_tokens\":\"1031\"}}\n\n"
	u := extractUsageStreaming([]byte(body))
	if u == nil {
		t.Fatal("usage is nil")
	}
	if u.PromptTokens != 1024 {
		t.Errorf("PromptTokens = %d, want 1024", u.PromptTokens)
	}
	if u.CompletionTokens != 7 {
		t.Errorf("CompletionTokens = %d, want 7", u.CompletionTokens)
	}
	if u.TotalTokens != 1031 {
		t.Errorf("TotalTokens = %d, want 1031", u.TotalTokens)
	}
}

// The SSE spec allows "data:" with no space after the colon; a stream chunk
// in that form reads the same as the spaced wire form.
func TestExtractUsageStreaming_NoSpaceDataLine(t *testing.T) {
	body := "data:{\"id\":\"1\",\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"total_tokens\":9}}\n\n"
	u := extractUsageStreaming([]byte(body))
	if u == nil {
		t.Fatal("usage is nil")
	}
	if u.PromptTokens != 7 {
		t.Errorf("PromptTokens = %d, want 7", u.PromptTokens)
	}
	if u.TotalTokens != 9 {
		t.Errorf("TotalTokens = %d, want 9", u.TotalTokens)
	}
}

func TestExtractUsageStreaming_UsageObjectGuard(t *testing.T) {
	tests := []struct {
		name  string
		chunk string
		want  *request.Usage
	}{
		{
			name:  "vllm_usage_null",
			chunk: "data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}],\"usage\":null}\n\n",
		},
		{
			name:  "python_spaced_usage_null",
			chunk: "data: {\"id\": \"chatcmpl-1\", \"choices\": [{\"delta\": {\"content\": \"hi\"}}], \"usage\": null}\n\n",
		},
		{
			name:  "whitespace_usage_null",
			chunk: "data: {\"id\":\"chatcmpl-1\",\"usage\" :\t null}\n\n",
		},
		{
			name:  "responses_created_null_usage",
			chunk: "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"usage\":null}}\n\n",
		},
		{
			name:  "responses_in_progress_null_usage",
			chunk: "event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_1\",\"usage\":null}}\n\n",
		},
		{
			name:  "escaped_json_in_content",
			chunk: "data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"delta\":{\"content\":\"\\\"usage\\\":{\\\"prompt_tokens\\\":1}\"}}]}\n\n",
		},
		{
			name:  "speech_audio_done_null_usage",
			chunk: "event: speech.audio.done\ndata: {\"type\":\"speech.audio.done\",\"usage\":null}\n\n",
		},
		{
			name:  "speech_audio_done_null_with_nested_object",
			chunk: "event: speech.audio.done\ndata: {\"type\":\"speech.audio.done\",\"usage\":null,\"meta\":{\"usage\":{\"prompt_tokens\":1}}}\n\n",
		},
		{
			name:  "spaced_usage_object",
			chunk: "data: {\"id\": \"chatcmpl-1\", \"choices\": [], \"usage\" : { \"prompt_tokens\": 7, \"completion_tokens\": 10, \"total_tokens\": 17 }}\n\n",
			want:  &request.Usage{PromptTokens: 7, CompletionTokens: 10, TotalTokens: 17},
		},
		{
			name:  "multi_key_null_then_real_usage",
			chunk: "data: {\"meta\":{\"usage\":null},\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":10,\"total_tokens\":17}}\n\n",
			want:  &request.Usage{PromptTokens: 7, CompletionTokens: 10, TotalTokens: 17},
		},
		{
			name:  "top_level_null_then_responses_completed",
			chunk: "event: response.completed\ndata: {\"usage\":null,\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":31,\"output_tokens\":3,\"total_tokens\":34}}}\n\n",
			want:  &request.Usage{PromptTokens: 31, CompletionTokens: 3, TotalTokens: 34},
		},
		{
			name: "multi_line_null_then_real_usage",
			chunk: "data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}],\"usage\":null}\n\n" +
				"data: {\"id\":\"chatcmpl-1\",\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":10,\"total_tokens\":17}}\n\n",
			want: &request.Usage{PromptTokens: 7, CompletionTokens: 10, TotalTokens: 17},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := extractUsageStreaming([]byte(tc.chunk))
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("extractUsageStreaming() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestExtractRawUsage(t *testing.T) {
	tests := []struct {
		name string
		raw  json.RawMessage
		want *request.Usage
	}{
		{name: "nil_raw", raw: nil},
		{name: "empty_raw", raw: json.RawMessage{}},
		{name: "null_raw", raw: json.RawMessage("null")},
		{name: "empty_object", raw: json.RawMessage("{}"), want: &request.Usage{}},
		{name: "string_value", raw: json.RawMessage(`"oops"`)},
		{name: "number_value", raw: json.RawMessage("123")},
		{name: "array_value", raw: json.RawMessage("[]")},
		{name: "invalid_json", raw: json.RawMessage("{bad")},
		{
			name: "string_coerced_counts",
			raw:  json.RawMessage(`{"input_tokens":"1024","output_tokens":"7","total_tokens":"1031"}`),
			want: &request.Usage{PromptTokens: 1024, CompletionTokens: 7, TotalTokens: 1031},
		},
		{
			name: "malformed_input_tokens_details",
			raw:  json.RawMessage(`{"input_tokens_details":0,"input_tokens":7}`),
			want: &request.Usage{PromptTokens: 7},
		},
		{
			name: "cached_tokens",
			raw:  json.RawMessage(`{"input_tokens":31,"output_tokens":3,"total_tokens":34,"input_tokens_details":{"cached_tokens":16}}`),
			want: &request.Usage{
				PromptTokens:       31,
				CompletionTokens:   3,
				TotalTokens:        34,
				PromptTokenDetails: &request.PromptTokenDetails{CachedTokens: 16},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := extractRawUsage(tc.raw)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("extractRawUsage() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestExtractUsageStreaming_NullUsageZeroAllocs(t *testing.T) {
	cases := []struct {
		name  string
		chunk []byte
	}{
		{
			name:  "vllm_usage_null",
			chunk: []byte("data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"delta\":{\"content\":\"hello\"}}],\"usage\":null}\n\n"),
		},
		{
			name:  "python_spaced_usage_null",
			chunk: []byte("data: {\"id\": \"chatcmpl-1\", \"choices\": [{\"delta\": {\"content\": \"hello\"}}], \"usage\": null}\n\n"),
		},
		{
			name:  "responses_early_null_usage",
			chunk: []byte("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"usage\":null}}\n\n"),
		},
		{
			name:  "plain_content_usage",
			chunk: []byte("data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"delta\":{\"content\":\"usage\"}}]}\n\n"),
		},
		{
			name:  "escaped_json_in_content",
			chunk: []byte("data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"delta\":{\"content\":\"\\\"usage\\\":{\\\"prompt_tokens\\\":1}\"}}]}\n\n"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			allocs := testing.AllocsPerRun(100, func() {
				if u := extractUsageStreaming(tc.chunk); u != nil {
					t.Fatalf("unexpected usage: %+v", u)
				}
			})
			if allocs != 0 {
				t.Errorf("extractUsageStreaming allocated %.1f times per call, want 0", allocs)
			}
		})
	}

	t.Run("parse_stream_response_matches_without_usage", func(t *testing.T) {
		parser := NewOpenAIParser()
		withoutUsage := []byte(`data: {"id":"chatcmpl-1","choices":[{"delta":{"content":"hello"}}]}`)
		withNullUsage := []byte(`data: {"id":"chatcmpl-1","choices":[{"delta":{"content":"hello"}}],"usage":null}`)

		baseAllocs := testing.AllocsPerRun(100, func() {
			if _, err := parser.parseStreamResponse(withoutUsage); err != nil {
				t.Fatal(err)
			}
		})
		nullAllocs := testing.AllocsPerRun(100, func() {
			if _, err := parser.parseStreamResponse(withNullUsage); err != nil {
				t.Fatal(err)
			}
		})
		if nullAllocs != baseAllocs {
			t.Errorf("parseStreamResponse on usage:null allocated %.1f times, want %.1f (same as without_usage)", nullAllocs, baseAllocs)
		}
	})
}

func TestExtractRawUsage_DirectDecodeAllocs(t *testing.T) {
	raw := json.RawMessage(`{"input_tokens":512,"output_tokens":128,"total_tokens":640,"input_tokens_details":{"cached_tokens":256}}`)

	// Direct decode stays under 8 allocs; the map[string]any decode it replaced
	// allocated over 15 for this shape.
	const maxDirectDecodeAllocs = 8
	allocs := testing.AllocsPerRun(100, func() {
		if u := extractRawUsage(raw); u == nil || u.PromptTokens != 512 {
			t.Fatalf("unexpected usage: %+v", u)
		}
	})
	if allocs > maxDirectDecodeAllocs {
		t.Errorf("extractRawUsage allocated %.1f times, ceiling %d", allocs, maxDirectDecodeAllocs)
	}
}

// Corpus for the streaming usage decode: presence, alias precedence, details
// overwrite, count coercion, and stream-event handling. Expected values are
// the behaviour of the map-based decode, except inner keys are matched
// case-insensitively like the outer event fields, an integer count past 2^53
// reads exactly instead of through float64, and a number past the float64
// range reads as a malformed count (or is ignored in an unknown field)
// instead of discarding the whole usage object.
func TestExtractUsageStreaming_Corpus(t *testing.T) {
	u := func(p, c, total, cached int) *request.Usage {
		out := &request.Usage{PromptTokens: p, CompletionTokens: c, TotalTokens: total}
		if cached >= 0 {
			out.PromptTokenDetails = &request.PromptTokenDetails{CachedTokens: cached}
		}
		return out
	}
	tests := []struct {
		name string
		body string
		want *request.Usage
	}{
		{"empty_object", `data: {"usage":{}}`, u(0, 0, 0, -1)},
		{"unknown_fields", `data: {"usage":{"unknown":{"a":[1,{"b":"}"}]},"prompt_tokens":7}}`, u(7, 0, 0, -1)},
		{"wrong_type_usage", `data: {"usage":"oops","response":{"usage":{"input_tokens":3}},"type":"response.completed"}`, u(3, 0, 0, -1)},
		{"array_usage", `data: {"usage":[]}`, nil},
		{"number_usage", `data: {"usage":123}`, nil},
		{"prompt_wins_over_input", `data: {"usage":{"prompt_tokens":1,"input_tokens":2,"completion_tokens":3,"output_tokens":4,"total_tokens":5}}`, u(1, 3, 5, -1)},
		{"null_prompt_falls_to_input", `data: {"usage":{"prompt_tokens":null,"input_tokens":2,"completion_tokens":null,"output_tokens":4}}`, u(2, 4, 0, -1)},
		{"malformed_prompt_no_fallback", `data: {"usage":{"prompt_tokens":"x","input_tokens":2,"completion_tokens":true,"output_tokens":4,"total_tokens":"x"}}`, u(0, 0, 0, -1)},
		{"details_cached_null", `data: {"usage":{"prompt_tokens_details":{"cached_tokens":null}}}`, u(0, 0, 0, 0)},
		{"input_details_overwrite_null", `data: {"usage":{"prompt_tokens_details":{"cached_tokens":9},"input_tokens_details":{"cached_tokens":null}}}`, u(0, 0, 0, 0)},
		{"input_details_empty_retains", `data: {"usage":{"prompt_tokens_details":{"cached_tokens":9},"input_tokens_details":{}}}`, u(0, 0, 0, 9)},
		{"input_details_wrong_type_retains", `data: {"usage":{"prompt_tokens_details":{"cached_tokens":9},"input_tokens_details":0}}`, u(0, 0, 0, 9)},
		{"input_details_malformed_cached_overwrites", `data: {"usage":{"prompt_tokens_details":{"cached_tokens":9},"input_tokens_details":{"cached_tokens":"x"}}}`, u(0, 0, 0, 0)},
		{"details_without_cached", `data: {"usage":{"prompt_tokens":7,"prompt_tokens_details":{}}}`, u(7, 0, 0, -1)},
		{"duplicate_details_last_wins", `data: {"usage":{"prompt_tokens_details":{"cached_tokens":9},"prompt_tokens_details":{}}}`, u(0, 0, 0, -1)},
		{"duplicate_count_last_wins", `data: {"usage":{"prompt_tokens":1,"prompt_tokens":2}}`, u(2, 0, 0, -1)},
		{"duplicate_usage_last_wins", `data: {"usage":{"prompt_tokens":1},"usage":{"prompt_tokens":2}}`, u(2, 0, 0, -1)},
		{"float_and_exponent_counts", `data: {"usage":{"prompt_tokens":100.0,"completion_tokens":1e3,"total_tokens":10e-1}}`, u(100, 1000, 1, -1)},
		{"string_counts", `data: {"usage":{"prompt_tokens":"1024","completion_tokens":"1e3","total_tokens":"+1"}}`, u(1024, 1000, 1, -1)},
		{"rejected_counts", `data: {"usage":{"prompt_tokens":-1,"completion_tokens":1.5,"total_tokens":1e100}}`, u(0, 0, 0, -1)},
		{"rejected_string_counts", `data: {"usage":{"prompt_tokens":" 1","completion_tokens":"NaN","total_tokens":""}}`, u(0, 0, 0, -1)},
		{"exact_past_float53", `data: {"usage":{"prompt_tokens":9007199254740993}}`, u(9007199254740993, 0, 0, -1)},
		{"inner_key_case_insensitive", `data: {"usage":{"Prompt_Tokens":7}}`, u(7, 0, 0, -1)},
		{"escaped_inner_key", `data: {"usage":{"prompt\u005ftokens":7}}`, u(7, 0, 0, -1)},
		{"speech_done_wrong_type_usage", "data: {\"type\":\"speech.audio.done\",\"usage\":\"oops\",\"meta\":{\"usage\":{\"prompt_tokens\":1}}}\n" + `data: {"usage":{"prompt_tokens":7}}`, nil},
		{"speech_non_done_skips", "data: {\"type\":\"speech.audio.delta\",\"usage\":{\"prompt_tokens\":7}}\n" + `data: {"usage":{"prompt_tokens":8}}`, u(8, 0, 0, -1)},
		{"responses_in_progress_ignored", `data: {"type":"response.in_progress","response":{"usage":{"input_tokens":3}}}`, nil},
		{"continuous_last_wins", "data: {\"usage\":{\"prompt_tokens\":1}}\n" + `data: {"usage":{"prompt_tokens":2}}`, u(2, 0, 0, -1)},
		{"wrong_type_type_skips_line", `data: {"type":123,"usage":{"prompt_tokens":7}}`, nil},
		{"wrong_type_response_skips_line", `data: {"response":"oops","usage":{"prompt_tokens":7}}`, nil},
		{"null_response_keeps_usage", `data: {"response":null,"usage":{"prompt_tokens":7}}`, u(7, 0, 0, -1)},
		{"overflow_count_preserves_rest", `data: {"usage":{"prompt_tokens":1e1000,"completion_tokens":3}}`, u(0, 3, 0, -1)},
		{"overflow_unknown_preserves_usage", `data: {"usage":{"unknown":1e1000,"prompt_tokens":7}}`, u(7, 0, 0, -1)},
		{"overflow_cached_reads_zero", `data: {"usage":{"prompt_tokens_details":{"cached_tokens":1e1000}}}`, u(0, 0, 0, 0)},
		{"fold_duplicate_last_wins", `data: {"usage":{"prompt_tokens":2,"Prompt_Tokens":1}}`, u(1, 0, 0, -1)},
		{"exact_max_int", `data: {"usage":{"prompt_tokens":9223372036854775807}}`, u(9223372036854775807, 0, 0, -1)},
		{"overflow_digit_run_preserves_rest", `data: {"usage":{"prompt_tokens":9223372036854775808,"completion_tokens":3}}`, u(0, 3, 0, -1)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := extractUsageStreaming([]byte(tc.body))
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("extractUsageStreaming() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// Differential check against the map-based decode. The generated domain is
// exact-case keys and counts the float64 decode reads exactly, so the three
// documented differences in TestExtractUsageStreaming_Corpus stay outside it;
// everything inside it must agree field for field, including which alias
// wins, whether details overwrite, and how a malformed count reads.
var (
	usageDiffFields = []string{
		"prompt_tokens", "input_tokens", "completion_tokens", "output_tokens",
		"total_tokens", "prompt_tokens_details", "input_tokens_details",
		"cached_tokens", "unknown",
	}
	usageDiffValues = []string{
		`null`, `0`, `7`, `-1`, `1.5`, `100.0`, `1e3`, `1e100`,
		`"1024"`, `"1e3"`, `"x"`, `""`, `" 7"`, `true`,
		`{}`, `[]`, `{"cached_tokens":9}`, `{"cached_tokens":null}`,
		`{"cached_tokens":"9"}`, `{"cached_tokens":"x"}`,
		`{"other":[1,{"b":"}"}]}`, `[1,{"cached_tokens":9}]`,
	}
)

func usageDiffObject(pairs [][2]int) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('"')
		b.WriteString(usageDiffFields[p[0]%len(usageDiffFields)])
		b.WriteString(`":`)
		b.WriteString(usageDiffValues[p[1]%len(usageDiffValues)])
	}
	b.WriteByte('}')
	return b.String()
}

// baselineExtractRawUsage is the map-based decode: unmarshal into
// map[string]any, then read the fields with usageFromFields.
func baselineExtractRawUsage(raw json.RawMessage) *request.Usage {
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil
	}
	return usageFromFields(fields)
}

func checkUsageDiff(t *testing.T, raw string) {
	t.Helper()
	want := baselineExtractRawUsage(json.RawMessage(raw))
	got := extractRawUsage(json.RawMessage(raw))
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("extractRawUsage(%s) mismatch vs baseline (-want +got):\n%s", raw, diff)
	}
}

// Every field with every value alone, and every ordered pair of fields with
// every pair of values: ordered pairs cover alias precedence, details
// overwrite in both orders, and duplicate keys (same field twice).
func TestExtractRawUsage_MatchesBaselineCorpus(t *testing.T) {
	cases := 0
	for f := range usageDiffFields {
		for v := range usageDiffValues {
			checkUsageDiff(t, usageDiffObject([][2]int{{f, v}}))
			cases++
		}
	}
	singles := cases
	for f1 := range usageDiffFields {
		for f2 := range usageDiffFields {
			for v1 := range usageDiffValues {
				for v2 := range usageDiffValues {
					checkUsageDiff(t, usageDiffObject([][2]int{{f1, v1}, {f2, v2}}))
					cases++
				}
			}
		}
	}
	for _, raw := range []string{
		``, `null`, `{}`, `[]`, `"oops"`, `123`, `true`, `{bad`, `{} {}`,
		` {"prompt_tokens":7} `,
	} {
		checkUsageDiff(t, raw)
		cases++
	}
	want := len(usageDiffFields)*len(usageDiffValues) +
		len(usageDiffFields)*len(usageDiffFields)*len(usageDiffValues)*len(usageDiffValues) + 10
	if cases != want {
		t.Fatalf("ran %d differential cases, want %d (singles %d)", cases, want, singles)
	}
	t.Logf("differential cases %d/%d (singles %d, ordered pairs %d, top-level 10)",
		cases, want, singles, cases-singles-10)
}

// FuzzExtractRawUsageMatchesBaseline builds usage objects from byte pairs
// (field, value), so mutation explores field order, duplicates, and longer
// sequences inside the same domain as the corpus above.
func FuzzExtractRawUsageMatchesBaseline(f *testing.F) {
	f.Add([]byte{})
	for field := range usageDiffFields {
		for value := range usageDiffValues {
			f.Add([]byte{byte(field), byte(value)})
		}
	}
	f.Add([]byte{0, 2, 1, 8, 2, 2, 3, 2, 4, 6})
	f.Add([]byte{5, 16, 6, 17})
	f.Add([]byte{5, 16, 6, 14})
	f.Add([]byte{0, 2, 0, 0, 1, 2})
	f.Fuzz(func(t *testing.T, data []byte) {
		pairs := make([][2]int, 0, 8)
		for i := 0; i+1 < len(data) && len(pairs) < 8; i += 2 {
			pairs = append(pairs, [2]int{int(data[i]), int(data[i+1])})
		}
		checkUsageDiff(t, usageDiffObject(pairs))
	})
}
