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

// P6-07 oracle v2 (2026-12-24): superset of the CI v1 harness. CI build #1
// ran v1 (sha256 caab8b3c...); v2 adds spec cases, per-lane exhaustive
// bytes, unaligned offsets, every truncation prefix, and large lengths.
// Same test name so README commands are unchanged. Rerun owed on pin+patch.

import (
	"math/rand"
	"testing"
)

func countVarintsRefP607(packed []byte) int {
	if len(packed) > 0 && packed[len(packed)-1]&0x80 != 0 {
		return 0
	}
	n := 0
	for _, c := range packed {
		if c&0x80 == 0 {
			n++
		}
	}
	return n
}

func TestCountVarintsOracleP607(t *testing.T) {
	check := func(body []byte) {
		t.Helper()
		if got, want := CountVarints(body), countVarintsRefP607(body); got != want {
			head := body
			if len(head) > 64 {
				head = head[:64]
			}
			t.Fatalf("mismatch len=%d got=%d want=%d head=%x", len(body), got, want, head)
		}
	}
	// Spec cases with explicit expected values (not derived from the
	// reference, so a shared misreading of the truncated-tail rule fails).
	for _, tc := range []struct {
		body []byte
		want int
	}{
		{nil, 0},
		{[]byte{}, 0},
		{[]byte{0x00}, 1},
		{[]byte{0x7f}, 1},
		{[]byte{0x80}, 0},
		{[]byte{0x80, 0x01}, 1},
		{[]byte{0x01, 0x80}, 0},
		{[]byte{0xff, 0xff, 0x03}, 1},
		{[]byte{0x01, 0x02, 0x03}, 3},
		{[]byte{0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x01}, 1},
	} {
		if got := CountVarints(tc.body); got != tc.want {
			t.Fatalf("spec body=%x got=%d want=%d", tc.body, got, tc.want)
		}
	}
	// Every byte value in every lane of an 8-byte word (catches a mask
	// wrong in exactly one lane), at every unaligned offset.
	for lane := 0; lane < 8; lane++ {
		for v := 0; v < 256; v++ {
			for off := 0; off < 8; off++ {
				b := make([]byte, off+16)
				for i := range b {
					b[i] = 0x01
				}
				b[off+lane] = byte(v)
				check(b[off:])
			}
		}
	}
	for length := 0; length <= 130; length++ {
		b := make([]byte, length)
		for i := range b {
			b[i] = 0x01
		}
		check(b)
		for _, w := range []int{1, 2, 3, 5, 10} {
			b = make([]byte, length)
			for i := range b {
				if (i+1)%w == 0 {
					b[i] = 0x01
				} else {
					b[i] = 0x80
				}
			}
			check(b)
			if length > 0 {
				c := append([]byte(nil), b...)
				c[length-1] = 0x80
				check(c)
			}
		}
		b = make([]byte, length)
		for i := range b {
			if i%2 == 0 {
				b[i] = 0x80
			} else {
				b[i] = 0x7f
			}
		}
		check(b)
		b = make([]byte, length)
		for i := range b {
			b[i] = 0xff
		}
		check(b)
	}
	// Every truncation prefix of a width-3 body.
	full := make([]byte, 300)
	for i := range full {
		if (i+1)%3 == 0 {
			full[i] = 0x01
		} else {
			full[i] = 0x80
		}
	}
	for end := 0; end <= len(full); end++ {
		check(full[:end])
	}
	// Large lengths at/around the bench regimes (v1 random stopped at 4096).
	for _, length := range []int{511, 512, 513, 8191, 8192, 8193, 65535, 65536, 65537} {
		for _, w := range []int{1, 3, 10} {
			b := make([]byte, length)
			for i := range b {
				if (i+1)%w == 0 {
					b[i] = 0x01
				} else {
					b[i] = 0x80
				}
			}
			b[length-1] = 0x01
			check(b)
		}
	}
	rng := rand.New(rand.NewSource(607))
	for i := 0; i < 10000; i++ {
		length := rng.Intn(4097)
		b := make([]byte, length)
		for j := range b {
			b[j] = byte(rng.Intn(256))
		}
		check(b)
	}
}
