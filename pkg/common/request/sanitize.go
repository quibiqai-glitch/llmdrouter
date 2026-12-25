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
	"bytes"
	"encoding/json"
	"fmt"
	"sync/atomic"
)

// BodyFieldsSanitizationPolicy controls how caller-supplied router-owned body
// fields are handled on incoming requests.
type BodyFieldsSanitizationPolicy string

const (
	// BodyFieldsSanitizationPolicyStrip removes caller-supplied router-owned
	// body fields (default).
	BodyFieldsSanitizationPolicyStrip BodyFieldsSanitizationPolicy = "strip"
	// BodyFieldsSanitizationPolicyReject rejects external text-route requests
	// carrying caller-supplied router-owned body fields with 400 Bad Request,
	// and strips transfer fields on other non-render routes.
	BodyFieldsSanitizationPolicyReject BodyFieldsSanitizationPolicy = "reject"
	// BodyFieldsSanitizationPolicyTrustCaller preserves caller-supplied fields
	// when a trusted ingress sits in front of the component.
	BodyFieldsSanitizationPolicyTrustCaller BodyFieldsSanitizationPolicy = "trustCaller"
)

// Validate reports whether p is empty (unset, defaulting to strip) or one of
// the defined sanitization policies.
func (p BodyFieldsSanitizationPolicy) Validate() error {
	switch p {
	case "", BodyFieldsSanitizationPolicyStrip, BodyFieldsSanitizationPolicyReject, BodyFieldsSanitizationPolicyTrustCaller:
		return nil
	default:
		return fmt.Errorf("invalid bodyFieldsSanitizationPolicy %q: must be one of %q, %q, or %q",
			p, BodyFieldsSanitizationPolicyStrip, BodyFieldsSanitizationPolicyReject, BodyFieldsSanitizationPolicyTrustCaller)
	}
}

// Effective returns p, or BodyFieldsSanitizationPolicyStrip when p is empty.
func (p BodyFieldsSanitizationPolicy) Effective() BodyFieldsSanitizationPolicy {
	if p == "" {
		return BodyFieldsSanitizationPolicyStrip
	}
	return p
}

// Top-level request fields that only a trusted caller may set on an external
// text route. FieldPromptTokenIDs, FieldKVTransferParams,
// FieldECTransferParams, and the SGLang bootstrap fields are declared in
// constants.go.
const (
	FieldPromptRenderFingerprint = "prompt_render_fingerprint"
	FieldRenderFingerprint       = "render_fingerprint"
	FieldInputIDs                = "input_ids"
)

// ExternalTextRouteSanitizedFields lists the top-level JSON fields that
// untrusted clients must not supply on external text routes
// (/v1/chat/completions, string /v1/completions, /v1/messages, /v1/responses).
//
// Removing kv_transfer_params at the top level also removes nested fields such
// as kv_transfer_params.prompt_token_ids and do_remote_prefill/do_remote_decode.
// An SGLang decode server reads bootstrap_host, bootstrap_port, and
// bootstrap_room at the top level and pulls the KV blocks of that room from
// that host and port. routed_dp_rank and disagg_prefill_dp_rank name the
// data-parallel rank a request leg runs on.
// FindExternalTextFields and StripExternalTextFields also cover the copies of
// the nested copies of the transfer fields.
var ExternalTextRouteSanitizedFields = []string{
	FieldPromptTokenIDs,
	FieldPromptRenderFingerprint,
	FieldRenderFingerprint,
	FieldKVTransferParams,
	FieldECTransferParams,
	FieldInputIDs,
	FieldBootstrapHost,
	FieldBootstrapPort,
	FieldBootstrapRoom,
	FieldRoutedDPRank,
	FieldDataParallelRank,
	FieldDisaggPrefillDPRank,
}

// transferParams lists the fields that name the peer from which a model
// server pulls KV blocks (kv_transfer_params and the SGLang bootstrap fields),
// the encoder outputs (ec_transfer_params), or the data-parallel rank of a
// request leg (routed_dp_rank, disagg_prefill_dp_rank). Only the Coordinator,
// the EPP plugins, and the sidecar may write them.
var transferParams = []string{
	FieldKVTransferParams,
	FieldECTransferParams,
	FieldBootstrapHost,
	FieldBootstrapPort,
	FieldBootstrapRoom,
	FieldRoutedDPRank,
	FieldDataParallelRank,
	FieldDisaggPrefillDPRank,
}

var SGLangOverrideHeaderKeys = []string{
	SGLangOverrideBootstrapHostHeaderKey,
	SGLangOverrideBootstrapPortHeaderKey,
	SGLangOverrideBootstrapRoomHeaderKey,
	SGLangOverrideRoutedDPRankHeaderKey,
	SGLangOverrideDisaggPrefillDPRankHeaderKey,
}

