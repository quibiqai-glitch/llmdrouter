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

package metrics

import (
	"testing"

	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	errcommon "github.com/llm-d/llm-d-router/pkg/common/error"
)

func TestRetryAfterBand(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{name: "absent", value: "", want: "none"},
		{name: "one_second", value: "1", want: "1"},
		{name: "two_seconds", value: "2", want: "2-5"},
		{name: "five_seconds", value: "5", want: "2-5"},
		{name: "six_seconds", value: "6", want: "6-15"},
		{name: "fifteen_seconds", value: "15", want: "6-15"},
		{name: "sixteen_seconds", value: "16", want: "16-29"},
		{name: "twenty_nine_seconds", value: "29", want: "16-29"},
		{name: "at_flow_control_cap", value: "30", want: "30"},
		{name: "just_above_cap", value: "31", want: "31-60"},
		{name: "one_minute", value: "60", want: "31-60"},
		{name: "sixty_one_seconds", value: "61", want: "61-300"},
		{name: "five_minutes", value: "300", want: "61-300"},
		{name: "three_hundred_one_seconds", value: "301", want: "301-3600"},
		{name: "one_hour", value: "3600", want: "301-3600"},
		{name: "just_over_one_hour", value: "3601", want: "3601+"},
		{name: "daily_budget", value: "86430", want: "3601+"},
		{name: "zero", value: "0", want: "invalid"},
		{name: "negative", value: "-5", want: "invalid"},
		{name: "http_date", value: "Wed, 21 Oct 2015 07:28:00 GMT", want: "invalid"},
		{name: "fractional", value: "1.5", want: "invalid"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, retryAfterBand(tc.value))
		})
	}
}

func TestBoundedDroppedReason(t *testing.T) {
	tests := []struct {
		name   string
		reason string
		want   string
	}{
		{name: "rejected-saturated", reason: string(errcommon.RequestDroppedReasonSaturated), want: "rejected-saturated"},
		{name: "rejected-flow-limit", reason: string(errcommon.RequestDroppedReasonFlowLimit), want: "rejected-flow-limit"},
		{name: "rejected-no-endpoints", reason: string(errcommon.RequestDroppedReasonNoEndpoints), want: "rejected-no-endpoints"},
		{name: "rejected-ttl-expired", reason: string(errcommon.RequestDroppedReasonTTLExpired), want: "rejected-ttl-expired"},
		{name: "rejected-context-cancelled", reason: string(errcommon.RequestDroppedReasonContextCancelled), want: "rejected-context-cancelled"},
		{name: "rejected-shutting-down", reason: string(errcommon.RequestDroppedReasonShuttingDown), want: "rejected-shutting-down"},
		{name: "rejected-internal", reason: string(errcommon.RequestDroppedReasonInternal), want: "rejected-internal"},
		{name: "rejected-over-quota", reason: string(errcommon.RequestDroppedReasonOverQuota), want: "rejected-over-quota"},
		{name: "rejected-size-limit", reason: string(errcommon.RequestDroppedReasonSizeLimit), want: "rejected-size-limit"},
		{name: "evicted", reason: string(errcommon.RequestDroppedReasonEvicted), want: "evicted"},
		{name: "evicted-queue-pressure", reason: string(errcommon.RequestDroppedReasonEvictedQueuePressure), want: "evicted-queue-pressure"},
		{name: "evicted-priority", reason: string(errcommon.RequestDroppedReasonEvictedPriority), want: "evicted-priority"},
		{name: "absent", reason: "", want: "none"},
		{name: "unrecognised", reason: "rejected-because-reasons", want: "other"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, boundedDroppedReason(tc.reason))
		})
	}
}

func TestRecordCapacityRejection(t *testing.T) {
	count := func(reason, band string) float64 {
		return promtestutil.ToFloat64(llmdCapacityRejectionsTotal.WithLabelValues(reason, band))
	}

	// Hinted flow-control rejection at the cap, no-hint rejection, and a
	// locally answered reply whose header keys are not errcommon-cased.
	before := map[string]float64{
		"saturated30":  count("rejected-saturated", "30"),
		"noneNone":     count("none", "none"),
		"evictedNone":  count("evicted", "none"),
		"otherInvalid": count("other", "invalid"),
	}
	RecordCapacityRejection(map[string]string{
		errcommon.RequestDroppedReasonHeaderKey: string(errcommon.RequestDroppedReasonSaturated),
		errcommon.RetryAfterHeaderKey:           "30",
	})
	RecordCapacityRejection(nil)
	RecordCapacityRejection(map[string]string{
		"X-Llm-D-Request-Dropped-Reason": string(errcommon.RequestDroppedReasonEvicted),
	})
	RecordCapacityRejection(map[string]string{
		errcommon.RequestDroppedReasonHeaderKey: "made-up-reason",
		errcommon.RetryAfterHeaderKey:           "soon",
	})

	require.Equal(t, before["saturated30"]+1, count("rejected-saturated", "30"))
	require.Equal(t, before["noneNone"]+1, count("none", "none"))
	require.Equal(t, before["evictedNone"]+1, count("evicted", "none"))
	require.Equal(t, before["otherInvalid"]+1, count("other", "invalid"))
}

// Registration is what makes the counter scrapeable; recording into an
// unregistered CounterVec would increment silently. Pin that Register puts
// the family on the shared registry under its exported name.
func TestCapacityRejectionsRegistered(t *testing.T) {
	RecordCapacityRejection(nil)
	Register()

	families, err := ctrlmetrics.Registry.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() == "llm_d_epp_capacity_rejections_total" {
			require.NotEmpty(t, family.GetMetric())
			return
		}
	}
	t.Fatal("llm_d_epp_capacity_rejections_total not found on the registry after Register")
}
