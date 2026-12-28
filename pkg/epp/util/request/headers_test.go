/*
Copyright 2025 The Kubernetes Authors.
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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	errcommon "github.com/llm-d/llm-d-router/pkg/common/error"
	reqcommon "github.com/llm-d/llm-d-router/pkg/common/request"
	"github.com/llm-d/llm-d-router/pkg/common/routing"
	"github.com/llm-d/llm-d-router/pkg/epp/metadata"
)

func TestIsSystemOwnedHeaderIncludesAliases(t *testing.T) {
	t.Parallel()

	systemHeaders := []string{
		metadata.FlowFairnessIDKey,
		metadata.OldFlowFairnessIDKey,
		metadata.FlowUserIDKey,
		metadata.InferenceTTLHeaderKey,
		metadata.ObjectiveKey,
		metadata.OldObjectiveKey,
		metadata.ModelNameRewriteKey,
		metadata.OldModelNameRewriteKey,
		metadata.SubsetFilterKey,
		metadata.TTFTSLOHeaderKey,
		metadata.OldTTFTSLOHeaderKey,
		metadata.TPOTSLOHeaderKey,
		metadata.OldTPOTSLOHeaderKey,
		metadata.VideoFPSHeaderKey,
		metadata.VideoDurationHeaderKey,
		metadata.VideoResolutionHeaderKey,
		metadata.AudioDurationHeaderKey,
		metadata.AudioBytesPerSecondHeaderKey,
		reqcommon.RevisionDecisionIDHeaderKey,
		reqcommon.UnsanitizedBodyHeaderKey,
		reqcommon.TrustedCallerAuthHeaderKey,
		reqcommon.TrustedRoutingAuthHeaderKey,
		routing.EndpointPinHeader,
		metadata.DestinationEndpointKey,
		metadata.DestinationEndpointServedKey,
		metadata.FlowQueueDurationHeaderKey,
		errcommon.RequestDroppedReasonHeaderKey,
		"Content-Length",
		"traceparent",
		"tracestate",
		"baggage",
	}

	for _, header := range systemHeaders {
		assert.True(t, IsSystemOwnedHeader(header), "header %q should be system-owned", header)
	}
	assert.False(t, IsSystemOwnedHeader("x-user-data"))
	// x-llm-d-peer-topology must reach both the backend request (harmless, model
	// servers ignore it) and the response to the coordinator/client
	// (topology-stamp-handler's own output) unfiltered.
	assert.False(t, IsSystemOwnedHeader("x-llm-d-peer-topology"))
	// Upstream model servers legitimately emit Retry-After on 429s; keeping it out of
	// OutputInjectionHeaders preserves those headers in HandleResponseHeaders.
	assert.False(t, IsSystemOwnedHeader(errcommon.RetryAfterHeaderKey))
	// CallerAuthHeaders must not live in InputControlHeaders so a multi-cluster
	// hub with forwardInputControlHeaders never forwards the per-hop signature.
	assert.True(t, CallerAuthHeaders.Has(reqcommon.TrustedCallerAuthHeaderKey))
	assert.False(t, InputControlHeaders.Has(reqcommon.TrustedCallerAuthHeaderKey))
	// The coordinator's placeholder spans describe the prompt for the EPP only.
	assert.True(t, InputControlHeaders.Has(reqcommon.MMPlaceholderSpansHeaderKey))
}

func TestIsSystemOwnedHeaderCaseAndEdges(t *testing.T) {
	t.Parallel()

	assert.True(t, IsSystemOwnedHeader("content-length"))
	assert.True(t, IsSystemOwnedHeader("Content-Length"))
	assert.True(t, IsSystemOwnedHeader("CONTENT-LENGTH"))
	assert.True(t, IsSystemOwnedHeader("TRACEPARENT"))
	assert.False(t, IsSystemOwnedHeader("authorization"))
	assert.False(t, IsSystemOwnedHeader("Authorization"))
	assert.False(t, IsSystemOwnedHeader(""))
	assert.False(t, IsSystemOwnedHeader("X-"+strings.Repeat("A", 80)))
	assert.False(t, IsSystemOwnedHeader("X-Üser-Data"))
}

var systemOwnedSink bool

func BenchmarkIsSystemOwnedHeader(b *testing.B) {
	for _, tc := range []struct {
		name string
		keys []string
	}{
		{"lowercase_hit", []string{"content-length", "traceparent", "baggage"}},
		{"lowercase_miss", []string{"authorization", "content-type", "x-request-id"}},
		{"mixed_case_hit", []string{"Content-Length", "Traceparent", "Baggage"}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				for _, key := range tc.keys {
					systemOwnedSink = IsSystemOwnedHeader(key)
				}
			}
		})
	}
}
