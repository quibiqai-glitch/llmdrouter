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
	"math"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// hashCBORFNVBlock must equal the marshaled CBOR-FNV hash for nil tokens and
// for every CBOR head size of the parent, of each token, and of the token
// count.
func TestHashCBORFNVBlockMatchesMarshaledHash(t *testing.T) {
	processor, err := NewChunkedTokenDatabase(nil)
	require.NoError(t, err)
	db := processor.(*chunkedTokenDatabase)

	boundaries := []uint64{
		0, 23, 24, math.MaxUint8, math.MaxUint8 + 1, math.MaxUint16, math.MaxUint16 + 1,
		math.MaxUint32, math.MaxUint32 + 1, math.MaxUint64,
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for _, parent := range boundaries {
		require.Equal(t, db.hash(parent, nil, []MMHash(nil)), hashCBORFNVBlock(parent, nil), "parent=%d nil tokens", parent)
		for _, n := range []int{1, 16, 23, 24, 255, 256, 300, math.MaxUint16 + 1} {
			tokens := make([]uint32, n)
			for i := range tokens {
				b := boundaries[rng.IntN(len(boundaries))]
				tokens[i] = uint32(min(b, math.MaxUint32))
			}
			want := db.hash(parent, tokens, []MMHash(nil))
			require.Equal(t, want, hashCBORFNVBlock(parent, tokens), "parent=%d tokens=%d", parent, n)
		}
	}
}

// The default chain must produce the keys of a chain built only from the
// marshaled hash, across text-only blocks, blocks with empty extra features,
// and multimodal blocks.
func TestTokensToKVBlockKeysCBORFNVMatchesMarshaledChain(t *testing.T) {
	processor, err := NewChunkedTokenDatabase(&TokenProcessorConfig{BlockSizeTokens: 4})
	require.NoError(t, err)
	db := processor.(*chunkedTokenDatabase)

	tokens := make([]uint32, 4*8)
	for i := range tokens {
		tokens[i] = uint32(i * 1000)
	}
	extras := []*BlockExtraFeatures{
		nil,
		{},
		{MMHashes: []MMHash{}},
		{MMHashes: []MMHash{{Hash: "img-a"}}},
		nil,
		{MMHashes: []MMHash{{Hash: "img-a"}, {Hash: "img-b"}}},
		{CacheSalt: "s"},
		{MMHashes: []MMHash{{Hash: "img-a"}}, CacheSalt: "s"},
	}

	got, err := db.TokensToKVBlockKeys(EmptyBlockHash, tokens, "model", extras)
	require.NoError(t, err)

	want := make([]BlockHash, len(extras))
	parent := db.hash(db.initHash, nil, "model")
	for i, ef := range extras {
		var mm []MMHash
		if ef != nil {
			mm = ef.MMHashes
			if ef.CacheSalt != "" {
				mm = append(append([]MMHash{}, mm...), MMHash{Hash: ef.CacheSalt})
			}
		}
		parent = db.hash(parent, tokens[i*4:(i+1)*4], mm)
		want[i] = BlockHash(parent)
	}
	require.Equal(t, want, got)
}

// hashCBORFNVBlockExtras must equal the marshaled CBOR-FNV hash for every
// extras shape, including the nil-versus-empty distinction, text-head
// boundaries, and hash strings that are not valid UTF-8 (the encoder feeds
// raw bytes, so the feeder must too).
func TestHashCBORFNVBlockExtrasMatchesMarshaledHash(t *testing.T) {
	processor, err := NewChunkedTokenDatabase(nil)
	require.NoError(t, err)
	db := processor.(*chunkedTokenDatabase)

	many := make([]MMHash, 24)
	for i := range many {
		many[i] = MMHash{Hash: strings.Repeat("x", i)}
	}
	extrasCases := [][]MMHash{
		nil,
		{},
		{{Hash: ""}},
		{{Hash: "img-a"}},
		{{Hash: "img-a"}, {Hash: "img-b"}},
		{{Hash: "s"}}, // cache-salt-only shape
		{{Hash: "sglang-bigram"}, {Hash: "16"}},
		{{Hash: "\xff\xfe invalid utf-8"}},
		{{Hash: "héllo-✓"}}, // head carries byte length, not rune count
		{{Hash: strings.Repeat("a", 23)}},
		{{Hash: strings.Repeat("a", 24)}},
		{{Hash: strings.Repeat("a", 255)}},
		{{Hash: strings.Repeat("a", 256)}},
		many[:23],
		many, // extras-count head boundary
	}
	tokens16 := make([]uint32, 16)
	for i := range tokens16 {
		tokens16[i] = uint32(i * 1000)
	}
	for _, parent := range []uint64{0, 23, 24, math.MaxUint64} {
		for _, tokens := range [][]uint32{nil, {}, tokens16} {
			for _, extras := range extrasCases {
				require.Equal(t, db.hash(parent, tokens, extras),
					hashCBORFNVBlockExtras(parent, tokens, extras),
					"parent=%d tokens=%d extras=%d", parent, len(tokens), len(extras))
			}
		}
	}
}

// Golden values pin the hash-key format itself: if the MMHash shape and the
// feeder ever change together, these fail, which is the point. Updating them
// requires flushing existing indexes in the same change.
func TestHashCBORFNVBlockExtrasGolden(t *testing.T) {
	tokens := make([]uint32, 16)
	for i := range tokens {
		tokens[i] = uint32(i * 1000)
	}
	for _, tc := range []struct {
		extras []MMHash
		want   uint64
	}{
		{[]MMHash{}, 6284251702534052653},
		{[]MMHash{{Hash: strings.Repeat("a", 64)}}, 4535283579350773423},
		{[]MMHash{{Hash: "s"}}, 1083241872505223131},
		{[]MMHash{{Hash: "img-a"}, {Hash: "img-b"}}, 5545556411778495422},
	} {
		require.Equal(t, tc.want, hashCBORFNVBlockExtras(12345, tokens, tc.extras))
	}
}

var hashCBORFNVBlockExtrasSink uint64

func BenchmarkHashCBORFNVBlockExtras(b *testing.B) {
	tokens := make([]uint32, 16)
	for i := range tokens {
		tokens[i] = uint32(i * 1000)
	}
	extras := []MMHash{{Hash: strings.Repeat("a", 64)}}
	b.ReportAllocs()
	for b.Loop() {
		hashCBORFNVBlockExtrasSink = hashCBORFNVBlockExtras(12345, tokens, extras)
	}
}

func BenchmarkHashCBORFNVBlockExtrasMarshaled(b *testing.B) {
	processor, err := NewChunkedTokenDatabase(nil)
	require.NoError(b, err)
	db := processor.(*chunkedTokenDatabase)
	tokens := make([]uint32, 16)
	for i := range tokens {
		tokens[i] = uint32(i * 1000)
	}
	extras := []MMHash{{Hash: strings.Repeat("a", 64)}}
	b.ReportAllocs()
	for b.Loop() {
		hashCBORFNVBlockExtrasSink = db.hash(12345, tokens, extras)
	}
}
