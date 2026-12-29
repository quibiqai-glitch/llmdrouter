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

package engine

import (
	"testing"

	fwkrequest "github.com/llm-d/llm-d-router/pkg/epp/framework/common/request"
	fwkrh "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/requesthandling"
)

var usageValidationSink fwkrequest.Usage

// BenchmarkUsageValidation measures the usage merge and salvage helpers
// that run on every response, with well-formed counts. The derived-total
// rows leave TotalTokens unset so the total is computed, not copied.
func BenchmarkUsageValidation(b *testing.B) {
	b.Run("merge_usage_derived_total", func(b *testing.B) {
		src := fwkrequest.Usage{
			PromptTokens:       2901,
			CompletionTokens:   42,
			PromptTokenDetails: &fwkrequest.PromptTokenDetails{CachedTokens: 1024},
		}
		b.ReportAllocs()
		for b.Loop() {
			dst := fwkrequest.Usage{}
			mergeUsage(&dst, src)
			usageValidationSink = dst
		}
	})
	// Repeated merges into an accumulator that already has prompt-token
	// details reuse that allocation instead of copying per chunk. The
	// derived-total row above is the first merge, which still copies so
	// source mutation cannot rewrite the accumulated usage.
	b.Run("merge_usage_repeated_details", func(b *testing.B) {
		src := fwkrequest.Usage{
			PromptTokens:       2901,
			CompletionTokens:   42,
			PromptTokenDetails: &fwkrequest.PromptTokenDetails{CachedTokens: 1024},
		}
		dst := fwkrequest.Usage{
			PromptTokenDetails: &fwkrequest.PromptTokenDetails{CachedTokens: 1},
		}
		b.ReportAllocs()
		for b.Loop() {
			mergeUsage(&dst, src)
			usageValidationSink = dst
		}
	})
	b.Run("merge_disjoint_input", func(b *testing.B) {
		src := fwkrh.DisjointInputTokens{Uncached: 1877, CacheRead: 1024, CacheCreation: 128}
		b.ReportAllocs()
		for b.Loop() {
			dst := fwkrequest.Usage{CompletionTokens: 42}
			acc := fwkrh.DisjointInputTokens{}
			mergeDisjointInput(&dst, &acc, src)
			usageValidationSink = dst
		}
	})
	b.Run("merge_sample_completion", func(b *testing.B) {
		src := map[int]int{0: 42, 1: 37, 2: 51, 3: 29}
		acc := map[int]int{0: 42, 1: 37, 2: 51, 3: 29}
		b.ReportAllocs()
		for b.Loop() {
			dst := fwkrequest.Usage{PromptTokens: 2901}
			mergeSampleCompletionTokens(&dst, &acc, src, 0)
			usageValidationSink = dst
		}
	})
	b.Run("parse_salvaged_usage", func(b *testing.B) {
		obj := []byte(`{"prompt_tokens":2901,"completion_tokens":42,"total_tokens":2943,"prompt_tokens_details":{"cached_tokens":1024}}`)
		b.ReportAllocs()
		for b.Loop() {
			if usage := parseSalvagedUsage(obj); usage != nil {
				usageValidationSink = *usage
			}
		}
	})
}
