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
	"github.com/prometheus/client_golang/prometheus"
	compbasemetrics "k8s.io/component-base/metrics"

	metricsutil "github.com/llm-d/llm-d-router/pkg/common/observability/metrics"
)

// Causes for extProcFailOpenCauseTotal. The label set is closed: recording an
// unknown cause is a no-op so a caller cannot grow series cardinality.
const (
	// ExtProcFailOpenCauseErroredUnmapped counts reachable-processor errors
	// with no stated client answer of their own. Each one is answered with
	// the FormatError fallback instead of a stream error.
	ExtProcFailOpenCauseErroredUnmapped = "errored_unmapped"
	// ExtProcFailOpenCauseProtocol counts ext_proc frames that violate the
	// processing-mode contract, answered 400 instead of a stream error.
	ExtProcFailOpenCauseProtocol = "protocol"
)

var extProcFailOpenCauseTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Subsystem: LLMDRouterEndpointPickerSubsystem,
	Name:      "extproc_failopen_cause_total",
	Help: metricsutil.HelpMsgWithStability(
		"Reachable ext_proc errors answered directly instead of returned as a stream error that Envoy failure_mode_allow would fail open, by cause. An unreachable processor cannot count itself; use Envoy cluster stats for that cause.",
		compbasemetrics.ALPHA),
}, []string{"cause"})

// RecordExtProcFailOpenCause counts one reachable-processor error that was
// answered directly. Unknown causes are ignored.
func RecordExtProcFailOpenCause(cause string) {
	switch cause {
	case ExtProcFailOpenCauseErroredUnmapped, ExtProcFailOpenCauseProtocol:
		extProcFailOpenCauseTotal.WithLabelValues(cause).Inc()
	}
}
