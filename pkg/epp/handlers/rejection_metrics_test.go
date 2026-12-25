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

package handlers

import (
	"net/http"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	errcommon "github.com/llm-d/llm-d-router/pkg/common/error"
	"github.com/llm-d/llm-d-router/pkg/epp/engine"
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

// The ext-proc egress hooks are the only thing wiring the counter to real
// rejections: deleting either, or widening its gate past 429 /
// ResourceExhausted, must fail here.
func TestEgressHooksCountCapacityRejections(t *testing.T) {
	eppmetrics.Register()

	flowHeaders := map[string]string{
		errcommon.RequestDroppedReasonHeaderKey: string(errcommon.RequestDroppedReasonFlowLimit),
		errcommon.RetryAfterHeaderKey:           "3",
	}
	before := capacityRejections(t, "rejected-flow-limit", "2-5")
	localReplyToImmediateResponse(&engine.LocalReply{StatusCode: http.StatusTooManyRequests, Headers: flowHeaders})
	assert.Equal(t, before+1, capacityRejections(t, "rejected-flow-limit", "2-5"))
	localReplyToImmediateResponse(&engine.LocalReply{StatusCode: http.StatusServiceUnavailable, Headers: flowHeaders})
	assert.Equal(t, before+1, capacityRejections(t, "rejected-flow-limit", "2-5"))

	ttlHeaders := map[string]string{
		errcommon.RequestDroppedReasonHeaderKey: string(errcommon.RequestDroppedReasonTTLExpired),
		errcommon.RetryAfterHeaderKey:           "45",
	}
	before = capacityRejections(t, "rejected-ttl-expired", "31-60")
	sess := engine.NewSession(t.Context(), engine.SessionDeps{})
	require.NoError(t, sendRequestError(t.Context(), &mockProcessServer{}, sess, logr.Discard(), errcommon.Error{
		Code: errcommon.ResourceExhausted, Msg: "queue ttl expired", Headers: ttlHeaders,
	}))
	assert.Equal(t, before+1, capacityRejections(t, "rejected-ttl-expired", "31-60"))
	require.NoError(t, sendRequestError(t.Context(), &mockProcessServer{}, sess, logr.Discard(), errcommon.Error{
		Code: errcommon.ServiceUnavailable, Msg: "unavailable", Headers: ttlHeaders,
	}))
	assert.Equal(t, before+1, capacityRejections(t, "rejected-ttl-expired", "31-60"))
}
