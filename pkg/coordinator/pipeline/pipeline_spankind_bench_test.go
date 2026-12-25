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

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// The pipeline and step spans always start with SpanKindInternal. Building
// that option inline at each Start call allocates a variadic slice (and
// boxes the option) per span; passing the package-level slice does not.
// These benchmarks isolate that difference under a noop tracer and under
// the SDK with NeverSample, the cheapest real-provider configuration.

var benchSpanSink trace.Span

func benchTracers(b *testing.B) map[string]trace.Tracer {
	b.Helper()
	sdk := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.NeverSample()))
	b.Cleanup(func() { _ = sdk.Shutdown(context.Background()) })
	return map[string]trace.Tracer{
		"noop":     noop.NewTracerProvider().Tracer(TracerScope),
		"sdkNever": sdk.Tracer(TracerScope),
	}
}

func BenchmarkSpanStartInlineKind(b *testing.B) {
	for name, tracer := range benchTracers(b) {
		b.Run(name, func(b *testing.B) {
			ctx := context.Background()
			b.ReportAllocs()
			for b.Loop() {
				_, span := tracer.Start(ctx, pipelineSpanName,
					trace.WithSpanKind(trace.SpanKindInternal))
				benchSpanSink = span
				span.End()
			}
		})
	}
}

func BenchmarkSpanStartHoistedKind(b *testing.B) {
	for name, tracer := range benchTracers(b) {
		b.Run(name, func(b *testing.B) {
			ctx := context.Background()
			b.ReportAllocs()
			for b.Loop() {
				_, span := tracer.Start(ctx, pipelineSpanName, internalSpanOpts...)
				benchSpanSink = span
				span.End()
			}
		})
	}
}
