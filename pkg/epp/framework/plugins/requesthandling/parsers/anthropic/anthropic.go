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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"k8s.io/utils/ptr"
	v1 "sigs.k8s.io/gateway-api-inference-extension/api/v1"

	reqcommon "github.com/llm-d/llm-d-router/pkg/common/request"
	usagecommon "github.com/llm-d/llm-d-router/pkg/common/usage"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/common/request"
	fwkplugin "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/plugin"
	fwkrh "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/requesthandling"
	parserutil "github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/requesthandling/parsers/util"
)

const (
	AnthropicParserType = "anthropic-parser"

	messagesAPI    = "messages"
	countTokensAPI = "messages/count_tokens"
)

// compile-time type validation
var (
	_ fwkrh.Parser            = &AnthropicParser{}
	_ fwkrh.ModelNameRewriter = &AnthropicParser{}
)

type AnthropicParser struct {
	typedName fwkplugin.TypedName
}

func NewAnthropicParser() *AnthropicParser {
	return &AnthropicParser{
		typedName: fwkplugin.TypedName{
			Type: AnthropicParserType,
			Name: AnthropicParserType,
		},
	}
}

func (p *AnthropicParser) TypedName() fwkplugin.TypedName {
	return p.typedName
}

func (p *AnthropicParser) Claims() fwkrh.Claims {
	return fwkrh.Claims{
		Paths:     []string{messagesAPI, countTokensAPI, messagesAPI + "/render"},
		Protocols: []v1.AppProtocol{v1.AppProtocolH2C, v1.AppProtocolHTTP},
	}
}

func AnthropicParserPluginFactory(name string, _ *json.Decoder, _ fwkplugin.Handle) (fwkplugin.Plugin, error) {
	return NewAnthropicParser().WithName(name), nil
}

func (p *AnthropicParser) WithName(name string) *AnthropicParser {
	p.typedName.Name = name
	return p
}

func (p *AnthropicParser) ParseRequest(_ context.Context, body []byte, headers map[string]string) (*fwkrh.ParseResult, error) {
	path := request.GetRequestPath(headers)
	if request.MatchPathSuffix(path, messagesAPI+"/render") {
		return parserutil.ParseRenderRequest(body)
	}

	countTokens := request.MatchPathSuffix(path, countTokensAPI)
	if !countTokens && !request.MatchPathSuffix(path, messagesAPI) {
		return nil, fmt.Errorf("unsupported API endpoint: %s", path)
	}

	bodyMap, err := parserutil.UnmarshalEnvelope(body, "system")
	if err != nil {
		return nil, fmt.Errorf("error unmarshaling request body: %w", err)
	}

	result := &request.InferenceRequestBody{
		Payload: request.PayloadMap(bodyMap),
		RawBody: body,
	}
	if n, ok := reqcommon.OutputTokenLimit(bodyMap, reqcommon.APITypeMessages); ok {
		result.MaxOutputTokens = ptr.To(int64(n))
	}
	if model, ok := bodyMap["model"].(string); ok {
		result.Model = model
	}

	// count_tokens delegates token counting to the server and passes its response
	// through, so only the envelope is read: Messages stays nil, while the model
	// still resolves and rewrites.
	if countTokens {
		return &fwkrh.ParseResult{Body: result, JSONValidated: true, SkipResponseProcessing: true}, nil
	}

	var messagesReq request.MessagesRequest
	if err := request.UnmarshalExactCase(body, &messagesReq); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) && typeErr.Field != "" {
			err = &fwkrh.RequestFieldError{Field: typeErr.Field, Err: err}
		}
		return nil, fmt.Errorf("error parsing messages request: %w", err)
	}
	if len(messagesReq.Messages) == 0 {
		return nil, errors.New("invalid messages request: must have at least one message")
	}
	result.Messages = &messagesReq
	stream, err := reqcommon.StreamRequested(bodyMap)
	if err != nil {
		return nil, fmt.Errorf("invalid messages stream field: %w", err)
	}
	result.Stream = stream

	return &fwkrh.ParseResult{Body: result, JSONValidated: true, SkipResponseProcessing: false}, nil
}

// RewriteModelName writes the resolved model into the request payload map.
func (p *AnthropicParser) RewriteModelName(payload request.MarshalablePayload, model string) (request.MarshalablePayload, error) {
	m, ok := payload.(request.PayloadMap)
	if !ok {
		return payload, nil
	}
	m["model"] = model
	return m, nil
}

func (p *AnthropicParser) ParseResponse(_ context.Context, body []byte, headers map[string]string, _ bool) (*fwkrh.ParsedResponse, error) {
	if len(body) == 0 {
		return nil, nil //nolint:nilnil
	}
	if isEventStream(headers) {
		return parseStreamResponse(body), nil
	}

	usage, err := extractUsage(body)
	if err != nil {
		return nil, err
	}
	return &fwkrh.ParsedResponse{Usage: usage}, nil
}

