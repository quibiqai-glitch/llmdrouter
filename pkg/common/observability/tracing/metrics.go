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

package tracing

import (
	"github.com/prometheus/client_golang/prometheus"
	compbasemetrics "k8s.io/component-base/metrics"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	metricsutil "github.com/llm-d/llm-d-router/pkg/common/observability/metrics"
)

// tracerCallsTotal counts Tracer calls by whether OTEL_TRACES_ENABLED_SCOPES
// excluded the scope. The tracing-on share of tracer resolutions is
// sum(llm_d_tracer_calls_total{excluded="false"}) / sum(llm_d_tracer_calls_total).
// There is no scope label: scope names are constants in caller packages
// that import this package, so listing them here would duplicate them.
var tracerCallsTotal = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "llm_d_tracer_calls_total",
		Help: metricsutil.HelpMsgWithStability(
			"Total number of tracer resolutions, by whether the scope is excluded by OTEL_TRACES_ENABLED_SCOPES.",
			compbasemetrics.ALPHA),
	},
	[]string{"excluded"},
)

// tracerCallCounters holds the pre-resolved children, indexed by excluded
// (0 = enabled, 1 = excluded), so recording a call is one atomic increment
// with no label resolution or allocation on the per-request path.
var tracerCallCounters = [2]prometheus.Counter{
	tracerCallsTotal.WithLabelValues("false"),
	tracerCallsTotal.WithLabelValues("true"),
}

func init() {
	metrics.Registry.MustRegister(tracerCallsTotal)
}

// recordTracerCall counts one Tracer resolution.
func recordTracerCall(excluded bool) {
	if excluded {
		tracerCallCounters[1].Inc()
		return
	}
	tracerCallCounters[0].Inc()
}
