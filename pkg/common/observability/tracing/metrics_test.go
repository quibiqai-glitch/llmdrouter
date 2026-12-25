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
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.opentelemetry.io/otel/trace"
)

// tracerCallValue reads one llm_d_tracer_calls_total series. The counter is
// process-global and other tests resolve tracers, so assertions compare
// deltas around the calls under test.
func tracerCallValue(scope, excluded string) float64 {
	return testutil.ToFloat64(tracerCallsTotal.WithLabelValues(scope, excluded))
}

func TestTracerCallsCounter(t *testing.T) {
	// Mutates the enabledScopes global; never call t.Parallel here.
	t.Cleanup(func() { enabledScopes.Store(nil) })

	const known = "llm-d-router/pkg/epp/scheduling"
	enabledScopes.Store(parseEnabledScopes(known))

	before := map[[2]string]float64{}
	for _, series := range [][2]string{
		{known, "false"}, {known, "true"},
		{instrumentationName, "false"}, {instrumentationName, "true"},
		{"other", "false"}, {"other", "true"},
	} {
		before[series] = tracerCallValue(series[0], series[1])
	}

	Tracer(known)               // listed scope: enabled
	Tracer(known)               // cache hit still counts as a resolution
	Tracer()                    // default scope is unlisted: excluded
	Tracer("example.com/other") // unknown scope, unlisted: other/excluded

	enabledScopes.Store(nil)
	Tracer("example.com/other") // unknown scope, all enabled: other/enabled

	want := map[[2]string]float64{
		{known, "false"}:               2,
		{known, "true"}:                0,
		{instrumentationName, "false"}: 0,
		{instrumentationName, "true"}:  1,
		{"other", "false"}:             1,
		{"other", "true"}:              1,
	}
	for series, delta := range want {
		if got := tracerCallValue(series[0], series[1]) - before[series]; got != delta {
			t.Errorf("llm_d_tracer_calls_total{scope=%q,excluded=%q} delta = %v, want %v",
				series[0], series[1], got, delta)
		}
	}
}

// Series are pre-resolved for the known scopes plus "other", so the counter
// exports a bounded, fixed set of series from process start.
func TestTracerCallsCounterCardinality(t *testing.T) {
	if got, want := testutil.CollectAndCount(tracerCallsTotal), 2*(len(knownTracerScopes)+1); got != want {
		t.Errorf("llm_d_tracer_calls_total series = %d, want %d", got, want)
	}
}

var benchTracer trace.Tracer

func BenchmarkTracer(b *testing.B) {
	b.Cleanup(func() { enabledScopes.Store(nil) })
	enabledScopes.Store(parseEnabledScopes("llm-d-router/pkg/epp/scheduling"))
	for _, tc := range []struct {
		name  string
		scope string
	}{
		{"enabled_known_scope", "llm-d-router/pkg/epp/scheduling"},
		{"excluded_known_scope", "llm-d-router/pkg/kvcache"},
		{"unknown_scope", "example.com/other"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchTracer = Tracer(tc.scope)
			}
		})
	}
}
