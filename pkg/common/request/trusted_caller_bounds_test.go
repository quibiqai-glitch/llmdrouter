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

func TestNewTrustedCallerAuth_Bounds(t *testing.T) {
	// Literal caps, not the constants: raising a cap must turn this red.
	mk := func(i int) []byte { return []byte(fmt.Sprintf("key-%028d", i)) }
	keys := make([][]byte, 9)
	for i := range keys {
		keys[i] = mk(i)
	}
	_, err := NewTrustedCallerAuth(keys, 0)
	require.ErrorContains(t, err, "at most 8 keys")
	_, err = NewTrustedCallerAuth([][]byte{mk(1), mk(2), mk(1)}, 0)
	require.ErrorContains(t, err, "duplicates")
	_, err = NewTrustedCallerAuth([][]byte{mk(1)}, 10*time.Minute+time.Second)
	require.ErrorContains(t, err, "at most 10m0s")
	auth, err := NewTrustedCallerAuth(keys[:8], 10*time.Minute)
	require.NoError(t, err)
	// Constant-work verify still accepts a proof from a non-first rotation key.
	signer, err := NewTrustedCallerAuth([][]byte{keys[3]}, 0)
	require.NoError(t, err)
	body := []byte(`{"model":"m"}`)
	require.NoError(t, auth.Verify(signer.Sign("profile", body), "profile", body))
}
