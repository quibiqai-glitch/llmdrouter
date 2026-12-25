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

package pipeline

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"sigs.k8s.io/controller-runtime/pkg/log"

	logutil "github.com/llm-d/llm-d-router/pkg/common/observability/logging"
)

var benchExecuteErr error

// BenchmarkPipelineExecute measures executor per-request overhead with no-op
// steps and a preset RevisionDecisionID, so the numbers reflect executor
// bookkeeping rather than step work or UUID generation. The discard logger
// disables the step-timings summary; the enabled logger formats it at the
// default verbosity and discards the output.
func BenchmarkPipelineExecute(b *testing.B) {
	ok := func(_ context.Context, _ *RequestContext) error { return nil }
	steps := []Step{
		&mockStep{name: "render", fn: ok},
		&mockStep{name: "prefill", fn: ok},
		&mockStep{name: "decode", fn: ok},
	}
	loggers := []struct {
		name   string
		logger logr.Logger
	}{
		{"timings_disabled", logr.Discard()},
		{"timings_enabled", funcr.New(func(_, _ string) {}, funcr.Options{Verbosity: logutil.DEFAULT})},
	}
	for _, l := range loggers {
		b.Run(l.name, func(b *testing.B) {
			ctx := log.IntoContext(context.Background(), l.logger)
			p := New(steps)
			b.ReportAllocs()
			for b.Loop() {
				benchExecuteErr = p.Execute(ctx, &RequestContext{
					Model:              "m",
					RevisionDecisionID: "bench",
					ParseDuration:      time.Millisecond,
				})
			}
		})
	}
}
