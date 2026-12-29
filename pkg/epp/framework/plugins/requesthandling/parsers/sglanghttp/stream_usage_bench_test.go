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

package sglanghttp

import (
	"context"
	"strings"
	"testing"
)

const intermediateEvent = "data: {\"text\":\"hello world, this is a streamed token delta with some text\",\"output_ids\":[1234],\"meta_info\":{\"id\":\"req-1\",\"prompt_tokens\":1024,\"completion_tokens\":42,\"cached_tokens\":512,\"finish_reason\":null}}\n\n"
const terminalEvent = "data: {\"text\":\"done\",\"output_ids\":[1235],\"meta_info\":{\"id\":\"req-1\",\"prompt_tokens\":1024,\"completion_tokens\":100,\"cached_tokens\":512,\"finish_reason\":{\"type\":\"stop\"}}}\n\n"

func BenchmarkParseStreamingResponse(b *testing.B) {
	headers := map[string]string{"Content-Type": "text/event-stream"}
	for _, tc := range []struct {
		name string
		body string
	}{
		{"intermediate_1", intermediateEvent},
		{"intermediate_100", strings.Repeat(intermediateEvent, 100)},
		{"terminal_1_in_100", strings.Repeat(intermediateEvent, 99) + terminalEvent},
	} {
		b.Run(tc.name, func(b *testing.B) {
			body := []byte(tc.body)
			p := &SGLangHTTPParser{}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				parsed, err := p.ParseResponse(context.Background(), body, headers, false)
				if err != nil || parsed == nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestParseStreamingResponseFinishReasonGate(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       string
		wantUsage  bool
		wantEvents int
	}{
		{"null only", intermediateEvent, false, 1},
		{"terminal", terminalEvent, true, 1},
		{"spaced terminal", "data: {\"meta_info\":{\"prompt_tokens\":1,\"completion_tokens\":2,\"finish_reason\" : {\"type\":\"stop\"}}}\n\n", true, 1},
		{"needle in text null real", "data: {\"text\":\"\\\"finish_reason\\\":{\\\"type\\\":\\\"stop\\\"}\",\"meta_info\":{\"prompt_tokens\":1,\"completion_tokens\":2,\"finish_reason\":null}}\n\n", false, 1},
		{"no finish_reason", "data: {\"text\":\"x\",\"meta_info\":{\"prompt_tokens\":1,\"completion_tokens\":2}}\n\n", false, 1},
		{"mixed", intermediateEvent + terminalEvent, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parsed := parseStreamingResponse([]byte(tc.body))
			if (parsed.Usage != nil) != tc.wantUsage {
				t.Fatalf("usage=%v want present=%v", parsed.Usage, tc.wantUsage)
			}
			if parsed.StreamedEvents != tc.wantEvents {
				t.Fatalf("events=%d want %d", parsed.StreamedEvents, tc.wantEvents)
			}
		})
	}
}
