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

func TestTracerCallsCounter(t *testing.T) {
	// Mutates the enabledScopes global; never call t.Parallel here.
	t.Cleanup(func() { enabledScopes.Store(nil) })
	const known = "llm-d-router/pkg/epp/scheduling"
	enabledScopes.Store(parseEnabledScopes(known))
	beforeEnabled := testutil.ToFloat64(tracerCallsTotal.WithLabelValues("false"))
	beforeExcluded := testutil.ToFloat64(tracerCallsTotal.WithLabelValues("true"))

	Tracer(known)               // listed scope: enabled
	Tracer(known)               // cache hit still counts as a resolution
	Tracer()                    // default scope is unlisted: excluded
	Tracer("example.com/other") // unknown scope, unlisted: excluded
	enabledScopes.Store(nil)
	Tracer("example.com/other") // unknown scope, all enabled: enabled

	if got := testutil.ToFloat64(tracerCallsTotal.WithLabelValues("false")) - beforeEnabled; got != 3 {
		t.Errorf("llm_d_tracer_calls_total{excluded=\"false\"} delta = %v, want 3", got)
	}
	if got := testutil.ToFloat64(tracerCallsTotal.WithLabelValues("true")) - beforeExcluded; got != 2 {
		t.Errorf("llm_d_tracer_calls_total{excluded=\"true\"} delta = %v, want 2", got)
	}
	if got := testutil.CollectAndCount(tracerCallsTotal); got != 2 {
		t.Errorf("llm_d_tracer_calls_total series = %d, want 2", got)
	}
}

var benchTracer trace.Tracer

func BenchmarkTracer(b *testing.B) {
	b.Cleanup(func() { enabledScopes.Store(nil) })
	enabledScopes.Store(parseEnabledScopes("llm-d-router/pkg/epp/scheduling"))
	for _, tc := range []struct{ name, scope string }{
		{"enabled_scope", "llm-d-router/pkg/epp/scheduling"},
		{"excluded_scope", "llm-d-router/pkg/kvcache"},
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