// The nested copies of the transfer fields live in vLLM extra-arg maps:
// the engine reads the three leaf keys below from SamplingParams.extra_args,
// written by clients as sampling_params.extra_args (vllm-rs also accepts
// vllm_xargs there and at the top level). Client kv_cache_report_mode=full
// makes vLLM re-announce cached blocks, retaining evicted blocks in the
// prefix-cache index.
var nestedLeafKeys = []string{FieldKVTransferParams, FieldECTransferParams, FieldKVCacheReportMode}
var nestedLeafNeedles = [][]byte{[]byte(nestedLeafKeys[0]), []byte(nestedLeafKeys[1]), []byte(nestedLeafKeys[2])}

type nestedGroup struct {
	segment, prefix string
	children        []nestedGroup
}

var nestedGroups = []nestedGroup{
	{segment: FieldVLLMXArgs, prefix: FieldVLLMXArgs},
	{segment: FieldSamplingParams, children: []nestedGroup{
		{segment: FieldExtraArgs, prefix: FieldSamplingParams + "." + FieldExtraArgs},
		{segment: FieldVLLMXArgs, prefix: FieldSamplingParams + "." + FieldVLLMXArgs}}},
}

// NestedTransferStats counts nested-group scans since process start, one
// increment per group visited by a Find or Strip call. A caller that finds
// and then strips counts the same group twice, so the counters measure scan
// prevalence, not requests. RawFastPath/RawGroups is the share of raw groups
// proven leaf-free by the needle scan without decoding; RawDecoded is the
// remainder (RawFastPath+RawDecoded == RawGroups). MapGroups counts groups
// that arrived already decoded. LeavesFound counts nested leaf copies seen.
type NestedTransferStats struct {
	RawGroups   uint64
	RawFastPath uint64
	RawDecoded  uint64
	MapGroups   uint64
	LeavesFound uint64
}

var nestedTransferCounters struct {
	rawGroups   atomic.Uint64
	rawFastPath atomic.Uint64
	rawDecoded  atomic.Uint64
	mapGroups   atomic.Uint64
	leavesFound atomic.Uint64
}

// NestedTransferStatsSnapshot returns the current nested-group scan counters.
func NestedTransferStatsSnapshot() NestedTransferStats {
	return NestedTransferStats{
		RawGroups:   nestedTransferCounters.rawGroups.Load(),
		RawFastPath: nestedTransferCounters.rawFastPath.Load(),
		RawDecoded:  nestedTransferCounters.rawDecoded.Load(),
		MapGroups:   nestedTransferCounters.mapGroups.Load(),
		LeavesFound: nestedTransferCounters.leavesFound.Load(),
	}
}

// processNested reports the leaf copies under one group in value, deleting
// them on strip. changed is true only when strip removed a leaf here or
// below; the caller then writes out back over the old entry. Find never
// deletes, encodes, or mutates. A map is edited in place; a
// json.RawMessage is decoded at most once here, re-encoded only when strip
// changed it, and otherwise returned verbatim.
func processNested(value any, group nestedGroup, strip bool) (any, []string, bool) {
	switch obj := value.(type) {
	case map[string]any:
		nestedTransferCounters.mapGroups.Add(1)
		found, changed := []string(nil), false
		if len(group.children) > 0 {
			for _, child := range group.children {
				out, names, childChanged := processNested(obj[child.segment], child, strip)
				found = append(found, names...)
				if childChanged {
					obj[child.segment] = out
					changed = true
				}
			}
		} else {
			for _, key := range nestedLeafKeys {
				if _, ok := obj[key]; ok {
					found = append(found, group.prefix+"."+key)
					nestedTransferCounters.leavesFound.Add(1)
					if strip {
						delete(obj, key)
						changed = true
					}
				}
			}
		}
		return value, found, changed
	case json.RawMessage:
		if len(obj) == 0 { // absent child of a raw parent
			return value, nil, false
		}
		nestedTransferCounters.rawGroups.Add(1)
		// A leaf key not written literally has an escape, hence a backslash.
		// Absence needs both: no backslash in the complete object and no
		// leaf needle present. Segment names are not needles.
		if bytes.IndexByte(obj, '\\') < 0 && !bytes.Contains(obj, nestedLeafNeedles[0]) &&
			!bytes.Contains(obj, nestedLeafNeedles[1]) && !bytes.Contains(obj, nestedLeafNeedles[2]) {
			nestedTransferCounters.rawFastPath.Add(1)
			return value, nil, false
		}
		nestedTransferCounters.rawDecoded.Add(1)
		var fields map[string]json.RawMessage
		if json.Unmarshal(obj, &fields) != nil || fields == nil {
			return value, nil, false
		}
		found, changed := []string(nil), false
		if len(group.children) > 0 {
			for _, child := range group.children {
				out, names, childChanged := processNested(fields[child.segment], child, strip)
				found = append(found, names...)
				if childChanged {
					fields[child.segment], _ = out.(json.RawMessage)
					changed = true
				}
			}
		} else {
			for _, key := range nestedLeafKeys {
				if _, ok := fields[key]; ok {
					found = append(found, group.prefix+"."+key)
					nestedTransferCounters.leavesFound.Add(1)
					if strip {
						delete(fields, key)
						changed = true
					}
				}
			}
		}
		if !changed {
			return value, found, false
		}
		encoded, _ := json.Marshal(fields) // fields are valid JSON; cannot fail
		return json.RawMessage(encoded), found, true
	default:
		return value, nil, false
	}
}

