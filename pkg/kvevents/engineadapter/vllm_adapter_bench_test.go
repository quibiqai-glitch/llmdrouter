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

package engineadapter //nolint:testpackage // Benchmarks access unexported functions

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/llm-d/llm-d-router/pkg/kvevents"
	"github.com/vmihailenco/msgpack/v5"
	"github.com/vmihailenco/msgpack/v5/msgpcode"
)

// buildBlockStoredPayload creates a BlockStored event with the given number of
// block hashes and token IDs, matching vLLM's array_like msgpack format.
func buildBlockStoredPayload(b *testing.B, numBlocks int, includeOptional, includeExtraKeys bool) []byte {
	b.Helper()

	hashes := make([]any, numBlocks)
	for i := range hashes {
		hashes[i] = uint64(1000 + i) //#nosec G115 -- bench test data, no overflow risk
	}

	tokens := make([]uint32, 64)
	for i := range tokens {
		tokens[i] = uint32(i + 1) //#nosec G115 -- bench test data, no overflow risk
	}

	event := []any{
		"BlockStored",
		hashes,
		uint64(999), // parent hash
		tokens,
		64, // block_size
	}

	if includeOptional {
		event = append(event, 42, "gpu", "lora-a")
	}

	if includeExtraKeys {
		extraKeys := make([]any, numBlocks)
		for i := range extraKeys {
			extraKeys[i] = []any{"uuid-" + fmt.Sprint(i), "salt"}
		}
		event = append(event, extraKeys)
	}

	data, err := msgpack.Marshal(event)
	if err != nil {
		b.Fatal(err)
	}
	return data
}

func buildMapBlockStoredPayload(b *testing.B, numBlocks int, includeExtraKeys bool) []byte {
	b.Helper()

	hashes := make([]any, numBlocks)
	for i := range hashes {
		hashes[i] = uint64(1000 + i) //#nosec G115 -- bench test data, no overflow risk
	}
	tokens := make([]uint32, 64)
	for i := range tokens {
		tokens[i] = uint32(i + 1) //#nosec G115 -- bench test data, no overflow risk
	}

	var extraKeys []any
	if includeExtraKeys {
		extraKeys = make([]any, numBlocks)
		for i := range extraKeys {
			extraKeys[i] = []any{"uuid-" + fmt.Sprint(i), "salt"}
		}
	}
	event := struct {
		Type              string   `msgpack:"type"`
		BlockHashes       []any    `msgpack:"block_hashes"`
		ParentBlockHash   uint64   `msgpack:"parent_block_hash"`
		TokenIDs          []uint32 `msgpack:"token_ids"`
		BlockSize         int      `msgpack:"block_size"`
		LoraID            int      `msgpack:"lora_id"`
		Medium            string   `msgpack:"medium"`
		LoraName          string   `msgpack:"lora_name"`
		ExtraKeys         []any    `msgpack:"extra_keys"`
		GroupIdx          int      `msgpack:"group_idx"`
		KVCacheSpecKind   string   `msgpack:"kv_cache_spec_kind"`
		KVCacheSpecWindow int      `msgpack:"kv_cache_spec_sliding_window"`
	}{
		Type:              "BlockStored",
		BlockHashes:       hashes,
		ParentBlockHash:   999,
		TokenIDs:          tokens,
		BlockSize:         64,
		LoraID:            42,
		Medium:            "gpu",
		LoraName:          "lora-a",
		ExtraKeys:         extraKeys,
		GroupIdx:          0,
		KVCacheSpecKind:   "sliding_window",
		KVCacheSpecWindow: 4096,
	}

	data, err := msgpack.Marshal(event)
	if err != nil {
		b.Fatal(err)
	}
	return data
}

// buildBatchPayload wraps individual events into a vLLM event batch.
func buildBatchPayload(b *testing.B, events [][]byte) []byte {
	b.Helper()

	rawEvents := make([]any, len(events))
	for i, ev := range events {
		rawEvents[i] = msgpack.RawMessage(ev)
	}

	batch := []any{
		1234567890.0, // timestamp
		rawEvents,
		nil, // data_parallel_rank
	}
	data, err := msgpack.Marshal(batch)
	if err != nil {
		b.Fatal(err)
	}
	return data
}

