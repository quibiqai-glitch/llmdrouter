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
	"strconv"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	compbasemetrics "k8s.io/component-base/metrics"

	errcommon "github.com/llm-d/llm-d-router/pkg/common/error"
	metricsutil "github.com/llm-d/llm-d-router/pkg/common/observability/metrics"
)

// llmdCapacityRejectionsTotal counts the capacity rejections (HTTP 429) the
// EPP itself answers, split by why the request was dropped and by the
// Retry-After delay band the client was told to wait. It is the denominator
// for the retry hint: the share of rejections carrying a hint, and the band
// they fall in, cannot be read from request_error_total or
// request_outcome_total, which record neither header. Upstream 429s relayed
// to the client are not counted; the EPP did not originate them.
//
// Both labels are bounded by construction: reason is folded onto the known
// RequestDroppedReason values (plus "none" and "other"), and the emitted
// delta-seconds value is folded onto a fixed set of bands, so cardinality
// stays in the low hundreds however the headers are produced.
var llmdCapacityRejectionsTotal = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Subsystem: LLMDRouterEndpointPickerSubsystem,
		Name:      "capacity_rejections_total",
		Help:      metricsutil.HelpMsgWithStability("Capacity rejections (HTTP 429) answered by the EPP, by dropped reason and emitted Retry-After delay band in seconds (none when no hint was emitted).", compbasemetrics.ALPHA),
	},
	[]string{"reason", "retry_after_band"},
)

// RecordCapacityRejection counts one HTTP 429 the EPP is about to answer,
// reading the dropped reason and Retry-After hint from the headers that will
// be sent to the client. Callers decide the response is a capacity rejection;
// this only classifies it. Header keys are matched case-insensitively because
// locally answered replies do not all build their headers through errcommon.
func RecordCapacityRejection(headers map[string]string) {
	reason := boundedDroppedReason(headerValue(headers, errcommon.RequestDroppedReasonHeaderKey))
	band := retryAfterBand(headerValue(headers, errcommon.RetryAfterHeaderKey))
	llmdCapacityRejectionsTotal.WithLabelValues(reason, band).Inc()
}

func headerValue(headers map[string]string, key string) string {
	if value, ok := headers[key]; ok {
		return value
	}
	for k, value := range headers {
		if strings.EqualFold(k, key) {
			return value
		}
	}
	return ""
}

// boundedDroppedReason folds a dropped-reason header onto the known reasons.
// An absent header is "none" (some rejection sites set no reason); an
// unrecognised value is "other", so a new or malformed reason cannot mint
// unbounded series.
func boundedDroppedReason(reason string) string {
	switch errcommon.RequestDroppedReason(reason) {
	case errcommon.RequestDroppedReasonSaturated,
		errcommon.RequestDroppedReasonFlowLimit,
		errcommon.RequestDroppedReasonNoEndpoints,
		errcommon.RequestDroppedReasonTTLExpired,
		errcommon.RequestDroppedReasonContextCancelled,
		errcommon.RequestDroppedReasonShuttingDown,
		errcommon.RequestDroppedReasonInternal,
		errcommon.RequestDroppedReasonOverQuota,
		errcommon.RequestDroppedReasonSizeLimit,
		errcommon.RequestDroppedReasonEvicted,
		errcommon.RequestDroppedReasonEvictedQueuePressure,
		errcommon.RequestDroppedReasonEvictedPriority:
		return reason
	case "":
		return "none"
	default:
		return "other"
	}
}

// retryAfterBand folds an emitted Retry-After delta-seconds value onto a
// fixed band. The bands separate the regimes the hint producers emit: the
// flow-control hint is capped at 30s, so "30" isolates hints at that cap
// (where jitter is truncated away) from the spread below it, while the
// bands above 30s cover quota refill and daily-budget resets. An absent
// header is "none"; a present but unparseable or non-positive value is
// "invalid", so a broken emitter is visible instead of reading as no hint.
func retryAfterBand(value string) string {
	if value == "" {
		return "none"
	}
	secs, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || secs <= 0 {
		return "invalid"
	}
	switch {
	case secs == 1:
		return "1"
	case secs <= 5:
		return "2-5"
	case secs <= 15:
		return "6-15"
	case secs < 30:
		return "16-29"
	case secs == 30:
		return "30"
	case secs <= 60:
		return "31-60"
	case secs <= 300:
		return "61-300"
	case secs <= 3600:
		return "301-3600"
	default:
		return "3601+"
	}
}
