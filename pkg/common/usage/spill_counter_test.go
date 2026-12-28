/*
Copyright 2025 The llm-d Authors.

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

package usage

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

// OnSpill fires exactly once per response past the collect cap, with the
// kind of the path taken, and never at or below the cap.
func TestResponseWriter_OnSpill(t *testing.T) {
	withTestMaxObserveBytes(t)
	cached := 7

	run := func(t *testing.T, opts Options, size int, via string) []SpillKind {
		t.Helper()
		var kinds []SpillKind
		opts.OnSpill = func(k SpillKind) { kinds = append(kinds, k) }
		rec := httptest.NewRecorder()
		writer, finalize := NewResponseWriter(rec, opts, false)
		body := paddedUsageBody(size)
		switch via {
		case "write":
			for off := 0; off < len(body); off += 7 {
				end := min(off+7, len(body))
				if _, err := writer.Write([]byte(body[off:end])); err != nil {
					t.Fatalf("Write: %v", err)
				}
			}
		case "readfrom":
			if _, err := writer.(io.ReaderFrom).ReadFrom(struct{ io.Reader }{strings.NewReader(body)}); err != nil {
				t.Fatalf("ReadFrom: %v", err)
			}
		case "writerto":
			if _, err := writer.(io.ReaderFrom).ReadFrom(strings.NewReader(body)); err != nil {
				t.Fatalf("ReadFrom WriterTo: %v", err)
			}
		}
		if err := finalize(); err != nil {
			t.Fatalf("finalize: %v", err)
		}
		return kinds
	}

	for _, tc := range []struct {
		name string
		opts Options
		size int
		via  string
		want []SpillKind
	}{
		{"rewrite_at_cap_no_fire", Options{CachedTokens: &cached}, testMaxObserveBytes, "write", nil},
		{"rewrite_cap_plus_1_once_many_chunks", Options{CachedTokens: &cached}, 4 * testMaxObserveBytes, "write", []SpillKind{SpillRewrite}},
		{"rewrite_readfrom_once", Options{CachedTokens: &cached}, 4 * testMaxObserveBytes, "readfrom", []SpillKind{SpillRewrite}},
		{"rewrite_writerto_once", Options{CachedTokens: &cached}, 4 * testMaxObserveBytes, "writerto", []SpillKind{SpillRewrite}},
		{"passthrough_at_cap_no_fire", Options{OnUsage: func(map[string]any) {}}, testMaxObserveBytes, "write", nil},
		{"passthrough_cap_plus_1_once", Options{OnUsage: func(map[string]any) {}}, 4 * testMaxObserveBytes, "write", []SpillKind{SpillPassthrough}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := run(t, tc.opts, tc.size, tc.via)
			if len(got) != len(tc.want) {
				t.Fatalf("OnSpill kinds = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("OnSpill kinds = %v, want %v", got, tc.want)
				}
			}
		})
	}

	// A second response on a new writer fires again: the once is
	// per-response state, not package state.
	for i := 0; i < 2; i++ {
		if got := run(t, Options{CachedTokens: &cached}, 4*testMaxObserveBytes, "write"); len(got) != 1 {
			t.Fatalf("response %d: OnSpill fired %d times, want 1", i, len(got))
		}
	}

	// Nil callback: spill still forwards verbatim.
	rec := httptest.NewRecorder()
	writer, finalize := NewResponseWriter(rec, Options{CachedTokens: &cached}, false)
	body := paddedUsageBody(4 * testMaxObserveBytes)
	if _, err := writer.Write([]byte(body)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := finalize(); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if rec.Body.String() != body {
		t.Fatal("nil OnSpill: spilled body not verbatim")
	}
}
