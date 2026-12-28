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

package kvblock

import (
	"hash/fnv"
	"math"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"

	"github.com/fxamacker/cbor/v2"
	"github.com/stretchr/testify/require"
)

// marshaledHash is the reference encoding the streaming hashers must match:
// FNV-64a over the canonical CBOR encoding of [parent, tokens, extra].
func marshaledHash(t *testing.T, parent uint64, tokens []uint32, extra interface{}) uint64 {
	t.Helper()
	encoder, err := cbor.CanonicalEncOptions().EncMode()
	require.NoError(t, err)
	b, err := encoder.Marshal([]interface{}{parent, tokens, extra})
	require.NoError(t, err)
	h := fnv.New64a()
	_, _ = h.Write(b)
	return h.Sum64()
}

// hashCBORFNVBlock must equal the marshaled CBOR-FNV hash for nil tokens and
// for every CBOR head size of the parent, of each token, and of the token
// count.
func TestHashCBORFNVBlockMatchesMarshaledHash(t *testing.T) {

	boundaries := []uint64{
		0, 23, 24, math.MaxUint8, math.MaxUint8 + 1, math.MaxUint16, math.MaxUint16 + 1,
		math.MaxUint32, math.MaxUint32 + 1, math.MaxUint64,
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for _, parent := range boundaries {
		require.Equal(t, marshaledHash(t, parent, nil, []MMHash(nil)), hashCBORFNVBlock(parent, nil), "parent=%d nil tokens", parent)
		require.Equal(t, marshaledHash(t, parent, []uint32{}, []MMHash(nil)), hashCBORFNVBlock(parent, []uint32{}), "parent=%d empty tokens", parent)
		for _, n := range []int{1, 16, 23, 24, 255, 256, 300, math.MaxUint16 + 1} {
			tokens := make([]uint32, n)
			for i := range tokens {
				b := boundaries[rng.IntN(len(boundaries))]
				tokens[i] = uint32(min(b, math.MaxUint32))
			}
			want := marshaledHash(t, parent, tokens, []MMHash(nil))
			require.Equal(t, want, hashCBORFNVBlock(parent, tokens), "parent=%d tokens=%d", parent, n)
		}
	}
}

// hashCBORFNVInit must equal the marshaled CBOR-FNV seed hash for every
// CBOR head size of the parent and of the model-name length.
func TestHashCBORFNVInitMatchesMarshaledHash(t *testing.T) {
	parents := []uint64{0, 23, 24, math.MaxUint8, math.MaxUint8 + 1,
		math.MaxUint16, math.MaxUint16 + 1, math.MaxUint32, math.MaxUint32 + 1, math.MaxUint64}
	models := []string{"", "m", "model", "org/model-\u00e9",
		strings.Repeat("a", 23), strings.Repeat("a", 24),
		strings.Repeat("a", 255), strings.Repeat("a", 256),
		strings.Repeat("a", math.MaxUint16), strings.Repeat("a", math.MaxUint16+1)}
	for _, parent := range parents {
		for _, model := range models {
			require.Equal(t, marshaledHash(t, parent, nil, model), hashCBORFNVInit(parent, model),
				"parent=%d modelLen=%d", parent, len(model))
		}
	}
}

// hashCBORFNVExtras must equal the marshaled hash for nil, empty, and
// populated extra lists, with and without a cache salt, across CBOR head
// sizes of the extra count and of each extra string length.
func TestHashCBORFNVExtrasMatchesMarshaledHash(t *testing.T) {
	tokens := []uint32{0, 23, 24, math.MaxUint16 + 1}
	long := strings.Repeat("a", 256)
	many := make([]MMHash, 24)
	for i := range many {
		many[i] = MMHash{Hash: "img"}
	}
	for _, tc := range []struct {
		name   string
		extras []MMHash
		salt   string
	}{
		{"nil", nil, ""},
		{"salt_only", nil, "salt"},
		{"empty", []MMHash{}, ""},
		{"empty_salt", []MMHash{}, "salt"},
		{"one", []MMHash{{Hash: "img-a"}}, ""},
		{"two_salt", []MMHash{{Hash: "a"}, {Hash: long}}, "salt"},
		{"many", many, ""},
		{"many_salt", many, long},
		{"multibyte", []MMHash{{Hash: "\u00e9"}, {Hash: "img-\u00e9"}}, "salt-\u00e9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.extras
			if tc.salt != "" {
				want = append(append([]MMHash{}, tc.extras...), MMHash{Hash: tc.salt})
			}
			got, err := hashCBORFNVExtras(7, tokens, tc.extras, tc.salt)
			require.NoError(t, err)
			require.Equal(t, marshaledHash(t, 7, tokens, want), got)
		})
	}
	for _, n := range []int{255, 256, math.MaxUint16, math.MaxUint16 + 1} {
		extras := make([]MMHash, n)
		for i := range extras {
			extras[i] = MMHash{Hash: "img"}
		}
		got, err := hashCBORFNVExtras(7, tokens, extras, "")
		require.NoError(t, err)
		require.Equal(t, marshaledHash(t, 7, tokens, extras), got, "extras=%d", n)
	}
}