// nestedTransferParamsIn returns the nested copies in body, deleting on strip.
func nestedTransferParamsIn(body map[string]any, strip bool) []string {
	var found []string
	for _, group := range nestedGroups {
		out, names, changed := processNested(body[group.segment], group, strip)
		found = append(found, names...)
		if changed {
			body[group.segment] = out
		}
	}
	return found
}

// FindTransferParams returns the names of the client copies of the
// transferParams in body: the top-level fields and the nested copies.
// Returns nil when none are present.
func FindTransferParams(body map[string]any) []string {
	var found []string
	for _, field := range transferParams {
		if _, ok := body[field]; ok {
			found = append(found, field)
		}
	}
	return append(found, nestedTransferParamsIn(body, false)...)
}

// StripTransferParams deletes the fields that FindTransferParams reports and
// returns their names. A dedicated token route keeps the client token IDs and
// drops only these fields.
func StripTransferParams(body map[string]any) []string {
	var stripped []string
	for _, field := range transferParams {
		if _, ok := body[field]; ok {
			delete(body, field)
			stripped = append(stripped, field)
		}
	}
	return append(stripped, nestedTransferParamsIn(body, true)...)
}

// isTokenArrayCompletionsPrompt reports whether a decoded /v1/completions
// prompt value is a token-ID array ([int, ...]) or batch of token-ID arrays
// ([[int, ...], ...]). String prompts, string arrays, empty arrays, and
// malformed elements return false.
func isTokenArrayCompletionsPrompt(prompt any) bool {
	arr, ok := prompt.([]any)
	if !ok || len(arr) == 0 {
		return false
	}
	if _, isSubArray := arr[0].([]any); isSubArray {
		for _, elem := range arr {
			sub, ok := elem.([]any)
			if !ok || !isNonEmptyIntArray(sub) {
				return false
			}
		}
		return true
	}
	return isNonEmptyIntArray(arr)
}

func isNonEmptyIntArray(arr []any) bool {
	if len(arr) == 0 {
		return false
	}
	for _, elem := range arr {
		if _, err := NonNegativeInt(elem); err != nil {
			return false
		}
	}
	return true
}

// IsExternalTextRoute reports whether apiType with the given decoded
// completions prompt value is an external text route subject to prompt-token
// and KV-transfer field sanitization. Dedicated token routes
// (/inference/v1/generate, /generate, and token-array /v1/completions) return
// false.
func IsExternalTextRoute(apiType APIType, completionsPrompt any) bool {
	switch apiType {
	case APITypeChatCompletions, APITypeMessages, APITypeResponses:
		return true
	case APITypeCompletions:
		return !isTokenArrayCompletionsPrompt(completionsPrompt)
	default:
		return false
	}
}

// FindExternalTextFields returns the names of any forbidden external text-route
// fields present in body: the ExternalTextRouteSanitizedFields in their order,
// then the nested copies. Returns nil when none are present.
func FindExternalTextFields(body map[string]any) []string {
	var found []string
	for _, field := range ExternalTextRouteSanitizedFields {
		if _, ok := body[field]; ok {
			found = append(found, field)
		}
	}
	return append(found, nestedTransferParamsIn(body, false)...)
}

// StripExternalTextFields deletes the fields that FindExternalTextFields
// reports from body and returns their names in the same order. Returns nil
// when none are present.
func StripExternalTextFields(body map[string]any) []string {
	var stripped []string
	for _, field := range ExternalTextRouteSanitizedFields {
		if _, ok := body[field]; ok {
			delete(body, field)
			stripped = append(stripped, field)
		}
	}
	return append(stripped, nestedTransferParamsIn(body, true)...)
}