func isEventStream(headers map[string]string) bool {
	for k, v := range headers {
		if !strings.EqualFold(k, reqcommon.HeaderContentType) {
			continue
		}
		mediaType, _, _ := strings.Cut(v, ";")
		if strings.EqualFold(strings.TrimSpace(mediaType), reqcommon.MediaTypeEventStream) {
			return true
		}
	}
	return false
}

// usageValue decodes each usage block as it is read, so a malformed
// duplicate block errors even when a later block replaces it, as the
// previous whole-body map decode did. Decoding into any, then asserting
// the map, preserves the previous semantics: a usage block that is null
// or not an object reports no usage, while a malformed number inside
// usage still errors.
type usageValue struct {
	decoded any
	present bool
}

func (v *usageValue) UnmarshalJSON(data []byte) error {
	var decoded any
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	v.decoded = decoded
	v.present = true
	return nil
}

// usageEnvelope captures only the usage block of a Messages response, so
// extracting it does not decode (and allocate for) the whole response body.
type usageEnvelope struct {
	Usage usageValue `json:"usage"`
}

func extractUsage(responseBytes []byte) (*request.Usage, error) {
	// Exact-case matching keeps a case-variant key such as "Usage" unread,
	// as the previous whole-body map decode did. Discarded fields are still
	// syntax-checked, but no longer converted: a number outside usage that
	// overflows float64 (1e999) no longer errors, matching the streaming
	// path's struct decode. A number that underflows float64 to zero
	// (1e-999) still errors, as the map decode did.
	var envelope usageEnvelope
	if err := request.UnmarshalExactCase(responseBytes, &envelope); err != nil {
		return nil, err
	}
	if err := rejectUnderflowNumbers(responseBytes); err != nil {
		return nil, err
	}
	if !envelope.Usage.present {
		return nil, nil //nolint:nilnil
	}

	usg, ok := envelope.Usage.decoded.(map[string]any)
	if !ok {
		return nil, nil //nolint:nilnil
	}

	var tokens inputTokens
	tokens.add(usg)
	var usage request.Usage
	tokens.apply(&usage)
	usage.CompletionTokens, _ = usagecommon.Count(usg[reqcommon.FieldOutputTokens])
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens

	return &usage, nil
}

// inputTokens accumulates the three Messages API input counts across the events
// of one chunk. input_tokens counts only the tokens that were neither read from
// nor written to the prompt cache, so the prompt the server processed is
// input_tokens + cache_read_input_tokens + cache_creation_input_tokens.
//
// Each bucket is updated only by a positive value so a later event that omits
// or zeroes a bucket keeps the count an earlier event reported.
type inputTokens struct {
	input         int
	cacheRead     int
	cacheCreation int
	hasRead       bool
}

func (t *inputTokens) add(usg map[string]any) {
	if input, _ := usagecommon.Count(usg[reqcommon.FieldInputTokens]); input > 0 {
		t.input = input
	}
	if read, ok := usagecommon.Count(usg[reqcommon.FieldCacheReadInputTokens]); ok {
		t.hasRead = true
		if read > 0 {
			t.cacheRead = read
		}
	}
	if creation, _ := usagecommon.Count(usg[reqcommon.FieldCacheCreationInputTokens]); creation > 0 {
		t.cacheCreation = creation
	}
}

func (t inputTokens) apply(usage *request.Usage) {
	if total := t.input + t.cacheRead + t.cacheCreation; total > 0 {
		usage.PromptTokens = total
	}
	// An explicit zero records a cache miss in PromptTokenDetails. The metrics
	// layer only records request_cached_tokens when PromptTokenDetails is set,
	// so dropping the zero leaves the misses out of the histogram and inflates
	// the reported hit rate.
	if t.hasRead {
		usage.PromptTokenDetails = &request.PromptTokenDetails{CachedTokens: t.cacheRead}
	}
}

