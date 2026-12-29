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

package engineadapter //nolint:testpackage // Tests access unexported functions

import (
	"bytes"
	"strings"
	"testing"

	"github.com/llm-d/llm-d-router/pkg/kvevents"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"
	"github.com/vmihailenco/msgpack/v5/msgpcode"
)

// mapKeyBatch wraps one hand-encoded map event in a vLLM batch envelope.
// writeEvent receives an encoder positioned at the event value.
func mapKeyBatch(t *testing.T, writeEvent func(*msgpack.Encoder, *bytes.Buffer)) []byte {
	t.Helper()
	var payload bytes.Buffer
	encoder := msgpack.NewEncoder(&payload)
	require.NoError(t, encoder.EncodeArrayLen(2))
	require.NoError(t, encoder.EncodeFloat64(0))
	require.NoError(t, encoder.EncodeArrayLen(1))
	writeEvent(encoder, &payload)
	return payload.Bytes()
}

func writeStr8Key(buf *bytes.Buffer, key string) {
	buf.WriteByte(msgpcode.Str8)
	buf.WriteByte(byte(len(key))) //#nosec G115 -- test keys are short
	buf.WriteString(key)
}

func parseMapKeyBatch(t *testing.T, payload []byte) (kvevents.EventBatch, error) {
	t.Helper()
	_, _, batch, err := NewVLLMAdapter().ParseMessage(&kvevents.RawMessage{Topic: "kv@pod-1@m", Payload: payload})
	return batch, err
}

// Deferred fields are stored by name before the tag arrives; the stored name
// must be a copy, because the next key reuses the same decode buffer.
func TestMapKeyDeferredFieldsKeepTheirNames(t *testing.T) {
	payload := mapKeyBatch(t, func(encoder *msgpack.Encoder, _ *bytes.Buffer) {
		require.NoError(t, encoder.EncodeMapLen(6))
		require.NoError(t, encoder.EncodeString("block_hashes"))
		require.NoError(t, encoder.Encode([]uint64{10, 11}))
		require.NoError(t, encoder.EncodeString("token_ids"))
		require.NoError(t, encoder.Encode([]uint32{1, 2, 3}))
		require.NoError(t, encoder.EncodeString("block_size"))
		require.NoError(t, encoder.EncodeInt(16))
		require.NoError(t, encoder.EncodeString("medium"))
		require.NoError(t, encoder.EncodeString("CPU"))
		require.NoError(t, encoder.EncodeString("extra_keys"))
		require.NoError(t, encoder.Encode([]any{[]any{"uuid-0", "salt"}}))
		require.NoError(t, encoder.EncodeString("type"))
		require.NoError(t, encoder.EncodeString("BlockStored"))
	})
	batch, err := parseMapKeyBatch(t, payload)
	require.NoError(t, err)
	require.Len(t, batch.Events, 1)
	stored, ok := batch.Events[0].(*kvevents.BlockStoredEvent)
	require.True(t, ok)
	assert.Equal(t, []uint64{10, 11}, stored.BlockHashes)
	assert.Equal(t, []uint32{1, 2, 3}, stored.Tokens)
	assert.Equal(t, 16, stored.BlockSize)
	assert.Equal(t, "CPU", stored.DeviceTier)
}

func TestMapKeyEncodingForms(t *testing.T) {
	for name, writeKey := range map[string]func(*bytes.Buffer, string){
		"str8": writeStr8Key,
		"bin8": func(buf *bytes.Buffer, key string) {
			buf.WriteByte(msgpcode.Bin8)
			buf.WriteByte(byte(len(key))) //#nosec G115 -- test keys are short
			buf.WriteString(key)
		},
	} {
		t.Run(name, func(t *testing.T) {
			payload := mapKeyBatch(t, func(encoder *msgpack.Encoder, buf *bytes.Buffer) {
				require.NoError(t, encoder.EncodeMapLen(5))
				writeKey(buf, "type")
				require.NoError(t, encoder.EncodeString("BlockStored"))
				writeKey(buf, "block_hashes")
				require.NoError(t, encoder.Encode([]uint64{7}))
				writeKey(buf, "token_ids")
				require.NoError(t, encoder.Encode([]uint32{9}))
				writeKey(buf, "block_size")
				require.NoError(t, encoder.EncodeInt(4))
				writeKey(buf, "kv_cache_spec_sliding_window")
				require.NoError(t, encoder.EncodeInt(128))
			})
			batch, err := parseMapKeyBatch(t, payload)
			require.NoError(t, err)
			require.Len(t, batch.Events, 1)
			stored, ok := batch.Events[0].(*kvevents.BlockStoredEvent)
			require.True(t, ok)
			assert.Equal(t, []uint64{7}, stored.BlockHashes)
			require.NotNil(t, stored.KVCacheSpecSlidingWindowSize)
			assert.Equal(t, 128, *stored.KVCacheSpecSlidingWindowSize)
		})
	}
}

