// Copyright 2026 The llm-d Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package request

import (
	"bytes"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

func benchKeys(n int) [][]byte {
	keys := make([][]byte, n)
	for i := range keys {
		keys[i] = []byte(fmt.Sprintf("key-%028d", i)) // 32B
	}
	return keys
}

var harnessSink error

// BenchmarkTrustedCallerVerify: 6 cells per fresh-153-bench-gate spec.
// 1KiB body, 32B keys, skew 60s, single-key signers.
func BenchmarkTrustedCallerVerify(b *testing.B) {
	body := bytes.Repeat([]byte("x"), 1024)
	cells := []struct {
		name    string
		nkeys   int
		signer  int // -1 = unknown key (nomatch)
		wantErr bool
	}{
		{"keys1_match", 1, 0, false},
		{"keys2_nomatch", 2, -1, true},
		{"keys4_nomatch", 4, -1, true},
		{"keys8_match_first", 8, 0, false},
		{"keys8_match_last", 8, 7, false},
		{"keys8_nomatch", 8, -1, true},
	}
	for _, c := range cells {
		b.Run(c.name, func(b *testing.B) {
			keys := benchKeys(c.nkeys)
			auth, err := NewTrustedCallerAuth(keys, 60*time.Second)
			if err != nil {
				b.Fatal(err)
			}
			signerKey := []byte(fmt.Sprintf("key-%028d", 999))
			if c.signer >= 0 {
				signerKey = keys[c.signer]
			}
			signer, err := NewTrustedCallerAuth([][]byte{signerKey}, 60*time.Second)
			if err != nil {
				b.Fatal(err)
			}
			now := time.Unix(1_700_000_000, 0)
			header := signer.SignAt("profile", now, body)
			if err := auth.VerifyAt(header, "profile", body, now); (err != nil) != c.wantErr {
				b.Fatalf("precheck err=%v wantErr=%v", err, c.wantErr)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				harnessSink = auth.VerifyAt(header, "profile", body, now)
			}
		})
	}
}

// FuzzTrustedCallerVerifyDifferential: multi-key (8) verdict must equal
// single-key oracle (signing key index 3) verdict for any presented body,
// profile, routing string, and verify-time offset. The proof is signed
// once over the seed body/profile/routing; fuzzed inputs are the
// presented values, so accept happens only on an exact replay inside
// the skew window and both verifiers must agree either way.
func FuzzTrustedCallerVerifyDifferential(f *testing.F) {
	f.Add([]byte(`{"model":"m"}`), "profile", "", 0, 0)
	f.Add([]byte("different body"), "profile", "", 0, 0)
	f.Add([]byte(`{"model":"m"}`), " profile ", "x-rollout-revision=ready", 61, 0)
	f.Add([]byte(`{"model":"m"}`), "other", "a=b", -61, 0)
	// Isolated skew boundary: exact replay at +-60s must accept (window
	// is inclusive), +-61s must reject as expired. The confounded seeds
	// above never exercise exact-replay expiry, so a seed-only run would
	// miss a boundary regression without these.
	f.Add([]byte(`{"model":"m"}`), "profile", "", 60, 0)
	f.Add([]byte(`{"model":"m"}`), "profile", "", -60, 0)
	f.Add([]byte(`{"model":"m"}`), "profile", "", 61, 0)
	f.Add([]byte(`{"model":"m"}`), "profile", "", -61, 0)
	// Isolated routing mismatch: exact body/profile/time, routing added
	// after signing (header was signed with no routing) must reject.
	f.Add([]byte(`{"model":"m"}`), "profile", "a=b", 0, 0)
	// Header corruption, otherwise exact replay: empty, truncated, and
	// version-prefix-stripped headers must reject in both verifiers.
	// The header was never mutated before wave7, so parse rejection was
	// unpinned by fuzz and a shared parse bug would pass agreement.
	f.Add([]byte(`{"model":"m"}`), "profile", "", 0, 1)
	f.Add([]byte(`{"model":"m"}`), "profile", "", 0, 2)
	f.Add([]byte(`{"model":"m"}`), "profile", "", 0, 3)
	keys := benchKeys(8)
	multi, err := NewTrustedCallerAuth(keys, 60*time.Second)
	if err != nil {
		f.Fatal(err)
	}
	single, err := NewTrustedCallerAuth([][]byte{keys[3]}, 60*time.Second)
	if err != nil {
		f.Fatal(err)
	}
	orig := []byte(`{"model":"m"}`)
	now := time.Unix(1_700_000_000, 0)
	header := single.SignAt("profile", now, orig)
	f.Fuzz(func(t *testing.T, body []byte, profile, routing string, tsOff, hdrMode int) {
		// uint conversion first: -math.MinInt overflows. Range -300..300s
		// straddles the 60s skew window on both sides.
		off := time.Duration(int(uint(tsOff)%601)-300) * time.Second
		// Corrupt the generated header deterministically (a literal
		// valid header cannot be seeded): 0 valid, 1 empty,
		// 2 truncated, 3 version prefix stripped. Modes 1-3 must
		// reject outright, not merely agree: agreement alone cannot
		// catch a parse bug shared by both verifiers.
		mode := int(uint(hdrMode) % 4)
		presented := header
		switch mode {
		case 1:
			presented = ""
		case 2:
			presented = header[:len(header)/2]
		case 3:
			presented = "v0=" + strings.TrimPrefix(header, "v1=") // wrong version either way; TrimPrefix alone could no-op
		}
		mErr := multi.verifyAt(presented, profile, body, now.Add(off), routing)
		sErr := single.verifyAt(presented, profile, body, now.Add(off), routing)
		if (mErr == nil) != (sErr == nil) {
			t.Fatalf("differential mismatch body=%q profile=%q routing=%q off=%s mode=%d multi=%v single=%v",
				body, profile, routing, off, mode, mErr, sErr)
		}
		if mode != 0 && mErr == nil {
			t.Fatalf("corrupt header accepted mode=%d header=%q", mode, presented)
		}
	})
}

// FuzzNewTrustedCallerAuthBounds: >8 keys, 0 keys, skew outside
// {0=default} U [1s,10m], key length <32B, duplicates rejected.
// Skew is fuzzed in milliseconds: whole seconds can never reach the
// sub-second region (0<skew<1s) that the 1s minimum must reject, and
// benchKeys' fixed 32B keys can never reach the short-key rejection.
func FuzzNewTrustedCallerAuthBounds(f *testing.F) {
	// Seeds are (n, skewMs, keyLen) at every literal edge.
	f.Add(1, 60000, 32)
	f.Add(8, 600000, 32)  // at both caps: accept
	f.Add(2, 0, 32)       // 0 selects the 60s default: accept
	f.Add(1, 1000, 32)    // at the 1s minimum: accept
	f.Add(1, 999, 32)     // sub-second: reject (unreachable in whole s)
	f.Add(1, -1, 32)      // negative skew: reject (unreachable pre-wave7)
	f.Add(1, -600000, 32) // negative at cap magnitude: sign, not size
	f.Add(9, 60000, 32)
	f.Add(1, 600001, 32)
	// Corner pair: at-cap keys with over-cap skew, over-cap keys with
	// at-cap skew — each cap must reject on its own at the other's edge.
	f.Add(8, 600001, 32)
	f.Add(9, 600000, 32)
	f.Add(0, 60000, 32)
	f.Add(1, 60000, 31) // one byte under the 32B minimum: reject
	f.Add(1, 60000, 0)
	f.Add(math.MinInt, 60000, 32)
	f.Add(1, math.MinInt, 32)
	f.Add(1, 60000, math.MinInt)
	f.Fuzz(func(t *testing.T, n, skewMs, keyLen int) {
		// uint conversion first: -math.MinInt overflows and stays negative.
		// Skew uses signed modulo (Go % keeps the dividend sign, and
		// MinInt % k cannot overflow): range -1200000..1200000ms, so
		// negative skew reaches the minimum check. Pre-wave7 the uint
		// mapping made every negative input a positive skew, leaving
		// negative rejection unpinned (unit test does not cover it).
		// Accepted skew residues fall to 599002/2400001; that thinner
		// accepted region is the price of the sign dimension.
		// keyLen 0..64 straddles the 32B minimum evenly.
		n = int(uint(n) % 17)
		skewMs %= 1200001
		keyLen = int(uint(keyLen) % 65)
		// Distinct keys of exactly keyLen bytes (fill byte = index+1),
		// so only length, never an accidental duplicate, decides here.
		keys := make([][]byte, n)
		for i := range keys {
			keys[i] = bytes.Repeat([]byte{byte(i + 1)}, keyLen)
		}
		_, err := NewTrustedCallerAuth(keys, time.Duration(skewMs)*time.Millisecond)
		// Literal bounds 8 keys / 32B / 1s / 600s: moving any constant
		// must turn this red. skewMs 0 selects the 60s default. Key
		// length is checked per key after the cap, so it only decides
		// inside 1..8 keys (at n>8 the cap error fires first either way).
		wantErr := n == 0 || n > 8 || keyLen < 32 || skewMs < 0 ||
			(skewMs > 0 && skewMs < 1000) || skewMs > 600000
		if (err != nil) != wantErr {
			t.Fatalf("n=%d skew=%dms keyLen=%d err=%v wantErr=%v", n, skewMs, keyLen, err, wantErr)
		}
		// Duplicate check only inside the cap with valid-length keys,
		// non-adjacent (last = first), pinned to the duplicate error:
		// at n>8 the cap error, and at keyLen<32 the length error on
		// key 0, would mask a broken duplicate check.
		if n >= 2 && n <= 8 && keyLen >= 32 {
			dup := make([][]byte, n)
			copy(dup, keys)
			dup[n-1] = dup[0]
			_, err := NewTrustedCallerAuth(dup, 60*time.Second)
			if err == nil || !strings.Contains(err.Error(), "duplicates") {
				t.Fatalf("non-adjacent duplicate not rejected as duplicate n=%d keyLen=%d err=%v", n, keyLen, err)
			}
		}
	})
}