// parseStreamResponse reads the usage of one stream chunk. message_start and
// message_delta often arrive in separate chunks, and message_delta may omit the
// cache buckets, so the chunk also reports its buckets in DisjointInputTokens
// for the caller to fold across chunks.
//
// Anthropic SSE streaming format:
//
//	event: message_start
//	data: {"type":"message_start","message":{"usage":{"input_tokens":25},...}}
//
//	event: message_delta
//	data: {"type":"message_delta","delta":{...},"usage":{"input_tokens":30,"output_tokens":15}}
//
//	event: message_stop
//	data: {"type":"message_stop"}
func parseStreamResponse(chunk []byte) *fwkrh.ParsedResponse {
	resp := &fwkrh.ParsedResponse{}
	var tokens inputTokens
	completion := 0
	hasUsage := false
	for line := range bytes.SplitSeq(chunk, []byte("\n")) {
		content, ok := reqcommon.SSEDataPayload(bytes.TrimSuffix(line, []byte("\r")))
		if !ok {
			continue
		}
		resp.StreamedEvents++
		// Safe because only message_start/message_delta carry usage, both with a literal "usage" key.
		if !bytes.Contains(content, []byte(reqcommon.FieldUsage)) {
			continue
		}

		var event struct {
			Type    string `json:"type"`
			Message struct {
				Usage map[string]any `json:"usage"`
			} `json:"message"`
			Usage map[string]any `json:"usage"`
		}
		if err := json.Unmarshal(content, &event); err != nil {
			continue
		}

		switch event.Type {
		case reqcommon.MessageEventStart:
			if event.Message.Usage != nil {
				hasUsage = true
				tokens = inputTokens{}
				tokens.add(event.Message.Usage)
			}
		case reqcommon.MessageEventDelta:
			if event.Usage != nil {
				hasUsage = true
				tokens.add(event.Usage)
				completion, _ = usagecommon.Count(event.Usage[reqcommon.FieldOutputTokens])
			}
		}
	}
	if !hasUsage {
		return resp
	}

	usage := &request.Usage{CompletionTokens: completion}
	tokens.apply(usage)
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	resp.Usage = usage
	resp.DisjointInputTokens = &fwkrh.DisjointInputTokens{
		Uncached:      tokens.input,
		CacheRead:     tokens.cacheRead,
		CacheCreation: tokens.cacheCreation,
	}
	return resp
}

// rejectUnderflowNumbers reports the first number token in body that
// underflows float64 to zero, with the error the whole-body map decode
// produced for it. The body is already known to be valid JSON. Strings are
// skipped without scanning their bytes one by one when they contain no
// escape, and only a token whose exponent or fraction length can underflow
// is converted, so the scan allocates nothing on ordinary bodies.
func rejectUnderflowNumbers(body []byte) error {
	for i := 0; i < len(body); {
		switch c := body[i]; {
		case c == '"':
			i = skipJSONString(body, i)
		case c == '-' || (c >= '0' && c <= '9'):
			end, underflows := scanNumberUnderflow(body, i)
			if underflows {
				return fmt.Errorf("json: cannot unmarshal number %s into Go value of type float64", body[i:end])
			}
			i = end
		default:
			i++
		}
	}
	return nil
}

// skipJSONString returns the offset just past the string starting at body[i],
// which must be a quote in valid JSON.
func skipJSONString(body []byte, i int) int {
	rest := body[i+1:]
	for {
		j := bytes.IndexByte(rest, '"')
		if j < 0 {
			return len(body)
		}
		// An even run of backslashes before the quote leaves it unescaped.
		slashes := 0
		for k := j - 1; k >= 0 && rest[k] == '\\'; k-- {
			slashes++
		}
		if slashes%2 == 0 {
			return i + 1 + j + 1
		}
		rest = rest[j+1:]
		i += j + 1
	}
}

// scanNumberUnderflow returns the offset just past the number token starting
// at body[i] and whether it underflows float64 to zero. A zero mantissa
// never underflows, and a subnormal result is not an underflow error.
func scanNumberUnderflow(body []byte, i int) (int, bool) {
	j := i
	if body[j] == '-' {
		j++
	}
	nonzero := false
	for j < len(body) && body[j] >= '0' && body[j] <= '9' {
		nonzero = nonzero || body[j] != '0'
		j++
	}
	fracDigits := 0
	if j < len(body) && body[j] == '.' {
		j++
		for j < len(body) && body[j] >= '0' && body[j] <= '9' {
			nonzero = nonzero || body[j] != '0'
			fracDigits++
			j++
		}
	}
	exponent := 0
	if j < len(body) && (body[j] == 'e' || body[j] == 'E') {
		j++
		negative := false
		if j < len(body) && (body[j] == '+' || body[j] == '-') {
			negative = body[j] == '-'
			j++
		}
		for j < len(body) && body[j] >= '0' && body[j] <= '9' {
			if exponent < 10000 {
				exponent = exponent*10 + int(body[j]-'0')
			}
			j++
		}
		if negative {
			exponent = -exponent
		}
	}
	if !nonzero || (exponent >= -320 && fracDigits <= 330) {
		return j, false
	}
	f, err := strconv.ParseFloat(string(body[i:j]), 64)
	return j, f == 0 && errors.Is(err, strconv.ErrRange)
}
