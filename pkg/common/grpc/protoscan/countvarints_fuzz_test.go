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

// P6-07 fuzz harness (wave13, 2026-12-24). Harness only, never in
// patch.diff. COMPILE-UNVERIFIED: no Go toolchain on the wave13 host;
// first CCI run must compile+vet this file before any fuzz claim.
// Depends on countVarintsRefP607 from countvarints_oracle_test.go
// (same package/dir); copy both harness files together.
// Run: go test -run '^$' -fuzz FuzzCountVarintsP607 -fuzztime=10m \
//   ./pkg/common/grpc/protoscan/
// Any mismatch fires K1. Fuzz complements oracle v2 + 6/6 mutants.

import "testing"

func FuzzCountVarintsP607(f *testing.F) {
	// Seeds: empty, single terminal/continuation, lane-boundary sizes,
	// widths 1/2/3/5/10 varints, truncated tails.
	f.Add([]byte{})
	f.Add([]byte{0x00})
	f.Add([]byte{0x80})             // truncated -> 0
	f.Add([]byte{0x80, 0x01})       // width 2
	f.Add([]byte{0xff, 0xff, 0x03}) // width 3
	f.Add([]byte{0xff, 0xff, 0xff, 0xff, 0x0f})
	f.Add([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01})
	f.Add([]byte{1, 2, 3, 4, 5, 6, 7})       // <8B scalar tail
	f.Add([]byte{1, 2, 3, 4, 5, 6, 7, 8})    // exactly one word
	f.Add([]byte{1, 2, 3, 4, 5, 6, 7, 8, 9}) // word + tail
	f.Add([]byte{0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x01})
	f.Add([]byte{0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80}) // truncated word

	f.Fuzz(func(t *testing.T, packed []byte) {
		got := CountVarints(packed)
		if want := countVarintsRefP607(packed); got != want {
			t.Fatalf("CountVarints(% x) = %d, want %d", packed, got, want)
		}
		if got < 0 || got > len(packed) {
			t.Fatalf("CountVarints(% x) = %d outside [0,%d]", packed, got, len(packed))
		}
		if len(packed) > 0 && packed[len(packed)-1]&0x80 != 0 && got != 0 {
			t.Fatalf("truncated body % x: got %d, want 0", packed, got)
		}
	})
}
