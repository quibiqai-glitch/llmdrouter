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
	"encoding/json"
	"testing"
)

// sanitizeBenchSink keeps benchmark results reachable so the measured call
// cannot be treated as dead.
var sanitizeBenchSink []string

// BenchmarkFindStripSanitize measures nested transfer-field sanitization on
// raw sampling_params: a clean object (gate must skip decoding), an object
// whose backslashes force the gate open without any leaf present, and a
// dirty object on both the find and strip paths.
func BenchmarkFindStripSanitize(b *testing.B) {
	clean := json.RawMessage(`{"max_tokens":4,"extra_args":{"temperature":0.7,"top_p":0.9},"vllm_xargs":{"k":"v"}}`)
	dirty := json.RawMessage(`{"max_tokens":4,"extra_args":{"kv_transfer_params":{"do_remote_prefill":true},"ec_transfer_params":{},"kv_cache_report_mode":"full"},"vllm_xargs":{"kv_transfer_params":{}}}`)
	backslash := json.RawMessage(`{"extra_args":{"k":"a\/b"},"vllm_xargs":{"k":"x\"y"}}`)
	cases := []struct {
		name  string
		raw   json.RawMessage
		strip bool
	}{
		{"find_clean_raw", clean, false},
		{"find_backslash_raw", backslash, false},
		{"find_dirty_raw", dirty, false},
		{"strip_dirty_raw", dirty, true},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			body := map[string]any{"model": "m", FieldSamplingParams: tc.raw}
			b.ReportAllocs()
			for b.Loop() {
				if tc.strip {
					body[FieldSamplingParams] = tc.raw
				}
				sanitizeBenchSink = nestedTransferParamsIn(body, tc.strip)
			}
		})
	}
}
