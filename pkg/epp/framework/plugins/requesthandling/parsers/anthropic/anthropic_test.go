/*
Copyright 2025 The llm-d Authors.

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

package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
	v1 "sigs.k8s.io/gateway-api-inference-extension/api/v1"

	reqcommon "github.com/llm-d/llm-d-router/pkg/common/request"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/common/request"
	fwkplugin "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/plugin"
	fwkrh "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/requesthandling"
)

func TestAnthropicParser_RequestFieldErrors(t *testing.T) {
	for _, tt := range []struct {
		name      string
		body      string
		wantField string
		wantErr   string
	}{
		{name: "tools type", body: `{"messages":[{"role":"user","content":"hello"}],"tools":{}}`, wantField: "tools"},
		{name: "nested tool name type", body: `{"messages":[{"role":"user","content":"hello"}],"tools":[{"name":123}]}`, wantField: "tools"},
		{name: "message role type", body: `{"messages":[{"role":123}],"tools":[]}`, wantField: "messages"},
		{name: "missing messages", body: `{"tools":[]}`},
		{name: "only_case_variant_Messages", body: `{"Messages":[{"role":"user","content":"hi"}]}`, wantErr: "invalid messages request: must have at least one message"},
		{name: "malformed JSON", body: `{"tools":[`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewAnthropicParser().ParseRequest(context.Background(), []byte(tt.body), map[string]string{":path": reqcommon.PathMessages})
			require.Error(t, err)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			}
			var fieldErr *fwkrh.RequestFieldError
			require.Equal(t, tt.wantField != "", errors.As(err, &fieldErr))
			if tt.wantField != "" {
				field, _, _ := strings.Cut(fieldErr.Field, ".")
				require.Equal(t, tt.wantField, field)
				require.ErrorIs(t, err, fieldErr.Err)
			}
		})
	}
}

func TestAnthropicParser_NoPriorityRewrite(t *testing.T) {
	// The Anthropic messages schema has no priority field and ignores extra keys.
	var parser any = NewAnthropicParser()
	_, ok := parser.(fwkrh.PriorityRewriter)
	assert.False(t, ok, "anthropic-parser must not advertise PriorityRewriter")
}

func TestNewAnthropicParser(t *testing.T) {
	parser := NewAnthropicParser()

	expectedName := fwkplugin.TypedName{
		Type: AnthropicParserType,
		Name: AnthropicParserType,
	}

	if diff := cmp.Diff(expectedName, parser.TypedName()); diff != "" {
		t.Errorf("TypedName() mismatch (-want +got):\n%s", diff)
	}
}

func TestAnthropicParser_ParseRequest(t *testing.T) {
	parser := NewAnthropicParser()

	tests := []struct {
		name    string
		headers map[string]string
		body    map[string]any
		want    *request.InferenceRequestBody
		wantErr bool
	}{
		{
			name:    "stream flag that is not a boolean is rejected",
			headers: map[string]string{":path": "/v1/messages"},
			body: map[string]any{
				"model":      "claude-sonnet-4-6",
				"max_tokens": float64(1024),
				"messages":   []any{map[string]any{"role": "user", "content": "Hello"}},
				"stream":     "true",
			},
			wantErr: true,
		},
		{
			name:    "simple text messages",
			headers: map[string]string{":path": "/v1/messages"},
			body: map[string]any{
				"model":      "claude-sonnet-4-6",
				"max_tokens": float64(1024),
				"messages": []any{
					map[string]any{"role": "user", "content": "Hello, Claude"},
				},
			},
			want: &request.InferenceRequestBody{
				MaxOutputTokens: ptr.To(int64(1024)),
				Messages: &request.MessagesRequest{
					Messages: []request.AnthropicMessage{
						{Role: "user", Content: request.AnthropicContent{Raw: "Hello, Claude"}},
					},
				},
				Payload: request.PayloadMap{
					"model":      "claude-sonnet-4-6",
					"max_tokens": json.Number("1024"),
					"messages": []any{
						map[string]any{"role": "user", "content": "Hello, Claude"},
					},
				},
			},
		},
		{
			name:    "structured content blocks",
			headers: map[string]string{":path": "/v1/messages"},
			body: map[string]any{
				"model":      "claude-sonnet-4-6",
				"max_tokens": float64(1024),
				"messages": []any{
					map[string]any{
						"role": "user",
						"content": []any{
							map[string]any{"type": "text", "text": "Describe this image"},
						},
					},
				},
			},
			want: &request.InferenceRequestBody{
				MaxOutputTokens: ptr.To(int64(1024)),
				Messages: &request.MessagesRequest{
					Messages: []request.AnthropicMessage{
						{Role: "user", Content: request.AnthropicContent{
							Structured: []request.AnthropicContentBlock{
								{Type: "text", Text: "Describe this image"},
							},
						}},
					},
				},
				Payload: request.PayloadMap{
					"model":      "claude-sonnet-4-6",
					"max_tokens": json.Number("1024"),
					"messages": []any{
						map[string]any{
							"role": "user",
							"content": []any{
								map[string]any{"type": "text", "text": "Describe this image"},
							},
						},
					},
				},
			},
		},
		{
			name:    "system prompt as string",
			headers: map[string]string{":path": "/v1/messages"},
			body: map[string]any{
				"model":      "claude-sonnet-4-6",
				"max_tokens": float64(1024),
				"system":     "You are a helpful assistant.",
				"messages": []any{
					map[string]any{"role": "user", "content": "Hello"},
				},
			},
			want: &request.InferenceRequestBody{
				MaxOutputTokens: ptr.To(int64(1024)),
				Messages: &request.MessagesRequest{
					System: request.AnthropicContent{Raw: "You are a helpful assistant."},
					Messages: []request.AnthropicMessage{
						{Role: "user", Content: request.AnthropicContent{Raw: "Hello"}},
					},
				},
				Payload: request.PayloadMap{
					"model":      "claude-sonnet-4-6",
					"max_tokens": json.Number("1024"),
					"system":     "You are a helpful assistant.",
					"messages": []any{
						map[string]any{"role": "user", "content": "Hello"},
					},
				},
			},
		},
		{
			name:    "system prompt as content blocks",
			headers: map[string]string{":path": "/v1/messages"},
			body: map[string]any{
				"model":      "claude-sonnet-4-6",
				"max_tokens": float64(1024),
				"system": []any{
					map[string]any{"type": "text", "text": "You are a helpful assistant."},
				},
				"messages": []any{
					map[string]any{"role": "user", "content": "Hello"},
				},
			},
			want: &request.InferenceRequestBody{
				MaxOutputTokens: ptr.To(int64(1024)),
				Messages: &request.MessagesRequest{
					System: request.AnthropicContent{
						Structured: []request.AnthropicContentBlock{
							{Type: "text", Text: "You are a helpful assistant."},
						},
					},
					Messages: []request.AnthropicMessage{
						{Role: "user", Content: request.AnthropicContent{Raw: "Hello"}},
					},
				},
				Payload: request.PayloadMap{
					"model":      "claude-sonnet-4-6",
					"max_tokens": json.Number("1024"),
					"system": []any{
						map[string]any{"type": "text", "text": "You are a helpful assistant."},
					},
					"messages": []any{
						map[string]any{"role": "user", "content": "Hello"},
					},
				},
			},
		},
		{
			name:    "message with image content",
			headers: map[string]string{":path": "/v1/messages"},
			body: map[string]any{
				"model":      "claude-sonnet-4-6",
				"max_tokens": float64(1024),
				"messages": []any{
					map[string]any{
						"role": "user",
						"content": []any{
							map[string]any{
								"type": "image",
								"source": map[string]any{
									"type":       "base64",
									"media_type": "image/png",
									"data":       "iVBORw0KGgo=",
								},
							},
							map[string]any{"type": "text", "text": "What is in this image?"},
						},
					},
				},
			},
			want: &request.InferenceRequestBody{
				MaxOutputTokens: ptr.To(int64(1024)),
				Messages: &request.MessagesRequest{
					Messages: []request.AnthropicMessage{
						{Role: "user", Content: request.AnthropicContent{
							Structured: []request.AnthropicContentBlock{
								{
									Type: "image",
									// The test body is built from a map, so json.Marshal writes its keys sorted.
									Source: json.RawMessage(`{"data":"iVBORw0KGgo=","media_type":"image/png","type":"base64"}`),
								},
								{Type: "text", Text: "What is in this image?"},
							},
						}},
					},
				},
				Payload: request.PayloadMap{
					"model":      "claude-sonnet-4-6",
					"max_tokens": json.Number("1024"),
					"messages": []any{
						map[string]any{
							"role": "user",
							"content": []any{
								map[string]any{
									"type": "image",
									"source": map[string]any{
										"type":       "base64",
										"media_type": "image/png",
										"data":       "iVBORw0KGgo=",
									},
								},
								map[string]any{"type": "text", "text": "What is in this image?"},
							},
						},
					},
				},
			},
		},
		{
			name:    "request with tools",
			headers: map[string]string{":path": "/v1/messages"},
			body: map[string]any{
				"model":      "claude-sonnet-4-6",
				"max_tokens": float64(1024),
				"tools": []any{
					map[string]any{
						"name":        "get_weather",
						"description": "Get the weather",
					},
				},
				"messages": []any{
					map[string]any{"role": "user", "content": "What's the weather?"},
				},
			},
			want: &request.InferenceRequestBody{
				MaxOutputTokens: ptr.To(int64(1024)),
				Messages: &request.MessagesRequest{
					Tools: []request.AnthropicTool{
						{
							Name:        "get_weather",
							Description: "Get the weather",
						},
					},
					Messages: []request.AnthropicMessage{
						{Role: "user", Content: request.AnthropicContent{Raw: "What's the weather?"}},
					},
				},
				Payload: request.PayloadMap{
					"model":      "claude-sonnet-4-6",
					"max_tokens": json.Number("1024"),
					"tools": []any{
						map[string]any{
							"name":        "get_weather",
							"description": "Get the weather",
						},
					},
					"messages": []any{
						map[string]any{"role": "user", "content": "What's the weather?"},
					},
				},
			},
		},
		{
			name:    "request with stream flag",
			headers: map[string]string{":path": "/v1/messages"},
			body: map[string]any{
				"model":      "claude-sonnet-4-6",
				"max_tokens": float64(1024),
				"stream":     true,
				"messages": []any{
					map[string]any{"role": "user", "content": "Hello"},
				},
			},
			want: &request.InferenceRequestBody{
				MaxOutputTokens: ptr.To(int64(1024)),
				Messages: &request.MessagesRequest{
					Messages: []request.AnthropicMessage{
						{Role: "user", Content: request.AnthropicContent{Raw: "Hello"}},
					},
				},
				Payload: request.PayloadMap{
					"model":      "claude-sonnet-4-6",
					"max_tokens": json.Number("1024"),
					"stream":     true,
					"messages": []any{
						map[string]any{"role": "user", "content": "Hello"},
					},
				},
				Stream: true,
			},
		},
		{
			name:    "request with cache_salt",
			headers: map[string]string{":path": "/v1/messages"},
			body: map[string]any{
				"model":      "claude-sonnet-4-6",
				"max_tokens": float64(1024),
				"cache_salt": "test-salt-123",
				"messages": []any{
					map[string]any{"role": "user", "content": "Hello"},
				},
			},
			want: &request.InferenceRequestBody{
				MaxOutputTokens: ptr.To(int64(1024)),
				Messages: &request.MessagesRequest{
					Messages: []request.AnthropicMessage{
						{Role: "user", Content: request.AnthropicContent{Raw: "Hello"}},
					},
					CacheSalt: "test-salt-123",
				},
				Payload: request.PayloadMap{
					"model":      "claude-sonnet-4-6",
					"max_tokens": json.Number("1024"),
					"cache_salt": "test-salt-123",
					"messages": []any{
						map[string]any{"role": "user", "content": "Hello"},
					},
				},
			},
		},
		{
			name:    "path from x-original-path header",
			headers: map[string]string{"x-original-path": "/v1/messages"},
			body: map[string]any{
				"model":      "claude-sonnet-4-6",
				"max_tokens": float64(1024),
				"messages": []any{
					map[string]any{"role": "user", "content": "Hello"},
				},
			},
			want: &request.InferenceRequestBody{
				MaxOutputTokens: ptr.To(int64(1024)),
				Messages: &request.MessagesRequest{
					Messages: []request.AnthropicMessage{
						{Role: "user", Content: request.AnthropicContent{Raw: "Hello"}},
					},
				},
				Payload: request.PayloadMap{
					"model":      "claude-sonnet-4-6",
					"max_tokens": json.Number("1024"),
					"messages": []any{
						map[string]any{"role": "user", "content": "Hello"},
					},
				},
			},
		},
		{
			name:    "trailing slash on messages path",
			headers: map[string]string{":path": "/v1/messages/"},
			body: map[string]any{
				"model":      "claude-sonnet-4-6",
				"max_tokens": float64(1024),
				"messages": []any{
					map[string]any{"role": "user", "content": "Hello, Claude"},
				},
			},
			want: &request.InferenceRequestBody{
				MaxOutputTokens: ptr.To(int64(1024)),
				Messages: &request.MessagesRequest{
					Messages: []request.AnthropicMessage{
						{Role: "user", Content: request.AnthropicContent{Raw: "Hello, Claude"}},
					},
				},
				Payload: request.PayloadMap{
					"model":      "claude-sonnet-4-6",
					"max_tokens": json.Number("1024"),
					"messages": []any{
						map[string]any{"role": "user", "content": "Hello, Claude"},
					},
				},
			},
		},
		{
			name:    "empty messages array",
			headers: map[string]string{":path": "/v1/messages"},
			body: map[string]any{
				"model":      "claude-sonnet-4-6",
				"max_tokens": float64(1024),
				"messages":   []any{},
			},
			wantErr: true,
		},
		{
			name:    "missing messages field",
			headers: map[string]string{":path": "/v1/messages"},
			body: map[string]any{
				"model":      "claude-sonnet-4-6",
				"max_tokens": float64(1024),
			},
			wantErr: true,
		},
		{
			name:    "nil body",
			headers: map[string]string{":path": "/v1/messages"},
			body:    nil,
			wantErr: true,
		},
		{
			name:    "unsupported path",
			headers: map[string]string{":path": "/v1/chat/completions"},
			body: map[string]any{
				"model":      "claude-sonnet-4-6",
				"max_tokens": float64(1024),
				"messages": []any{
					map[string]any{"role": "user", "content": "Hello"},
				},
			},
			wantErr: true,
		},
		{
			name:    "no path header",
			headers: map[string]string{},
			body: map[string]any{
				"model":      "claude-sonnet-4-6",
				"max_tokens": float64(1024),
				"messages": []any{
					map[string]any{"role": "user", "content": "Hello"},
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bodyBytes, err := json.Marshal(tt.body)
			if err != nil {
				t.Fatalf("Invalid tt.body %v: cannot convert to bytes", tt.body)
			}
			got, err := parser.ParseRequest(context.Background(), bodyBytes, tt.headers)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ParseRequest() error = %v, wantErr %v", err, tt.wantErr)
			}

			if tt.wantErr {
				return
			}

			if got.SkipResponseProcessing != false {
				t.Errorf("ParseRequest() got.SkipResponseProcessing = %v, want false", got.SkipResponseProcessing)
			}

			tt.want.RawBody = bodyBytes
			payload, _ := tt.want.Payload.AsMap()
			for key, value := range payload {
				raw, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				if key == "system" || raw[0] == '{' || raw[0] == '[' {
					payload[key] = json.RawMessage(raw)
				}
			}
			// Model is extracted from the request body's "model" field.
			tt.want.Model, _ = tt.body["model"].(string)

			if diff := cmp.Diff(tt.want, got.Body); diff != "" {
				t.Errorf("ParseRequest() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestAnthropicParser_ParseResponse(t *testing.T) {
	parser := NewAnthropicParser()

	tests := []struct {
		name    string
		body    []byte
		want    *fwkrh.ParsedResponse
		wantErr bool
	}{
		{
			name: "standard usage",
			body: []byte(`{
				"id": "msg_123",
				"type": "message",
				"role": "assistant",
				"content": [{"type": "text", "text": "Hello"}],
				"usage": {
					"input_tokens": 25,
					"output_tokens": 15
				}
			}`),
			want: &fwkrh.ParsedResponse{
				Usage: &request.Usage{
					PromptTokens:     25,
					CompletionTokens: 15,
					TotalTokens:      40,
				},
			},
		},
		{
			name: "usage with cache read tokens",
			body: []byte(`{
				"id": "msg_123",
				"type": "message",
				"usage": {
					"input_tokens": 100,
					"output_tokens": 50,
					"cache_read_input_tokens": 80
				}
			}`),
			want: &fwkrh.ParsedResponse{
				Usage: &request.Usage{
					PromptTokens:     180,
					CompletionTokens: 50,
					TotalTokens:      230,
					PromptTokenDetails: &request.PromptTokenDetails{
						CachedTokens: 80,
					},
				},
			},
		},
		{
			name: "usage reported as strings by a non-conforming provider",
			body: []byte(`{
				"id": "msg_123",
				"type": "message",
				"role": "assistant",
				"content": [{"type": "text", "text": "Hello"}],
				"usage": {
					"input_tokens": "100",
					"output_tokens": "50",
					"cache_read_input_tokens": "80"
				}
			}`),
			want: &fwkrh.ParsedResponse{
				Usage: &request.Usage{
					PromptTokens:     180,
					CompletionTokens: 50,
					TotalTokens:      230,
					PromptTokenDetails: &request.PromptTokenDetails{
						CachedTokens: 80,
					},
				},
			},
		},
		{
			name: "cache read reported as a string zero records a miss",
			body: []byte(`{
				"id": "msg_123",
				"type": "message",
				"role": "assistant",
				"content": [{"type": "text", "text": "Hello"}],
				"usage": {
					"input_tokens": 25,
					"output_tokens": 15,
					"cache_read_input_tokens": "0"
				}
			}`),
			want: &fwkrh.ParsedResponse{
				Usage: &request.Usage{
					PromptTokens:     25,
					CompletionTokens: 15,
					TotalTokens:      40,
					PromptTokenDetails: &request.PromptTokenDetails{
						CachedTokens: 0,
					},
				},
			},
		},
		{
			name: "usage with cache read and cache creation tokens",
			body: []byte(`{
				"id": "msg_123",
				"type": "message",
				"usage": {
					"input_tokens": 50,
					"output_tokens": 10,
					"cache_read_input_tokens": 100000,
					"cache_creation_input_tokens": 248
				}
			}`),
			want: &fwkrh.ParsedResponse{
				Usage: &request.Usage{
					PromptTokens:     100298,
					CompletionTokens: 10,
					TotalTokens:      100308,
					PromptTokenDetails: &request.PromptTokenDetails{
						CachedTokens: 100000,
					},
				},
			},
		},
		{
			// An explicit zero is a cache miss and has to reach the metrics layer
			// as a zero observation, not as a missing count.
			name: "usage with an explicit zero cache read tokens",
			body: []byte(`{
				"id": "msg_123",
				"type": "message",
				"usage": {
					"input_tokens": 100,
					"output_tokens": 50,
					"cache_read_input_tokens": 0
				}
			}`),
			want: &fwkrh.ParsedResponse{
				Usage: &request.Usage{
					PromptTokens:     100,
					CompletionTokens: 50,
					TotalTokens:      150,
					PromptTokenDetails: &request.PromptTokenDetails{
						CachedTokens: 0,
					},
				},
			},
		},
		{
			// The cache fields are optional, so an absent field must stay absent
			// rather than becoming a zero observation.
			name: "usage without cache read tokens",
			body: []byte(`{
				"id": "msg_123",
				"type": "message",
				"usage": {
					"input_tokens": 100,
					"output_tokens": 50,
					"cache_creation_input_tokens": 20
				}
			}`),
			want: &fwkrh.ParsedResponse{
				Usage: &request.Usage{
					PromptTokens:     120,
					CompletionTokens: 50,
					TotalTokens:      170,
				},
			},
		},
		{
			name: "missing usage field",
			body: []byte(`{"id": "msg_123", "type": "message"}`),
			want: &fwkrh.ParsedResponse{
				Usage: nil,
			},
		},
		{
			name:    "invalid JSON",
			body:    []byte(`{malformed`),
			wantErr: true,
		},
		{
			name: "empty body",
			body: []byte{},
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parser.ParseResponse(context.Background(), tt.body, map[string]string{}, false)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ParseResponse() error = %v, wantErr %v", err, tt.wantErr)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("ParseResponse() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestAnthropicParser_ParseResponse_Streaming(t *testing.T) {
	parser := NewAnthropicParser()

	tests := []struct {
		name  string
		chunk []byte
		want  *fwkrh.ParsedResponse
	}{
		{
			name:  "message_start with input tokens",
			chunk: []byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_123\",\"usage\":{\"input_tokens\":25}}}"),
			want: &fwkrh.ParsedResponse{
				Usage: &request.Usage{
					PromptTokens: 25,
					TotalTokens:  25,
				},
				DisjointInputTokens: &fwkrh.DisjointInputTokens{Uncached: 25},
				StreamedEvents:      1,
			},
		},
		{
			name:  "message_delta with output tokens",
			chunk: []byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":15}}"),
			want: &fwkrh.ParsedResponse{
				Usage: &request.Usage{
					CompletionTokens: 15,
					TotalTokens:      15,
				},
				DisjointInputTokens: &fwkrh.DisjointInputTokens{},
				StreamedEvents:      1,
			},
		},
		{
			name:  "message_start with string input tokens",
			chunk: []byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_123\",\"usage\":{\"input_tokens\":\"25\"}}}"),
			want: &fwkrh.ParsedResponse{
				Usage: &request.Usage{
					PromptTokens: 25,
					TotalTokens:  25,
				},
				DisjointInputTokens: &fwkrh.DisjointInputTokens{Uncached: 25},
				StreamedEvents:      1,
			},
		},
		{
			name:  "message_start with a spaceless data line",
			chunk: []byte("data:{\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":25}}}"),
			want: &fwkrh.ParsedResponse{
				Usage: &request.Usage{
					PromptTokens: 25,
					TotalTokens:  25,
				},
				DisjointInputTokens: &fwkrh.DisjointInputTokens{Uncached: 25},
				StreamedEvents:      1,
			},
		},
		{
			name: "full stream with both events",
			chunk: []byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":25}}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello\"}}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":15}}"),
			want: &fwkrh.ParsedResponse{
				Usage: &request.Usage{
					PromptTokens:     25,
					CompletionTokens: 15,
					TotalTokens:      40,
				},
				DisjointInputTokens: &fwkrh.DisjointInputTokens{Uncached: 25},
				StreamedEvents:      3,
			},
		},
		{
			name: "stream with cache tokens",
			chunk: []byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":100,\"cache_read_input_tokens\":80}}}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":50}}"),
			want: &fwkrh.ParsedResponse{
				Usage: &request.Usage{
					PromptTokens:     180,
					CompletionTokens: 50,
					TotalTokens:      230,
					PromptTokenDetails: &request.PromptTokenDetails{
						CachedTokens: 80,
					},
				},
				DisjointInputTokens: &fwkrh.DisjointInputTokens{Uncached: 100, CacheRead: 80},
				StreamedEvents:      2,
			},
		},
		{
			name: "message_delta input tokens supersede message_start",
			chunk: []byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":2679,\"output_tokens\":3}}}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":10682,\"output_tokens\":510}}"),
			want: &fwkrh.ParsedResponse{
				Usage: &request.Usage{
					PromptTokens:     10682,
					CompletionTokens: 510,
					TotalTokens:      11192,
				},
				DisjointInputTokens: &fwkrh.DisjointInputTokens{Uncached: 10682},
				StreamedEvents:      2,
			},
		},
		{
			name: "message_delta placeholder zero keeps the earlier cache read",
			chunk: []byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":30,\"cache_read_input_tokens\":2000}}}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":30,\"output_tokens\":15,\"cache_read_input_tokens\":0}}"),
			want: &fwkrh.ParsedResponse{
				Usage: &request.Usage{
					PromptTokens:     2030,
					CompletionTokens: 15,
					TotalTokens:      2045,
					PromptTokenDetails: &request.PromptTokenDetails{
						CachedTokens: 2000,
					},
				},
				DisjointInputTokens: &fwkrh.DisjointInputTokens{Uncached: 30, CacheRead: 2000},
				StreamedEvents:      2,
			},
		},
		{
			name: "message_delta omitting cache fields keeps the earlier cache read and creation",
			chunk: []byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":30,\"cache_read_input_tokens\":2000,\"cache_creation_input_tokens\":100}}}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":30,\"output_tokens\":15}}"),
			want: &fwkrh.ParsedResponse{
				Usage: &request.Usage{
					PromptTokens:     2130,
					CompletionTokens: 15,
					TotalTokens:      2145,
					PromptTokenDetails: &request.PromptTokenDetails{
						CachedTokens: 2000,
					},
				},
				DisjointInputTokens: &fwkrh.DisjointInputTokens{Uncached: 30, CacheRead: 2000, CacheCreation: 100},
				StreamedEvents:      2,
			},
		},
		{
			name: "message_delta explicit zero cache read with no earlier read",
			chunk: []byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":30,\"cache_read_input_tokens\":0}}}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":30,\"output_tokens\":15,\"cache_read_input_tokens\":0}}"),
			want: &fwkrh.ParsedResponse{
				Usage: &request.Usage{
					PromptTokens:     30,
					CompletionTokens: 15,
					TotalTokens:      45,
					PromptTokenDetails: &request.PromptTokenDetails{
						CachedTokens: 0,
					},
				},
				DisjointInputTokens: &fwkrh.DisjointInputTokens{Uncached: 30},
				StreamedEvents:      2,
			},
		},
		{
			name:  "message_delta explicit zero cache read with output tokens only",
			chunk: []byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":15,\"cache_read_input_tokens\":0}}"),
			want: &fwkrh.ParsedResponse{
				Usage: &request.Usage{
					PromptTokens:     0,
					CompletionTokens: 15,
					TotalTokens:      15,
					PromptTokenDetails: &request.PromptTokenDetails{
						CachedTokens: 0,
					},
				},
				DisjointInputTokens: &fwkrh.DisjointInputTokens{},
				StreamedEvents:      1,
			},
		},
		{
			name:  "message_delta cache tokens",
			chunk: []byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":50,\"cache_read_input_tokens\":100000,\"cache_creation_input_tokens\":248,\"output_tokens\":10}}"),
			want: &fwkrh.ParsedResponse{
				Usage: &request.Usage{
					PromptTokens:     100298,
					CompletionTokens: 10,
					TotalTokens:      100308,
					PromptTokenDetails: &request.PromptTokenDetails{
						CachedTokens: 100000,
					},
				},
				DisjointInputTokens: &fwkrh.DisjointInputTokens{Uncached: 50, CacheRead: 100000, CacheCreation: 248},
				StreamedEvents:      1,
			},
		},
		{
			name:  "content delta without usage",
			chunk: []byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello\"}}"),
			want: &fwkrh.ParsedResponse{
				Usage:          nil,
				StreamedEvents: 1,
			},
		},
		{
			name:  "content delta with usage text but no usage object",
			chunk: []byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"usage\"}}"),
			want: &fwkrh.ParsedResponse{
				Usage:          nil,
				StreamedEvents: 1,
			},
		},
		{
			name:  "message_stop without usage",
			chunk: []byte("event: message_stop\ndata: {\"type\":\"message_stop\"}"),
			want: &fwkrh.ParsedResponse{
				Usage:          nil,
				StreamedEvents: 1,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parser.ParseResponse(context.Background(), tt.chunk, map[string]string{reqcommon.HeaderContentType: reqcommon.MediaTypeEventStream}, true)
			if err != nil {
				t.Fatalf("ParseResponse() error = %v", err)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("ParseResponse() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func BenchmarkAnthropicParser_ParseResponse_Streaming(b *testing.B) {
	tests := []struct {
		name  string
		chunk []byte
	}{
		{
			name:  "without_usage",
			chunk: []byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}"),
		},
		{
			name:  "with_usage",
			chunk: []byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":15}}"),
		},
	}

	for _, tt := range tests {
		b.Run(tt.name, func(b *testing.B) {
			parser := NewAnthropicParser()
			ctx := b.Context()
			b.ReportAllocs()
			for b.Loop() {
				if _, err := parser.ParseResponse(ctx, tt.chunk, sseHeaders, false); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

var sseHeaders = map[string]string{reqcommon.HeaderContentType: reqcommon.MediaTypeEventStream}

func sseEvent(event, data string) string {
	return "event: " + event + "\ndata: " + data + "\n\n"
}

// Each chunk reports only the usage of its own events, so a message_delta in a
// later chunk carries none of the cache buckets message_start reported.
func TestAnthropicParser_ParseResponse_StreamChunksAreIndependent(t *testing.T) {
	start := sseEvent("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":30,"cache_read_input_tokens":2000,"cache_creation_input_tokens":100,"output_tokens":1}}}`)
	blockDelta := sseEvent("content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}`)
	delta := sseEvent("message_delta", `{"type":"message_delta","usage":{"output_tokens":15,"cache_read_input_tokens":0}}`)
	stop := sseEvent("message_stop", `{"type":"message_stop"}`)

	tests := []struct {
		name  string
		chunk string
		want  *fwkrh.ParsedResponse
	}{
		{
			name:  "message_start",
			chunk: start,
			want: &fwkrh.ParsedResponse{
				Usage:               &request.Usage{PromptTokens: 2130, TotalTokens: 2130, PromptTokenDetails: &request.PromptTokenDetails{CachedTokens: 2000}},
				DisjointInputTokens: &fwkrh.DisjointInputTokens{Uncached: 30, CacheRead: 2000, CacheCreation: 100},
				StreamedEvents:      1,
			},
		},
		{
			name:  "content_block_delta",
			chunk: blockDelta,
			want:  &fwkrh.ParsedResponse{StreamedEvents: 1},
		},
		{
			name:  "message_delta and message_stop",
			chunk: delta + stop,
			want: &fwkrh.ParsedResponse{
				Usage:               &request.Usage{CompletionTokens: 15, TotalTokens: 15, PromptTokenDetails: &request.PromptTokenDetails{}},
				DisjointInputTokens: &fwkrh.DisjointInputTokens{},
				StreamedEvents:      2,
			},
		},
		{
			name:  "message_stop",
			chunk: stop,
			want:  &fwkrh.ParsedResponse{StreamedEvents: 1},
		},
		{
			name:  "message_start without usage",
			chunk: sseEvent("message_start", `{"type":"message_start","message":{"id":"msg_2"}}`),
			want:  &fwkrh.ParsedResponse{StreamedEvents: 1},
		},
	}
	parser := NewAnthropicParser()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parser.ParseResponse(t.Context(), []byte(tt.chunk), sseHeaders, false)
			require.NoError(t, err)
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("ParseResponse() mismatch (-want +got):\n%s", diff)
			}
		})
	}

	got, err := parser.ParseResponse(t.Context(), nil, sseHeaders, true)
	require.NoError(t, err)
	assert.Nil(t, got, "an empty final frame reports nothing")
}

func TestAnthropicParser_ParseResponse_ContentTypeBoundaries(t *testing.T) {
	start := sseEvent("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":30}}}`)

	t.Run("event stream parameter in a JSON media type", func(t *testing.T) {
		got, err := NewAnthropicParser().ParseResponse(t.Context(),
			[]byte(`{"usage":{"input_tokens":3,"output_tokens":2}}`),
			map[string]string{reqcommon.HeaderContentType: "application/json; note=text/event-stream"}, true)
		require.NoError(t, err)
		assert.Equal(t, &fwkrh.ParsedResponse{Usage: &request.Usage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5}}, got)
	})

	t.Run("mixed case header and media type with parameters", func(t *testing.T) {
		got, err := NewAnthropicParser().ParseResponse(t.Context(), []byte(start),
			map[string]string{"Content-Type": "Text/Event-Stream; charset=utf-8"}, true)
		require.NoError(t, err)
		assert.Equal(t, &fwkrh.ParsedResponse{
			Usage:               &request.Usage{PromptTokens: 30, TotalTokens: 30},
			DisjointInputTokens: &fwkrh.DisjointInputTokens{Uncached: 30},
			StreamedEvents:      1,
		}, got)
	})
}

func TestAnthropicParser_Claims(t *testing.T) {
	parser := NewAnthropicParser()
	got := parser.Claims()
	want := fwkrh.Claims{
		Paths:     []string{messagesAPI, countTokensAPI, messagesAPI + "/render"},
		Protocols: []v1.AppProtocol{v1.AppProtocolH2C, v1.AppProtocolHTTP},
	}

	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("Claims() mismatch (-want +got):\n%s", diff)
	}
}

func TestAnthropicParser_ParseRequest_CountTokens(t *testing.T) {
	parser := NewAnthropicParser()

	tests := []struct {
		name    string
		headers map[string]string
		body    []byte
		want    *request.InferenceRequestBody
		wantErr bool
	}{
		{
			name:    "model resolved for rewriting",
			headers: map[string]string{":path": "/v1/messages/count_tokens"},
			body: []byte(`{"model":"test-model",` +
				`"system":"You are a helpful assistant.",` +
				`"messages":[{"role":"user","content":"Hello"}]}`),
			want: &request.InferenceRequestBody{
				Model: "test-model",
				Payload: request.PayloadMap{
					"model":    "test-model",
					"system":   json.RawMessage(`"You are a helpful assistant."`),
					"messages": json.RawMessage(`[{"role":"user","content":"Hello"}]`),
				},
			},
		},
		{
			name:    "trailing slash",
			headers: map[string]string{":path": "/v1/messages/count_tokens/"},
			body:    []byte(`{"model":"test-model"}`),
			want: &request.InferenceRequestBody{
				Model:   "test-model",
				Payload: request.PayloadMap{"model": "test-model"},
			},
		},
		{
			name:    "path read from x-original-path header",
			headers: map[string]string{"x-original-path": "/v1/messages/count_tokens"},
			body:    []byte(`{"model":"test-model"}`),
			want: &request.InferenceRequestBody{
				Model:   "test-model",
				Payload: request.PayloadMap{"model": "test-model"},
			},
		},
		{
			// A body that resolves no model reaches the director, which rejects it
			// once the payload is marshalable, as it does on /v1/messages.
			name:    "null body resolves no model",
			headers: map[string]string{":path": "/v1/messages/count_tokens"},
			body:    []byte(`null`),
			want:    &request.InferenceRequestBody{Payload: request.PayloadMap{}},
		},
		{
			name:    "body without model",
			headers: map[string]string{":path": "/v1/messages/count_tokens"},
			body:    []byte(`{"messages":[{"role":"user","content":"Hello"}]}`),
			want: &request.InferenceRequestBody{
				Payload: request.PayloadMap{"messages": json.RawMessage(`[{"role":"user","content":"Hello"}]`)},
			},
		},
		{
			name:    "empty body",
			headers: map[string]string{":path": "/v1/messages/count_tokens"},
			body:    []byte{},
			wantErr: true,
		},
		{
			name:    "non-JSON body",
			headers: map[string]string{":path": "/v1/messages/count_tokens"},
			body:    []byte("not-json"),
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parser.ParseRequest(context.Background(), tt.body, tt.headers)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ParseRequest() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if !got.SkipResponseProcessing {
				t.Errorf("ParseRequest() SkipResponseProcessing = false, want true")
			}
			tt.want.RawBody = tt.body
			if diff := cmp.Diff(tt.want, got.Body); diff != "" {
				t.Errorf("ParseRequest() body mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestAnthropicParser_ParseRequest_MaxOutputTokens(t *testing.T) {
	parser := NewAnthropicParser()
	headers := map[string]string{":path": "/v1/messages"}
	msgs := []any{map[string]any{"role": "user", "content": "Hello"}}

	tests := []struct {
		name string
		body map[string]any
		want *int64
	}{
		{
			name: "max_tokens present",
			body: map[string]any{"model": "claude-sonnet-4-6", "max_tokens": float64(1024), "messages": msgs},
			want: ptr.To(int64(1024)),
		},
		{
			name: "max_tokens written as a decimal float",
			body: map[string]any{"model": "claude-sonnet-4-6", "max_tokens": json.Number("1000.0"), "messages": msgs},
			want: ptr.To(int64(1000)),
		},
		{
			name: "max_tokens absent",
			body: map[string]any{"model": "claude-sonnet-4-6", "messages": msgs},
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bodyBytes, err := json.Marshal(tt.body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			got, err := parser.ParseRequest(context.Background(), bodyBytes, headers)
			if err != nil {
				t.Fatalf("ParseRequest() error = %v", err)
			}
			if diff := cmp.Diff(tt.want, got.Body.MaxOutputTokens); diff != "" {
				t.Errorf("MaxOutputTokens mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestParseRequest_ToolBlocks verifies tool_use, tool_result, and thinking
// blocks survive parsing with their raw JSON (input order preserved) intact.
func TestParseRequest_ToolBlocks(t *testing.T) {
	parser := NewAnthropicParser()
	body := `{
		"model": "claude-sonnet-4-6",
		"max_tokens": 1024,
		"tools": [{
			"name": "get_weather",
			"description": "Get the weather",
			"input_schema": {"type": "object", "properties": {"city": {"type": "string"}}}
		}],
		"messages": [
			{"role": "user", "content": "Weather in Zurich?"},
			{"role": "assistant", "content": [
				{"type": "thinking", "thinking": "need the tool"},
				{"type": "tool_use", "id": "toolu_01", "name": "get_weather", "input": {"city": "Zurich"}}
			]},
			{"role": "user", "content": [
				{"type": "tool_result", "tool_use_id": "toolu_01", "content": [
					{"type": "text", "text": "Sunny"}
				]}
			]}
		]
	}`

	got, err := parser.ParseRequest(context.Background(), []byte(body), map[string]string{":path": "/v1/messages"})
	require.NoError(t, err)
	require.NotNil(t, got.Body.Messages)

	msgs := got.Body.Messages.Messages
	require.Len(t, msgs, 3)

	assistant := msgs[1].Content.Structured
	require.Len(t, assistant, 2)
	assert.Equal(t, "thinking", assistant[0].Type)
	assert.Equal(t, "need the tool", assistant[0].Thinking)
	assert.Equal(t, "tool_use", assistant[1].Type)
	assert.Equal(t, "toolu_01", assistant[1].ID)
	assert.Equal(t, "get_weather", assistant[1].Name)
	assert.JSONEq(t, `{"city": "Zurich"}`, string(assistant[1].Input))
	assert.Equal(t, `{"city": "Zurich"}`, string(assistant[1].Input), "input must keep wire bytes")

	toolResult := msgs[2].Content.Structured
	require.Len(t, toolResult, 1)
	assert.Equal(t, "tool_result", toolResult[0].Type)
	assert.Equal(t, "toolu_01", toolResult[0].ToolUseID)
	assert.Equal(t, "Sunny", toolResult[0].ToolResultContent().Structured[0].Text)

	tools := got.Body.Messages.Tools
	require.Len(t, tools, 1)
	assert.Equal(t, "get_weather", tools[0].Name)
	assert.Equal(t, `{"type": "object", "properties": {"city": {"type": "string"}}}`, string(tools[0].InputSchema),
		"input_schema must keep wire bytes for order-faithful re-serialization")
}

// Regression test for search_result blocks rejected with a 400: their "source"
// is a URL string, not the object an image block uses. Block-level decoding is
// covered in requesthandling's TestAnthropicContent_UnmarshalJSON.
func TestParseRequest_SearchResultBlocks(t *testing.T) {
	parser := NewAnthropicParser()
	body := `{
		"model": "claude-sonnet-4-6",
		"max_tokens": 1024,
		"messages": [
			{"role": "user", "content": [
				{"type": "search_result", "source": "https://example.com/notes", "title": "Notes",
				 "content": [{"type": "text", "text": "The code word is alpha."}]},
				{"type": "text", "text": "Reply with the code word."}
			]},
			{"role": "assistant", "content": [
				{"type": "tool_use", "id": "toolu_01", "name": "search", "input": {"q": "weather"}}
			]},
			{"role": "user", "content": [
				{"type": "tool_result", "tool_use_id": "toolu_01", "content": [
					{"type": "search_result", "source": "https://example.com/report", "title": "Report",
					 "content": [{"type": "text", "text": "Sunny"}]}
				]}
			]}
		]
	}`

	got, err := parser.ParseRequest(context.Background(), []byte(body), map[string]string{":path": "/v1/messages"})
	require.NoError(t, err)
	require.NotNil(t, got.Body.Messages)
	assert.Equal(t, `"https://example.com/notes"`, string(got.Body.Messages.Messages[0].Content.Structured[0].Source))
}

// Regression test for server tool result blocks rejected with a 400: their
// "content" is an object, not the string or array a tool_result carries.
// Block-level decoding is covered in requesthandling's TestAnthropicContent_UnmarshalJSON.
func TestParseRequest_ServerToolResultObjectContent(t *testing.T) {
	parser := NewAnthropicParser()
	body := `{
		"model": "claude-sonnet-4-6",
		"max_tokens": 1024,
		"messages": [
			{"role": "user", "content": "Search and run it."},
			{"role": "assistant", "content": [
				{"type": "server_tool_use", "id": "srvtoolu_01", "name": "web_search", "input": {"query": "weather"}},
				{"type": "web_search_tool_result", "tool_use_id": "srvtoolu_01",
				 "content": {"type": "web_search_tool_result_error", "error_code": "max_uses_exceeded"}},
				{"type": "server_tool_use", "id": "srvtoolu_02", "name": "bash_code_execution", "input": {"command": "ls"}},
				{"type": "bash_code_execution_tool_result", "tool_use_id": "srvtoolu_02",
				 "content": {"type": "bash_code_execution_result", "stdout": "data.csv", "stderr": "", "return_code": 0, "content": []}},
				{"type": "text", "text": "Done."}
			]},
			{"role": "user", "content": "Thanks."}
		]
	}`

	got, err := parser.ParseRequest(context.Background(), []byte(body), map[string]string{":path": "/v1/messages"})
	require.NoError(t, err)
	require.NotNil(t, got.Body.Messages)
	blocks := got.Body.Messages.Messages[1].Content.Structured
	require.Len(t, blocks, 5)
	assert.JSONEq(t, `{"type": "web_search_tool_result_error", "error_code": "max_uses_exceeded"}`, string(blocks[1].Content))
	assert.JSONEq(t, `{"type": "bash_code_execution_result", "stdout": "data.csv", "stderr": "", "return_code": 0, "content": []}`, string(blocks[3].Content))
}

// vLLM decodes request bodies with pydantic, which matches field names with
// exact case and ignores a case-variant key such as "Messages" or "Content".
// The router must read the same exact-case value vLLM serves.
func TestParseRequestReadsExactCaseKeysAsVLLMDoes(t *testing.T) {
	parser := NewAnthropicParser()
	for _, tt := range []struct {
		name string
		body string
	}{
		{name: "exact_case_keys_only", body: `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`},
		{name: "messages_ignores_Messages_after", body: `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}],"Messages":[{"role":"user","content":"INJECTED"}]}`},
		{name: "messages_ignores_Messages_before", body: `{"model":"m","max_tokens":8,"Messages":[{"role":"user","content":"INJECTED"}],"messages":[{"role":"user","content":"hi"}]}`},
		{name: "messages_ignores_wrong_typed_Messages_after", body: `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}],"Messages":123}`},
		{name: "content_ignores_Content_after", body: `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi","Content":"INJECTED"}]}`},
		{name: "content_ignores_Content_before", body: `{"model":"m","max_tokens":8,"messages":[{"role":"user","Content":"INJECTED","content":"hi"}]}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parser.ParseRequest(context.Background(), []byte(tt.body), map[string]string{":path": reqcommon.PathMessages})
			require.NoError(t, err)
			require.NotNil(t, got.Body.Messages)
			require.Len(t, got.Body.Messages.Messages, 1)
			assert.Equal(t, "hi", got.Body.Messages.Messages[0].Content.Raw)
		})
	}
}

// Content blocks, image sources and tool_result content are decoded below the
// top-level request, so each needs the same exact-case reading as vLLM.
func TestParseRequestReadsExactCaseContentBlockKeysAsVLLMDoes(t *testing.T) {
	parser := NewAnthropicParser()
	for _, tt := range []struct {
		name               string
		system             string
		block              string
		wantSystemText     string
		wantText           string
		wantImageData      string
		wantToolResultText string
	}{
		{
			name:           "exact_case_text_block_only",
			system:         `[{"type":"text","text":"sys"}]`,
			block:          `{"type":"text","text":"hi"}`,
			wantSystemText: "sys",
			wantText:       "hi",
		},
		{
			name:           "text_block_ignores_Text_after",
			system:         `[{"type":"text","text":"sys"}]`,
			block:          `{"type":"text","text":"hi","Text":"INJECTED"}`,
			wantSystemText: "sys",
			wantText:       "hi",
		},
		{
			name:           "text_block_ignores_Text_before",
			system:         `[{"type":"text","text":"sys"}]`,
			block:          `{"type":"text","Text":"INJECTED","text":"hi"}`,
			wantSystemText: "sys",
			wantText:       "hi",
		},
		{
			name:           "system_text_block_ignores_Text_after",
			system:         `[{"type":"text","text":"sys","Text":"INJECTED"}]`,
			block:          `{"type":"text","text":"hi"}`,
			wantSystemText: "sys",
			wantText:       "hi",
		},
		{
			name:           "image_source_ignores_Data_after",
			system:         `[{"type":"text","text":"sys"}]`,
			block:          `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAA","Data":"INJECTED"}}`,
			wantSystemText: "sys",
			wantImageData:  "AAA",
		},
		{
			name:               "tool_result_content_ignores_Text_after",
			system:             `[{"type":"text","text":"sys"}]`,
			block:              `{"type":"tool_result","tool_use_id":"toolu_01","content":[{"type":"text","text":"hi","Text":"INJECTED"}]}`,
			wantSystemText:     "sys",
			wantToolResultText: "hi",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := `{"model":"m","max_tokens":8,"system":` + tt.system + `,"messages":[{"role":"user","content":[` + tt.block + `]}]}`
			got, err := parser.ParseRequest(context.Background(), []byte(body), map[string]string{":path": reqcommon.PathMessages})
			require.NoError(t, err)
			require.NotNil(t, got.Body.Messages)
			require.Len(t, got.Body.Messages.System.Structured, 1)
			require.Len(t, got.Body.Messages.Messages, 1)
			require.Len(t, got.Body.Messages.Messages[0].Content.Structured, 1)
			block := got.Body.Messages.Messages[0].Content.Structured[0]

			var imageData string
			if src := block.ImageSource(); src != nil {
				imageData = src.Data
			}
			var toolResultText string
			if content := block.ToolResultContent().Structured; len(content) > 0 {
				toolResultText = content[0].Text
			}
			assert.Equal(t, tt.wantSystemText, got.Body.Messages.System.Structured[0].Text)
			assert.Equal(t, tt.wantText, block.Text)
			assert.Equal(t, tt.wantImageData, imageData)
			assert.Equal(t, tt.wantToolResultText, toolResultText)
		})
	}
}

// Parity corpus for extractUsage against the previous whole-body map
// decode: nil vs non-nil zero Usage, accept/reject, and counts must match,
// including exact-case key matching and syntax errors in bodies with no
// usage key at all. Declared deltas: a float64-overflow number in a
// discarded field no longer errors, and a non-object top level names
// usageEnvelope instead of a map (pinned via errText below). Overflow
// inside usage still errors; its error text is not pinned.
func TestExtractUsageParity(t *testing.T) {
	deep := `{"content":` + strings.Repeat("[", 10001) + strings.Repeat("]", 10001) + `,"usage":{"input_tokens":5}}`
	deepOK := `{"content":` + strings.Repeat("[", 9999) + strings.Repeat("]", 9999) + `,"usage":{"input_tokens":5,"output_tokens":1}}`
	deepUsage := `{"usage":{"x":` + strings.Repeat("[", 9997) + strings.Repeat("]", 9997) + `,"input_tokens":5,"output_tokens":1}}`
	deepBoundary := `{"content":` + strings.Repeat("[", 10000) + strings.Repeat("]", 10000) + `,"usage":{"input_tokens":5}}`
	deepUsageOK := `{"usage":{"x":` + strings.Repeat("[", 9998) + strings.Repeat("]", 9998) + `,"input_tokens":5,"output_tokens":1}}`
	deepUsageBoundary := `{"usage":{"x":` + strings.Repeat("[", 9999) + strings.Repeat("]", 9999) + `,"input_tokens":5}}`
	largeNoUsage := `{"content":"` + strings.Repeat("a", 64<<10) + `"}`
	largeUsage := `{"content":"` + strings.Repeat("a", 64<<10) + `","usage":{"input_tokens":5,"output_tokens":1}}`
	tests := []struct {
		name    string
		body    string
		want    *request.Usage
		wantErr bool
		errText string
	}{
		{name: "case variant key unread", body: `{"Usage":{"input_tokens":5,"output_tokens":1}}`},
		{name: "case variant after usage does not overwrite", body: `{"usage":{"input_tokens":5,"output_tokens":1},"Usage":{"input_tokens":99}}`, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "upper case key unread", body: `{"USAGE":{"input_tokens":5,"output_tokens":1}}`},
		{name: "mixed case key unread", body: `{"uSaGe":{"input_tokens":5,"output_tokens":1}}`},
		{name: "case variant before usage does not block it", body: `{"Usage":{"input_tokens":99},"usage":{"input_tokens":5,"output_tokens":1}}`, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "escaped key read", body: `{"us\u0061ge":{"input_tokens":5,"output_tokens":1}}`, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "absent usage", body: `{"content":"x"}`},
		{name: "null usage", body: `{"usage":null}`},
		{name: "empty usage is non-nil zero", body: `{"usage":{}}`, want: &request.Usage{}},
		{name: "string usage", body: `{"usage":"x"}`},
		{name: "number usage", body: `{"usage":123}`},
		{name: "array usage", body: `{"usage":[]}`},
		{name: "bool usage", body: `{"usage":true}`},
		{name: "overflow number inside usage errors", body: `{"usage":{"x":1e999,"input_tokens":5}}`, wantErr: true},
		{name: "overflow number in discarded field accepted", body: `{"content":1e999,"usage":{"input_tokens":5,"output_tokens":1}}`, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "underflow number in discarded field accepted", body: `{"content":1e-999,"usage":{"input_tokens":5,"output_tokens":1}}`, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "underflow number without usage accepted", body: `{"content":-1e-999}`},
		{name: "underflow number nested in discarded field accepted", body: `{"content":[{"x":1E-999}],"usage":{"input_tokens":5}}`, want: &request.Usage{PromptTokens: 5, TotalTokens: 5}},
		{name: "underflow text inside string accepted", body: `{"content":"1e-999","usage":{"input_tokens":5,"output_tokens":1}}`, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "zero mantissa tiny exponent accepted", body: `{"content":0e-999,"usage":{"input_tokens":5,"output_tokens":1}}`, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "subnormal number in discarded field accepted", body: `{"content":1e-320,"usage":{"input_tokens":5,"output_tokens":1}}`, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "syntax error after usage errors", body: `{"usage":{"input_tokens":5,"output_tokens":1},"content":[}`, wantErr: true},
		{name: "syntax error without usage key errors", body: `{"content":[}`, wantErr: true},
		{name: "invalid escape without usage key errors", body: `{"content":"\x"}`, wantErr: true},
		{name: "truncated body without usage key errors", body: `{"content":"x"`, wantErr: true},
		{name: "duplicate usage last wins", body: `{"usage":{"input_tokens":1},"usage":{"input_tokens":2,"output_tokens":1}}`, want: &request.Usage{PromptTokens: 2, CompletionTokens: 1, TotalTokens: 3}},
		{name: "duplicate usage first overflow errors", body: `{"usage":{"x":1e999},"usage":{"input_tokens":5}}`, wantErr: true},
		{name: "duplicate usage middle overflow errors", body: `{"usage":{"input_tokens":1},"usage":{"x":1e999},"usage":{"input_tokens":5}}`, wantErr: true},
		{name: "duplicate usage second overflow errors", body: `{"usage":{"input_tokens":1},"usage":{"x":1e999}}`, wantErr: true},
		{name: "duplicate usage wrong type then valid", body: `{"usage":"x","usage":{"input_tokens":2,"output_tokens":1}}`, want: &request.Usage{PromptTokens: 2, CompletionTokens: 1, TotalTokens: 3}},
		{name: "duplicate usage valid then null", body: `{"usage":{"input_tokens":2},"usage":null}`},
		{name: "duplicate usage null then valid", body: `{"usage":null,"usage":{"input_tokens":2,"output_tokens":1}}`, want: &request.Usage{PromptTokens: 2, CompletionTokens: 1, TotalTokens: 3}},
		{name: "usage text inside content ignored", body: `{"content":[{"type":"text","text":"\"usage\":{\"input_tokens\":99}"}],"usage":{"input_tokens":5,"output_tokens":1}}`, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "nested usage ignored", body: `{"message":{"usage":{"input_tokens":99}}}`},
		{name: "explicit zero cache read", body: `{"usage":{"input_tokens":25,"output_tokens":15,"cache_read_input_tokens":0}}`, want: &request.Usage{PromptTokens: 25, CompletionTokens: 15, TotalTokens: 40, PromptTokenDetails: &request.PromptTokenDetails{CachedTokens: 0}}},
		{name: "explicit string zero cache read", body: `{"usage":{"input_tokens":25,"output_tokens":15,"cache_read_input_tokens":"0"}}`, want: &request.Usage{PromptTokens: 25, CompletionTokens: 15, TotalTokens: 40, PromptTokenDetails: &request.PromptTokenDetails{CachedTokens: 0}}},
		{name: "string and exponent counts", body: `{"usage":{"input_tokens":"100","output_tokens":1e2,"cache_read_input_tokens":"80"}}`, want: &request.Usage{PromptTokens: 180, CompletionTokens: 100, TotalTokens: 280, PromptTokenDetails: &request.PromptTokenDetails{CachedTokens: 80}}},
		{name: "top level null", body: `null`},
		{name: "top level array errors", body: `[]`, wantErr: true, errText: "cannot unmarshal array into Go value of type anthropic.usageEnvelope"},
		{name: "top level string errors", body: `"x"`, wantErr: true},
		{name: "top level number errors", body: `123`, wantErr: true},
		{name: "top level bool errors", body: `true`, wantErr: true},
		{name: "empty body errors", body: ``, wantErr: true},
		{name: "whitespace only errors", body: ` `, wantErr: true},
		{name: "trailing value errors", body: `{} {}`, wantErr: true},
		{name: "trailing garbage errors", body: `{}x`, wantErr: true},
		{name: "raw invalid utf8 in content accepted", body: "{\"content\":\"\xff\",\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}", want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "lone surrogate in content accepted", body: `{"content":"\ud83d","usage":{"input_tokens":5,"output_tokens":1}}`, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "invalid escape in content errors", body: `{"content":"\x","usage":{"input_tokens":5}}`, wantErr: true},
		{name: "multibyte utf8 in content accepted", body: `{"content":"€😀","usage":{"input_tokens":5,"output_tokens":1}}`, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "excessive nesting errors", body: deep, wantErr: true},
		{name: "nesting below limit accepted", body: deepOK, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "large body without usage is nil", body: largeNoUsage},
		{name: "large body with usage", body: largeUsage, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "overflow scalar usage errors", body: `{"usage":1e999}`, wantErr: true},
		{name: "overflow array usage errors", body: `{"usage":[1e999]}`, wantErr: true},
		{name: "duplicate usage does not merge fields", body: `{"usage":{"input_tokens":1,"output_tokens":9,"cache_read_input_tokens":7},"usage":{"input_tokens":2}}`, want: &request.Usage{PromptTokens: 2, TotalTokens: 2}},
		{name: "duplicate usage valid then non-object", body: `{"usage":{"input_tokens":2},"usage":"x"}`},
		{name: "escaped duplicate usage key last wins", body: `{"usage":{"input_tokens":1,"output_tokens":9},"us\u0061ge":{"input_tokens":2,"output_tokens":1}}`, want: &request.Usage{PromptTokens: 2, CompletionTokens: 1, TotalTokens: 3}},
		{name: "case variant count keys unread", body: `{"usage":{"Input_Tokens":99,"OUTPUT_TOKENS":99,"input_tokens":5,"output_tokens":1}}`, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "escaped count key read", body: `{"usage":{"input_\u0074okens":5,"output_tokens":1}}`, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "invalid utf8 key inside usage unread", body: "{\"usage\":{\"input_tokens\":5,\"output_tokens\":1,\"\xff\":9}}", want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "lone surrogate key inside usage unread", body: `{"usage":{"input_tokens":5,"output_tokens":1,"\ud83d":9}}`, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "duplicate count key last wins", body: `{"usage":{"input_tokens":1,"input_tokens":5,"output_tokens":1}}`, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "count then null", body: `{"usage":{"input_tokens":5,"input_tokens":null,"output_tokens":1}}`, want: &request.Usage{CompletionTokens: 1, TotalTokens: 1}},
		{name: "null then count", body: `{"usage":{"input_tokens":null,"input_tokens":5,"output_tokens":1}}`, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "cache read then null has no details", body: `{"usage":{"input_tokens":5,"output_tokens":1,"cache_read_input_tokens":7,"cache_read_input_tokens":null}}`, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "bool object and array counts contribute nothing", body: `{"usage":{"input_tokens":true,"output_tokens":{"x":1},"cache_read_input_tokens":[7],"cache_creation_input_tokens":3}}`, want: &request.Usage{PromptTokens: 3, TotalTokens: 3}},
		{name: "overflow in count field errors", body: `{"usage":{"input_tokens":1e999}}`, wantErr: true},
		{name: "earlier duplicate count overflow errors", body: `{"usage":{"input_tokens":1e999,"input_tokens":5}}`, wantErr: true},
		{name: "overflow nested in cache creation object errors", body: `{"usage":{"input_tokens":5,"cache_creation":{"ephemeral_5m_input_tokens":1e999}}}`, wantErr: true},
		{name: "overflow in case variant count value errors", body: `{"usage":{"Input_Tokens":1e999,"input_tokens":5}}`, wantErr: true},
		{name: "extra usage fields tolerated", body: `{"usage":{"input_tokens":5,"output_tokens":1,"service_tier":"standard","cache_creation":{"ephemeral_5m_input_tokens":3}}}`, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "deep nesting inside usage extra field accepted", body: deepUsage, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "nesting at depth limit errors", body: deepBoundary, wantErr: true},
		{name: "deep nesting inside usage extra field at limit accepted", body: deepUsageOK, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "nesting inside usage extra field past limit errors", body: deepUsageBoundary, wantErr: true},
		{name: "duplicate keys inside usage extra object accepted", body: `{"usage":{"x":{"a":1,"a":2},"input_tokens":5,"output_tokens":1}}`, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "duplicate keys inside count object accepted", body: `{"usage":{"input_tokens":{"a":1,"a":2},"output_tokens":1}}`, want: &request.Usage{CompletionTokens: 1, TotalTokens: 1}},
		{name: "invalid utf8 inside usage extra value accepted", body: "{\"usage\":{\"x\":\"\xff\",\"input_tokens\":5,\"output_tokens\":1}}", want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "invalid utf8 inside count object value accepted", body: "{\"usage\":{\"input_tokens\":{\"a\":\"\xff\"},\"output_tokens\":1}}", want: &request.Usage{CompletionTokens: 1, TotalTokens: 1}},
		{name: "truncated usage errors", body: `{"usage":{`, wantErr: true},
		{name: "invalid escape inside usage errors", body: `{"usage":{"x":"\x"}}`, wantErr: true},
		{name: "underflow count accepted", body: `{"usage":{"input_tokens":1e-999,"output_tokens":1}}`, want: &request.Usage{CompletionTokens: 1, TotalTokens: 1}},
		{name: "malformed string cache read has no details", body: `{"usage":{"input_tokens":25,"output_tokens":15,"cache_read_input_tokens":"abc"}}`, want: &request.Usage{PromptTokens: 25, CompletionTokens: 15, TotalTokens: 40}},
		{name: "bool cache read has no details", body: `{"usage":{"input_tokens":25,"output_tokens":15,"cache_read_input_tokens":true}}`, want: &request.Usage{PromptTokens: 25, CompletionTokens: 15, TotalTokens: 40}},
		{name: "object cache read has no details", body: `{"usage":{"input_tokens":25,"output_tokens":15,"cache_read_input_tokens":{}}}`, want: &request.Usage{PromptTokens: 25, CompletionTokens: 15, TotalTokens: 40}},
		{name: "negative cache read has no details", body: `{"usage":{"input_tokens":25,"output_tokens":15,"cache_read_input_tokens":-1}}`, want: &request.Usage{PromptTokens: 25, CompletionTokens: 15, TotalTokens: 40}},
		{name: "fractional cache read has no details", body: `{"usage":{"input_tokens":25,"output_tokens":15,"cache_read_input_tokens":1.5}}`, want: &request.Usage{PromptTokens: 25, CompletionTokens: 15, TotalTokens: 40}},
		{name: "negative input contributes nothing", body: `{"usage":{"input_tokens":-5,"output_tokens":1,"cache_creation_input_tokens":3}}`, want: &request.Usage{PromptTokens: 3, CompletionTokens: 1, TotalTokens: 4}},
		{name: "negative string input contributes nothing", body: `{"usage":{"input_tokens":"-5","output_tokens":1}}`, want: &request.Usage{CompletionTokens: 1, TotalTokens: 1}},
		{name: "negative cache creation contributes nothing", body: `{"usage":{"input_tokens":5,"output_tokens":1,"cache_creation_input_tokens":-3}}`, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "negative output contributes nothing", body: `{"usage":{"input_tokens":5,"output_tokens":-1}}`, want: &request.Usage{PromptTokens: 5, TotalTokens: 5}},
		{name: "duplicate count object then scalar last wins", body: `{"usage":{"input_tokens":{"a":1},"input_tokens":5,"output_tokens":1}}`, want: &request.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}},
		{name: "duplicate count scalar then object contributes nothing", body: `{"usage":{"input_tokens":5,"input_tokens":{"a":1},"output_tokens":1}}`, want: &request.Usage{CompletionTokens: 1, TotalTokens: 1}},
		{name: "null cache read has no details", body: `{"usage":{"input_tokens":25,"output_tokens":15,"cache_read_input_tokens":null}}`, want: &request.Usage{PromptTokens: 25, CompletionTokens: 15, TotalTokens: 40}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := extractUsage([]byte(tt.body))
			if (err != nil) != tt.wantErr {
				t.Fatalf("extractUsage() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.errText != "" && (err == nil || !strings.Contains(err.Error(), tt.errText)) {
				t.Fatalf("extractUsage() error = %v, want containing %q", err, tt.errText)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("extractUsage() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// The returned Usage must own its counts: overwriting the input after the
// call, or mutating a returned Usage, must not change other results, and
// concurrent calls must not share state (run with -race).
func TestExtractUsageDoesNotAliasInput(t *testing.T) {
	body := []byte(`{"content":"` + strings.Repeat("a", 4096) + `","usage":{"input_tokens":5,"output_tokens":1,"cache_read_input_tokens":2}}`)
	want := &request.Usage{PromptTokens: 7, CompletionTokens: 1, TotalTokens: 8, PromptTokenDetails: &request.PromptTokenDetails{CachedTokens: 2}}
	got, err := extractUsage(body)
	if err != nil {
		t.Fatalf("extractUsage() error = %v", err)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("extractUsage() mismatch (-want +got):\n%s", diff)
	}

	for i, c := range body {
		if c >= '0' && c <= '9' {
			body[i] = '9'
		}
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("result changed after input was overwritten (-want +got):\n%s", diff)
	}

	wantAgain := &request.Usage{PromptTokens: 18, CompletionTokens: 9, TotalTokens: 27, PromptTokenDetails: &request.PromptTokenDetails{CachedTokens: 9}}
	again, err := extractUsage(body)
	if err != nil {
		t.Fatalf("extractUsage() after overwrite error = %v", err)
	}
	if diff := cmp.Diff(wantAgain, again); diff != "" {
		t.Fatalf("extractUsage() after overwrite mismatch (-want +got):\n%s", diff)
	}
	if again == got || again.PromptTokenDetails == got.PromptTokenDetails {
		t.Fatal("extractUsage() returned a Usage shared with a previous call")
	}

	got.PromptTokens = -1
	got.PromptTokenDetails.CachedTokens = -1
	fresh, err := extractUsage(body)
	if err != nil {
		t.Fatalf("extractUsage() after mutating result error = %v", err)
	}
	if diff := cmp.Diff(wantAgain, fresh); diff != "" {
		t.Errorf("result changed after a previous result was mutated (-want +got):\n%s", diff)
	}

	for i := range 16 {
		t.Run(fmt.Sprintf("worker_%d", i), func(t *testing.T) {
			t.Parallel()
			body := []byte(fmt.Sprintf(`{"content":"%s","usage":{"input_tokens":%d,"output_tokens":1}}`, strings.Repeat("a", 1024), i+1))
			want := &request.Usage{PromptTokens: i + 1, CompletionTokens: 1, TotalTokens: i + 2}
			for range 25 {
				got, err := extractUsage(body)
				if err != nil {
					t.Fatalf("extractUsage() error = %v", err)
				}
				if diff := cmp.Diff(want, got); diff != "" {
					t.Fatalf("extractUsage() mismatch (-want +got):\n%s", diff)
				}
			}
		})
	}
}

var extractUsageSink *request.Usage

func BenchmarkExtractUsage(b *testing.B) {
	usage := `"usage":{"input_tokens":25,"output_tokens":15,"cache_read_input_tokens":80}`
	body := func(contentBytes int, withUsage bool) []byte {
		s := `{"id":"msg_123","type":"message","content":[{"type":"text","text":"` + strings.Repeat("a", contentBytes) + `"}]`
		if withUsage {
			s += "," + usage
		}
		return []byte(s + "}")
	}
	// Exact total sizes straddle the 4 KiB and 64 KiB boundaries; the
	// remaining shapes cover many small blocks, nested tool_use input,
	// and a large discarded number array, not only one large text string.
	exact := func(target int) []byte {
		prefix := `{"content":[{"type":"text","text":"`
		suffix := `"}],` + usage + `}`
		s := prefix + strings.Repeat("a", target-len(prefix)-len(suffix)) + suffix
		if len(s) != target {
			b.Fatalf("exact(%d) built %d bytes", target, len(s))
		}
		return []byte(s)
	}
	blocks := func(block string, n int) []byte {
		return []byte(`{"content":[` + strings.Repeat(block+",", n-1) + block + `],` + usage + `}`)
	}
	manyBlocks := blocks(`{"type":"text","text":"hello world"}`, 1770)
	toolUse := blocks(`{"type":"tool_use","id":"toolu_01","name":"search","input":{"query":"llm inference","filters":{"tags":["gpu","k8s"],"limit":10},"nested":{"a":{"b":{"c":[1,2,3]}}}}}`, 400)
	numberArray := []byte(`{"content":[` + strings.Repeat("12345,", 10922) + `12345],` + usage + `}`)
	for _, tt := range []struct {
		name string
		body []byte
	}{
		{name: "usage_only", body: []byte("{" + usage + "}")},
		{name: "short_600B", body: exact(600)},
		{name: "content_4KiB", body: body(4<<10, true)},
		{name: "content_64KiB", body: body(64<<10, true)},
		{name: "content_1MiB", body: body(1<<20, true)},
		{name: "content_64KiB_no_usage", body: body(64<<10, false)},
		{name: "total_4095B", body: exact(4095)},
		{name: "total_4097B", body: exact(4097)},
		{name: "total_65535B", body: exact(65535)},
		{name: "total_65537B", body: exact(65537)},
		{name: "many_small_blocks", body: manyBlocks},
		{name: "nested_tool_use", body: toolUse},
		{name: "number_array", body: numberArray},
	} {
		b.Run(tt.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(tt.body)))
			for b.Loop() {
				got, err := extractUsage(tt.body)
				if err != nil {
					b.Fatal(err)
				}
				extractUsageSink = got
			}
		})
	}
}
