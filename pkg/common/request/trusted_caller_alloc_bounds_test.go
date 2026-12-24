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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestTrustedCallerVerifyAllocBounds pins exact allocs/op for constant-work
// verify (256B body, 48B keys, profile "decode"). Allocs are deterministic,
// so this gates in CI where sec/op cannot. Ceilings are measured values from
// the earlier measurement (keys=1 9, keys=2 14, keys=8 44, identical first/last/none);
// lowering them requires a real alloc fix, raising them must be justified.
// B/op identity (672/1152/4032) is asserted by the benchstat CI job parsing
// BenchmarkTrustedCallerAuthVerify -benchmem output.
func TestTrustedCallerVerifyAllocBounds(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	body := make([]byte, 256)
	for i := range body {
		body[i] = byte(i)
	}
	cases := []struct {
		keys     int
		maxAlloc float64
	}{
		{1, 9},
		{2, 14},
		{8, 44},
	}
	for _, tc := range cases {
		keys := make([][]byte, tc.keys)
		for i := range keys {
			keys[i] = []byte(fmt.Sprintf("key-%044d", i)) // 48B
		}
		auth, err := NewTrustedCallerAuth(keys, time.Minute)
		require.NoError(t, err)
		signer, err := NewTrustedCallerAuth(keys[tc.keys-1:], time.Minute)
		require.NoError(t, err)
		sig := signer.SignAt("decode", now, body)
		require.NoError(t, auth.VerifyAt(sig, "decode", body, now))

		var verifyErr error
		allocs := testing.AllocsPerRun(50, func() {
			verifyErr = auth.VerifyAt(sig, "decode", body, now)
		})
		require.NoError(t, verifyErr)
		require.LessOrEqual(t, allocs, tc.maxAlloc,
			"keys=%d verify allocs/op %.0f exceeds bound %.0f", tc.keys, allocs, tc.maxAlloc)
		t.Logf("keys=%d allocs/op=%.0f bound=%.0f", tc.keys, allocs, tc.maxAlloc)
	}
}
