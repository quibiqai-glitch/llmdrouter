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

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/log"

	logutil "github.com/llm-d/llm-d-router/pkg/common/observability/logging"
)

// enabledSink is a logr sink that reports the default verbosity as enabled
// and discards records without formatting them, so benchmarks measure the
// executor's own accounting rather than a log encoder.
type enabledSink struct{ records int }

func (s *enabledSink) Init(logr.RuntimeInfo)          {}
func (s *enabledSink) Enabled(level int) bool         { return level <= logutil.DEFAULT }
func (s *enabledSink) Info(int, string, ...any)       { s.records++ }
func (s *enabledSink) Error(error, string, ...any)    {}
func (s *enabledSink) WithValues(...any) logr.LogSink { return s }
func (s *enabledSink) WithName(string) logr.LogSink   { return s }

var benchExecuteErr error

// BenchmarkPipelineExecute measures executor bookkeeping per request for
// representative step shapes. Steps are no-ops and RevisionDecisionID is
// preset, so the numbers exclude step work and UUID generation. The discard
// shapes run with the timing summary disabled; the enabled shapes run with
// it enabled, matching the coordinator's default log level.
func BenchmarkPipelineExecute(b *testing.B) {
	ok := func(_ context.Context, _ *RequestContext) error { return nil }
	shapes := []struct {
		name  string
		steps []Step
	}{
		{"decode-only", []Step{&mockStep{name: "decode", fn: ok}}},
		{"render-prefill-decode", []Step{
			&mockStep{name: "render", fn: ok},
			&mockStep{name: "prefill", fn: ok},
			&mockStep{name: "decode", fn: ok},
		}},
	}
	for _, shape := range shapes {
		for _, logger := range []struct {
			name string
			ctx  context.Context
		}{
			{"discard", log.IntoContext(context.Background(), logr.Discard())},
			{"enabled", log.IntoContext(context.Background(), logr.New(&enabledSink{}))},
		} {
			b.Run(shape.name+"/"+logger.name, func(b *testing.B) {
				p := New(shape.steps)
				b.ReportAllocs()
				for b.Loop() {
					benchExecuteErr = p.Execute(logger.ctx, &RequestContext{
						Model:              "m",
						RevisionDecisionID: "bench",
					})
				}
			})
		}
	}
}