func TestMapKeyUnknownAndBoundaryKeysSkipped(t *testing.T) {
	payload := mapKeyBatch(t, func(encoder *msgpack.Encoder, buf *bytes.Buffer) {
		require.NoError(t, encoder.EncodeMapLen(7))
		require.NoError(t, encoder.EncodeString("type"))
		require.NoError(t, encoder.EncodeString("AllBlocksCleared"))
		for _, key := range []string{"", strings.Repeat("a", 32), strings.Repeat("b", 33), strings.Repeat("c", 40)} {
			writeStr8Key(buf, key)
			require.NoError(t, encoder.EncodeInt(1))
		}
		// Str16 unknown key and nil key keep their previous handling.
		buf.WriteByte(msgpcode.Str16)
		buf.Write([]byte{0, 5})
		buf.WriteString("later")
		require.NoError(t, encoder.EncodeInt(2))
		require.NoError(t, encoder.EncodeNil())
		require.NoError(t, encoder.EncodeInt(3))
	})
	batch, err := parseMapKeyBatch(t, payload)
	require.NoError(t, err)
	require.Len(t, batch.Events, 1)
	_, ok := batch.Events[0].(*kvevents.AllBlocksClearedEvent)
	assert.True(t, ok)
}

func TestMapKeyErrorsKeepFieldName(t *testing.T) {
	t.Run("duplicate_type_str8", func(t *testing.T) {
		payload := mapKeyBatch(t, func(encoder *msgpack.Encoder, buf *bytes.Buffer) {
			require.NoError(t, encoder.EncodeMapLen(2))
			require.NoError(t, encoder.EncodeString("type"))
			require.NoError(t, encoder.EncodeString("AllBlocksCleared"))
			writeStr8Key(buf, "type")
			require.NoError(t, encoder.EncodeString("AllBlocksCleared"))
		})
		_, err := parseMapKeyBatch(t, payload)
		require.ErrorContains(t, err, `more than one "type" tag`)
	})

	t.Run("known_field_wrong_value_type", func(t *testing.T) {
		payload := mapKeyBatch(t, func(encoder *msgpack.Encoder, _ *bytes.Buffer) {
			require.NoError(t, encoder.EncodeMapLen(2))
			require.NoError(t, encoder.EncodeString("type"))
			require.NoError(t, encoder.EncodeString("BlockStored"))
			require.NoError(t, encoder.EncodeString("block_hashes"))
			require.NoError(t, encoder.EncodeString("not-hashes"))
		})
		_, err := parseMapKeyBatch(t, payload)
		require.ErrorContains(t, err, `"block_hashes"`)
	})

	t.Run("long_unknown_key_truncated_value", func(t *testing.T) {
		longKey := strings.Repeat("u", 40)
		payload := mapKeyBatch(t, func(encoder *msgpack.Encoder, buf *bytes.Buffer) {
			require.NoError(t, encoder.EncodeMapLen(2))
			require.NoError(t, encoder.EncodeString("type"))
			require.NoError(t, encoder.EncodeString("AllBlocksCleared"))
			writeStr8Key(buf, longKey)
			require.NoError(t, encoder.EncodeArrayLen(2))
			require.NoError(t, encoder.EncodeInt(1))
			// Second array element missing: the skip runs into the batch end.
		})
		_, err := parseMapKeyBatch(t, payload)
		require.ErrorContains(t, err, `"`+longKey+`"`)
	})

	t.Run("integer_key", func(t *testing.T) {
		payload := mapKeyBatch(t, func(encoder *msgpack.Encoder, _ *bytes.Buffer) {
			require.NoError(t, encoder.EncodeMapLen(1))
			require.NoError(t, encoder.EncodeInt(7))
			require.NoError(t, encoder.EncodeInt(1))
		})
		_, err := parseMapKeyBatch(t, payload)
		require.ErrorContains(t, err, "map-encoded event field name")
	})

	t.Run("truncated_str8_long_key", func(t *testing.T) {
		payload := mapKeyBatch(t, func(encoder *msgpack.Encoder, buf *bytes.Buffer) {
			require.NoError(t, encoder.EncodeMapLen(1))
			buf.WriteByte(msgpcode.Str8)
			buf.WriteByte(40)
			buf.WriteString("short")
		})
		_, err := parseMapKeyBatch(t, payload)
		require.ErrorContains(t, err, "map-encoded event field name")
	})
}

// Every known field name must borrow the reusable buffer: shrinking
// maxMapKeyBytes below the longest name (28) silently reintroduces
// one allocation per long key with no correctness change.
func TestDecodeMapKeyBorrowsKnownFieldNames(t *testing.T) {
	for _, name := range []string{
		"type", "block_hashes", "parent_block_hash", "token_ids",
		"block_size", "lora_id", "medium", "lora_name", "extra_keys",
		"group_idx", "kv_cache_spec_kind",
		"kv_cache_spec_sliding_window", "locality", "ownership",
		"session_id", "mm_routing_spans", "request_cache_salt",
		"cache_salt",
	} {
		for _, writeKey := range []func(*bytes.Buffer, string){
			func(buf *bytes.Buffer, key string) {
				buf.WriteByte(0xa0 | byte(len(key))) // fixed-string
				buf.WriteString(key)
			},
			writeStr8Key,
		} {
			var buf bytes.Buffer
			writeKey(&buf, name)
			var keyBuf [maxMapKeyBytes]byte
			borrowed, raw, owned, err := decodeMapKey(
				msgpack.NewDecoder(&buf), &keyBuf)
			require.NoError(t, err, name)
			require.Equal(t, len(name), borrowed, name)
			require.Nil(t, raw, name)
			require.Empty(t, owned, name)
			require.Equal(t, name, string(keyBuf[:borrowed]))
		}
	}
}
