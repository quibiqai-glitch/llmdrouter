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

// tracerCallsTotal counts Tracer calls by instrumentation scope and whether
// OTEL_TRACES_ENABLED_SCOPES excluded that scope. The tracing-on share of
// tracer resolutions is
// sum(llm_d_tracer_calls_total{excluded="false"}) /
// sum(llm_d_tracer_calls_total), per scope or in aggregate. Every binary
// that resolves tracers serves the controller-runtime registry, so the
// counter is scrape-visible in the EPP, coordinator, and sidecar alike.
var tracerCallsTotal = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "llm_d_tracer_calls_total",
		Help: metricsutil.HelpMsgWithStability(
			"Total number of tracer resolutions, by instrumentation scope and whether the scope is excluded by OTEL_TRACES_ENABLED_SCOPES.",
			compbasemetrics.ALPHA),
	},
	[]string{"scope", "excluded"},
)

// knownTracerScopes are the instrumentation scopes production callers pass
// to Tracer, plus the default. A scope outside this set is counted under
// "other" so a caller-supplied string can never create a new series:
// cardinality is bounded at (len(knownTracerScopes)+1) x 2 series.
var knownTracerScopes = []string{
	instrumentationName,
	"llm-d-router/pkg/coordinator/pipeline",
	"llm-d-router/pkg/epp/framework/plugins/requesthandling",
	"llm-d-router/pkg/epp/framework/plugins/scheduling",
	"llm-d-router/pkg/epp/handlers",
	"llm-d-router/pkg/epp/requestcontrol",
	"llm-d-router/pkg/epp/scheduling",
	"llm-d-router/pkg/kvcache",
	"llm-d-router/pkg/kvcache/kvblock",
	"llm-d-router/pkg/kvevents",
	"llm-d-router/pkg/sidecar/proxy",
}

// tracerCallCounters holds the pre-resolved counter children, indexed by
// scope then excluded (0 = enabled, 1 = excluded), so recording a call is a
// map lookup and an atomic increment with no label resolution or allocation
// on the per-request path.
var tracerCallCounters = func() map[string][2]prometheus.Counter {
	counters := make(map[string][2]prometheus.Counter, len(knownTracerScopes)+1)
	for _, scope := range append(knownTracerScopes, "other") {
		counters[scope] = [2]prometheus.Counter{
			tracerCallsTotal.WithLabelValues(scope, "false"),
			tracerCallsTotal.WithLabelValues(scope, "true"),
		}
	}
	return counters
}()

func init() {
	metrics.Registry.MustRegister(tracerCallsTotal)
}

// recordTracerCall counts one Tracer resolution for name.
func recordTracerCall(name string, excluded bool) {
	children, ok := tracerCallCounters[name]
	if !ok {
		children = tracerCallCounters["other"]
	}
	if excluded {
		children[1].Inc()
		return
	}
	children[0].Inc()
}