// The streaming hasher encodes MMHash as the single-entry map
// {"Hash": value}; a new field must update fnvCBORMMHash in the same change.
func TestMMHashShapeMatchesStreamingEncoder(t *testing.T) {
	mmHashType := reflect.TypeOf(MMHash{})
	require.Equal(t, 1, mmHashType.NumField())
	require.Equal(t, "Hash", mmHashType.Field(0).Name)
	require.Equal(t, reflect.String, mmHashType.Field(0).Type.Kind())
}

// Invalid UTF-8 in the model name, an extra hash, or the cache salt is an
// error, never a silently hashed key.
func TestInvalidUTF8Rejected(t *testing.T) {
	processor, err := NewChunkedTokenDatabase(&TokenProcessorConfig{BlockSizeTokens: 4})
	require.NoError(t, err)
	tokens := make([]uint32, 8)

	keys, err := processor.TokensToKVBlockKeys(EmptyBlockHash, tokens, "\xff", nil)
	require.ErrorContains(t, err, "model name is not valid UTF-8")
	require.Nil(t, keys)

	keys, err = processor.TokensToKVBlockKeys(EmptyBlockHash, tokens, "model",
		[]*BlockExtraFeatures{{MMHashes: []MMHash{{Hash: "\xff"}}}, nil})
	require.ErrorContains(t, err, "extra hash is not valid UTF-8")
	require.Nil(t, keys)

	keys, err = processor.TokensToKVBlockKeys(EmptyBlockHash, tokens, "model",
		[]*BlockExtraFeatures{nil, {CacheSalt: "\xff"}})
	require.ErrorContains(t, err, "cache salt is not valid UTF-8")
	require.Nil(t, keys)
}

// The default chain must produce the keys of a chain built only from the
// marshaled hash, across text-only blocks, blocks with empty extra features,
// and multimodal blocks.
func TestTokensToKVBlockKeysCBORFNVMatchesMarshaledChain(t *testing.T) {
	processor, err := NewChunkedTokenDatabase(&TokenProcessorConfig{BlockSizeTokens: 4})
	require.NoError(t, err)
	db := processor.(*chunkedTokenDatabase)

	tokens := make([]uint32, 4*6)
	for i := range tokens {
		tokens[i] = uint32(i * 1000)
	}
	extras := []*BlockExtraFeatures{
		nil,
		{},
		{MMHashes: []MMHash{}},
		{MMHashes: []MMHash{{Hash: "img-a"}}},
		nil,
		{MMHashes: []MMHash{{Hash: "img-a"}, {Hash: "img-b"}}, CacheSalt: "salt"},
	}

	got, err := db.TokensToKVBlockKeys(EmptyBlockHash, tokens, "model", extras)
	require.NoError(t, err)

	want := make([]BlockHash, len(extras))
	parent := marshaledHash(t, db.initHash, nil, "model")
	for i, ef := range extras {
		var mm []MMHash
		if ef != nil {
			mm = ef.MMHashes
		}
		if ef != nil && ef.CacheSalt != "" {
			mm = append(append([]MMHash{}, mm...), MMHash{Hash: ef.CacheSalt})
		}
		parent = marshaledHash(t, parent, tokens[i*4:(i+1)*4], mm)
		want[i] = BlockHash(parent)
	}
	require.Equal(t, want, got)
}
