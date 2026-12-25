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

package proxy

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	errcommon "github.com/llm-d/llm-d-router/pkg/common/error"
	"github.com/llm-d/llm-d-router/pkg/epp/engine"
	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	eppmetrics "github.com/llm-d/llm-d-router/pkg/epp/metrics"
)

// capacityRejections reads one series of llm_d_epp_capacity_rejections_total
// from the shared registry, 0 when the series does not exist yet.
func capacityRejections(t *testing.T, reason, band string) float64 {
	t.Helper()
	families, err := ctrlmetrics.Registry.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() != "llm_d_epp_capacity_rejections_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, pair := range metric.GetLabel() {
				labels[pair.GetName()] = pair.GetValue()
			}
			if labels["reason"] == reason && labels["retry_after_band"] == band {
				return metric.GetCounter().GetValue()
			}
		}
	}
	return 0
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// Standalone mode answers locally instead of through the ext-proc hooks, so
// its egress must count capacity rejections itself: engine errors via fail,
// local replies, and only 429s the EPP originates, never upstream relays.
func TestRoundTrip_CountsCapacityRejections(t *testing.T) {
	eppmetrics.Register()
	pod := &fwkdl.EndpointMetadata{Address: "10.0.0.1", Port: "8000"}
	quotaHeaders := map[string]string{
		errcommon.RequestDroppedReasonHeaderKey: string(errcommon.RequestDroppedReasonOverQuota),
		errcommon.RetryAfterHeaderKey:           "17",
	}

	run := func(t *testing.T, d *director, transport http.RoundTripper) *http.Response {
		t.Helper()
		rt := NewRoundTripper(newEngine(t, d, engine.Config{}), Config{PodTransport: transport})
		resp, err := rt.RoundTrip(newRequest(t.Context(), t, http.MethodPost, chatPath, chatBody))
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return resp
	}

	// Engine error answered by fail(): counted once, by reason and band.
	before := capacityRejections(t, "rejected-over-quota", "16-29")
	resp := run(t, &director{pod: pod, err: errcommon.Error{
		Code: errcommon.ResourceExhausted, Msg: "over quota", Headers: quotaHeaders,
	}}, &countingTransport{})
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	assert.Equal(t, before+1, capacityRejections(t, "rejected-over-quota", "16-29"))

	// A non-429 local answer with the same headers is not a capacity
	// rejection and must not count.
	resp = run(t, &director{pod: pod, err: errcommon.Error{
		Code: errcommon.ServiceUnavailable, Msg: "unavailable", Headers: quotaHeaders,
	}}, &countingTransport{})
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, before+1, capacityRejections(t, "rejected-over-quota", "16-29"))

	// A 429 local reply (the DecisionLocalReply path) counts too.
	before = capacityRejections(t, "rejected-size-limit", "6-15")
	resp = run(t, &director{pod: pod, answer: http.StatusTooManyRequests, answerHeaders: map[string]string{
		errcommon.RequestDroppedReasonHeaderKey: string(errcommon.RequestDroppedReasonSizeLimit),
		errcommon.RetryAfterHeaderKey:           "7",
	}}, &countingTransport{})
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	assert.Equal(t, before+1, capacityRejections(t, "rejected-size-limit", "6-15"))

	// An upstream 429 relayed to the client is not EPP-originated.
	before = capacityRejections(t, "rejected-over-quota", "16-29")
	upstream := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			Status:     "429 Too Many Requests",
			StatusCode: http.StatusTooManyRequests,
			Proto:      "HTTP/1.1",
			ProtoMajor: 1,
			ProtoMinor: 1,
			Header: http.Header{
				errcommon.RequestDroppedReasonHeaderKey: {string(errcommon.RequestDroppedReasonOverQuota)},
				errcommon.RetryAfterHeaderKey:           {"17"},
			},
			Body:          io.NopCloser(strings.NewReader("{}")),
			ContentLength: 2,
			Request:       req,
		}, nil
	})
	resp = run(t, &director{pod: pod}, upstream)
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	assert.Equal(t, before, capacityRejections(t, "rejected-over-quota", "16-29"))
}
