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

package engineadapter //nolint:testpackage // Tests access unexported helpers

import (
	"bytes"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"

	"github.com/llm-d/llm-d-router/pkg/kvcache/metrics"
	"github.com/llm-d/llm-d-router/pkg/kvevents"
)

func wireEncodingCount(engine, encoding, typePos, keys string) float64 {
	return testutil.ToFloat64(metrics.KVEventWireEncoding.WithLabelValues(engine, encoding, typePos, keys))
}

// Each case uses a label combination no parallel test in this package
// decodes, so the delta is exact despite the shared global counter.
func TestWireEncodingCounter(t *testing.T) {
	cases := []struct {
		name                            string
		engine, encoding, typePos, keys string
		parse                           func(t *testing.T) error
		wantErr                         bool
	}{
		{
			name: "vllm_map_type_first_one_key", engine: "vllm", encoding: "map", typePos: "first", keys: "1",
			parse: func(t *testing.T) error {
				payload := mapKeyBatch(t, func(encoder *msgpack.Encoder, _ *bytes.Buffer) {
					require.NoError(t, encoder.EncodeMapLen(1))
					require.NoError(t, encoder.EncodeString("type"))
					require.NoError(t, encoder.EncodeString("AllBlocksCleared"))
				})
				_, err := parseMapKeyBatch(t, payload)
				return err
			},
		},
		{
			name: "vllm_map_type_deferred_many_keys", engine: "vllm", encoding: "map", typePos: "deferred", keys: "12+",
			parse: func(t *testing.T) error {
				payload := mapKeyBatch(t, func(encoder *msgpack.Encoder, _ *bytes.Buffer) {
					require.NoError(t, encoder.EncodeMapLen(12))
					for _, field := range []struct {
						key   string
						value any
					}{
						{"block_hashes", []uint64{10}},
						{"parent_block_hash", uint64(9)},
						{"token_ids", []uint32{1}},
						{"block_size", 16},
						{"lora_id", 1},
						{"medium", "GPU"},
						{"lora_name", "lora-a"},
						{"extra_keys", []any{nil}},
						{"group_idx", 0},
						{"kv_cache_spec_kind", "full_attention"},
						{"locality", "local"},
					} {
						require.NoError(t, encoder.EncodeString(field.key))
						require.NoError(t, encoder.Encode(field.value))
					}
					require.NoError(t, encoder.EncodeString("type"))
					require.NoError(t, encoder.EncodeString("BlockStored"))
				})
				_, err := parseMapKeyBatch(t, payload)
				return err
			},
		},
		{
			name: "vllm_map_type_none", engine: "vllm", encoding: "map", typePos: "none", keys: "2-5",
			parse: func(t *testing.T) error {
				payload := mapKeyBatch(t, func(encoder *msgpack.Encoder, _ *bytes.Buffer) {
					require.NoError(t, encoder.EncodeMapLen(2))
					require.NoError(t, encoder.EncodeString("unknown_a"))
					require.NoError(t, encoder.EncodeInt(1))
					require.NoError(t, encoder.EncodeString("unknown_b"))
					require.NoError(t, encoder.EncodeInt(2))
				})
				_, err := parseMapKeyBatch(t, payload)
				return err
			},
			wantErr: true,
		},
		{
			name: "sglang_array_type_first_one_key", engine: "sglang", encoding: "array", typePos: "first", keys: "1",
			parse: func(t *testing.T) error {
				payload, err := msgpack.Marshal([]any{0.0, []any{[]any{"AllBlocksCleared"}}, nil})
				require.NoError(t, err)
				_, _, _, err = NewSGLangAdapter().ParseMessage(&kvevents.RawMessage{Payload: payload})
				return err
			},
		},
		{
			name: "sglang_map_type_first_six_keys", engine: "sglang", encoding: "map", typePos: "first", keys: "6-11",
			parse: func(t *testing.T) error {
				var buf bytes.Buffer
				encoder := msgpack.NewEncoder(&buf)
				require.NoError(t, encoder.EncodeArrayLen(3))
				require.NoError(t, encoder.EncodeFloat64(0))
				require.NoError(t, encoder.EncodeArrayLen(1))
				require.NoError(t, encoder.EncodeMapLen(6))
				for _, field := range []struct {
					key   string
					value any
				}{
					{"type", "BlockStored"},
					{"block_hashes", []uint64{10}},
					{"parent_block_hash", uint64(9)},
					{"token_ids", []uint32{1}},
					{"block_size", 16},
					{"medium", "GPU"},
				} {
					require.NoError(t, encoder.EncodeString(field.key))
					require.NoError(t, encoder.Encode(field.value))
				}
				require.NoError(t, encoder.EncodeNil())
				_, _, _, err := NewSGLangAdapter().ParseMessage(&kvevents.RawMessage{Payload: buf.Bytes()})
				return err
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := wireEncodingCount(tc.engine, tc.encoding, tc.typePos, tc.keys)
			err := tc.parse(t)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, before+1, wireEncodingCount(tc.engine, tc.encoding, tc.typePos, tc.keys))
		})
	}
}

// An event that fails mid-decode is not counted: its wire shape is not
// fully consumed. The map below would land in vllm/map/first/12+ if it
// were counted, a combination no parallel test decodes.
func TestWireEncodingCounterSkipsMidDecodeFailure(t *testing.T) {
	before := wireEncodingCount("vllm", "map", "first", "12+")
	payload := mapKeyBatch(t, func(encoder *msgpack.Encoder, _ *bytes.Buffer) {
		require.NoError(t, encoder.EncodeMapLen(12))
		require.NoError(t, encoder.EncodeString("type"))
		require.NoError(t, encoder.EncodeString("BlockStored"))
		require.NoError(t, encoder.EncodeString("block_hashes"))
		require.NoError(t, encoder.EncodeString("not-hashes"))
		for range 10 {
			require.NoError(t, encoder.EncodeString("unknown"))
			require.NoError(t, encoder.EncodeInt(1))
		}
	})
	_, err := parseMapKeyBatch(t, payload)
	require.Error(t, err)
	assert.Equal(t, before, wireEncodingCount("vllm", "map", "first", "12+"))
}
