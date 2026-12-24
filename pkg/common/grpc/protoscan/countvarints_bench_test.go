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

package protoscan

// P6-07 bench v2 (2026-12-24). Primary BenchmarkCountVarints leaves are
// unchanged (16 regimes, same names) so benchstat shape matches CI v1
// (sha256 51caf35e...); v2 fixes the per-iteration global sink store
// (local accumulate, one store), asserts the expected count before
// timing (a wrong-count mutant can no longer bench "fast"), and adds
// BenchmarkP607Extra (small/unaligned/design-point regimes, not matched
// by the primary -bench regex). Absolute ns at 32B may shift vs CI v1
// from the sink fix alone; ratios + 0 allocs are the gate. Rerun owed.

import (
	"fmt"
	"testing"
)

var countVarintsSinkP607 int

func makeVarintBodyP607(size, width, off int) ([]byte, int) {
	b := make([]byte, size+off)
	want := 0
	for i := off; i < len(b); i++ {
		if (i-off+1)%width == 0 {
			b[i] = 0x01
		} else {
			b[i] = 0x80
		}
	}
	if size > 0 {
		b[len(b)-1] = 0x01
	}
	for _, c := range b[off:] {
		if c&0x80 == 0 {
			want++
		}
	}
	return b[off:], want
}

func runCountVarintsBenchP607(b *testing.B, body []byte, want int) {
	b.Helper()
	if got := CountVarints(body); got != want {
		b.Fatalf("pre-bench count len=%d got=%d want=%d", len(body), got, want)
	}
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	s := 0
	for i := 0; i < b.N; i++ {
		s += CountVarints(body)
	}
	countVarintsSinkP607 = s
}

func BenchmarkCountVarints(b *testing.B) {
	for _, size := range []int{32, 512, 8192, 65536} {
		for _, width := range []int{1, 2, 3, 5} {
			body, want := makeVarintBodyP607(size, width, 0)
			b.Run(fmt.Sprintf("size=%d/width=%d", size, width), func(b *testing.B) {
				runCountVarintsBenchP607(b, body, want)
			})
		}
	}
}

// Extra regimes v1 never measured: sub-word/small bodies (scalar-tail and
// loop-entry cost), unaligned bodies (real packed fields sit at arbitrary
// offsets in the message), and the 8192-token x 3B design point.
func BenchmarkP607Extra(b *testing.B) {
	for _, size := range []int{0, 1, 7, 8, 9, 16, 24, 128, 24576} {
		body, want := makeVarintBodyP607(size, 3, 0)
		b.Run(fmt.Sprintf("size=%d/width=3/off=0", size), func(b *testing.B) {
			runCountVarintsBenchP607(b, body, want)
		})
	}
	for _, size := range []int{512, 8192} {
		for _, off := range []int{1, 7} {
			body, want := makeVarintBodyP607(size, 3, off)
			b.Run(fmt.Sprintf("size=%d/width=3/off=%d", size, off), func(b *testing.B) {
				runCountVarintsBenchP607(b, body, want)
			})
		}
	}
}