func BenchmarkDecodeVLLMEvent_MapEncoding(b *testing.B) {
	adapter := NewVLLMAdapter()
	payload := buildMapBlockStoredPayload(b, 64, true)

	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := adapter.decodeVLLMEvent(payload); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseMessage_MapEncoding(b *testing.B) {
	adapter := NewVLLMAdapter()
	events := make([][]byte, 100)
	for i := range events {
		events[i] = buildMapBlockStoredPayload(b, 4, true)
	}
	payload := buildBatchPayload(b, events)
	msg := &kvevents.RawMessage{Topic: "kv@pod-1@Qwen/Qwen3-32B", Payload: payload}

	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, _, err := adapter.ParseMessage(msg); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkDecodeVLLMEvent_SinglePass benchmarks single event decoding
// across vLLM v0.15.0 (minimal fields) and v0.18.0 (all fields) payloads.
func BenchmarkDecodeVLLMEvent_SinglePass(b *testing.B) {
	scenarios := []struct {
		name            string
		numBlocks       int
		includeOptional bool
		includeExtra    bool
	}{
		{"v0.15.0_minimal_1block", 1, false, false},
		{"v0.15.0_minimal_16blocks", 16, false, false},
		{"v0.18.0_full_1block", 1, true, true},
		{"v0.18.0_full_16blocks", 16, true, true},
		{"v0.18.0_full_64blocks", 64, true, true},
	}

	adapter := NewVLLMAdapter()

	for _, sc := range scenarios {
		b.Run(sc.name, func(b *testing.B) {
			payload := buildBlockStoredPayload(b, sc.numBlocks, sc.includeOptional, sc.includeExtra)
			b.ReportAllocs()
			b.SetBytes(int64(len(payload)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_, err := adapter.decodeVLLMEvent(payload)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkParseMessage_Batch benchmarks full batch ParseMessage (end-to-end).
func BenchmarkParseMessage_Batch(b *testing.B) {
	scenarios := []struct {
		name      string
		numEvents int
		optional  bool
		extraKeys bool
	}{
		{"v0.15.0_10events", 10, false, false},
		{"v0.15.0_100events", 100, false, false},
		{"v0.18.0_10events", 10, true, true},
		{"v0.18.0_100events", 100, true, true},
	}

	adapter := NewVLLMAdapter()

	for _, sc := range scenarios {
		b.Run(sc.name, func(b *testing.B) {
			events := make([][]byte, sc.numEvents)
			for i := range events {
				events[i] = buildBlockStoredPayload(b, 4, sc.optional, sc.extraKeys)
			}
			batchPayload := buildBatchPayload(b, events)
			msg := &kvevents.RawMessage{Topic: "kv@pod-1@Qwen/Qwen3-32B", Payload: batchPayload}

			b.ReportAllocs()
			b.SetBytes(int64(len(batchPayload)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_, _, _, err := adapter.ParseMessage(msg)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// buildMapKeyShapePayload hand-encodes the same 12-field BlockStored map
// event as buildMapBlockStoredPayload, with control over key order and key
// encoding. typeLast moves the "type" field to the end, so every other field
// is deferred by name before its schema is known. str8 writes every key with
// the Str8 header instead of the fixed-string header.
func buildMapKeyShapePayload(b *testing.B, typeLast, str8 bool) []byte {
	b.Helper()

	hashes := make([]any, 64)
	for i := range hashes {
		hashes[i] = uint64(1000 + i) //#nosec G115 -- bench test data, no overflow risk
	}
	tokens := make([]uint32, 64)
	for i := range tokens {
		tokens[i] = uint32(i + 1) //#nosec G115 -- bench test data, no overflow risk
	}
	extraKeys := make([]any, 64)
	for i := range extraKeys {
		extraKeys[i] = []any{"uuid-" + fmt.Sprint(i), "salt"}
	}

	fields := []struct {
		key   string
		value any
	}{
		{"type", "BlockStored"},
		{"block_hashes", hashes},
		{"parent_block_hash", uint64(999)},
		{"token_ids", tokens},
		{"block_size", 64},
		{"lora_id", 42},
		{"medium", "gpu"},
		{"lora_name", "lora-a"},
		{"extra_keys", extraKeys},
		{"group_idx", 0},
		{"kv_cache_spec_kind", "sliding_window"},
		{"kv_cache_spec_sliding_window", 4096},
	}
	if typeLast {
		fields = append(fields[1:], fields[0])
	}

	var payload bytes.Buffer
	encoder := msgpack.NewEncoder(&payload)
	if err := encoder.EncodeMapLen(len(fields)); err != nil {
		b.Fatal(err)
	}
	for _, field := range fields {
		if str8 {
			payload.WriteByte(msgpcode.Str8)
			payload.WriteByte(byte(len(field.key))) //#nosec G115 -- keys are at most 28 bytes
			payload.WriteString(field.key)
		} else if err := encoder.EncodeString(field.key); err != nil {
			b.Fatal(err)
		}
		if err := encoder.Encode(field.value); err != nil {
			b.Fatal(err)
		}
	}
	return payload.Bytes()
}

// BenchmarkDecodeVLLMEvent_MapKeyShapes measures map-key decoding cost for
// the key orders and encodings the map decoder handles: type tag first,
// type tag last (all other fields deferred by name), and Str8-encoded keys.
func BenchmarkDecodeVLLMEvent_MapKeyShapes(b *testing.B) {
	adapter := NewVLLMAdapter()
	shapes := []struct {
		name     string
		typeLast bool
		str8     bool
	}{
		{"type_first", false, false},
		{"type_last", true, false},
		{"str8_type_first", false, true},
		{"str8_type_last", true, true},
	}
	for _, shape := range shapes {
		b.Run(shape.name, func(b *testing.B) {
			payload := buildMapKeyShapePayload(b, shape.typeLast, shape.str8)
			if _, err := adapter.decodeVLLMEvent(payload); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.SetBytes(int64(len(payload)))
			b.ResetTimer()
			for b.Loop() {
				if _, err := adapter.decodeVLLMEvent(payload); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
