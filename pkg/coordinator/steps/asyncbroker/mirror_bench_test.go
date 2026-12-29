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

package asyncbroker

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/go-logr/logr"

	"github.com/llm-d/llm-d-router/pkg/coordinator/pipeline"
)

func benchMirrorStep(queueCap int) *Step {
	return &Step{
		cfg:    &asyncBrokerConfig{},
		logger: logr.Discard(),
		mirrors: &mirrorManager{
			targets:  []*mirrorTarget{{cfg: asyncMirroringConfig{}}},
			submitCh: make(chan mirrorSubmitJob, queueCap),
			logger:   logr.Discard(),
		},
	}
}

func benchMirrorReqCtx() *pipeline.RequestContext {
	return &pipeline.RequestContext{
		RequestID:       "req-bench",
		OriginalPath:    "/v1/chat/completions",
		OriginalHeaders: http.Header{},
		Model:           "test-model",
	}
}

// BenchmarkMirrorSubmitAdmission measures the normal-path cost of admitting
// one mirrored request into a non-full submit queue (passthrough mode,
// pre-encoded payload, one sampled target). The step is rebuilt every 512
// admissions so queue depth and any byte budget stay below their caps; the
// rebuild cost is amortised over 512 admissions on both sides.
func BenchmarkMirrorSubmitAdmission(b *testing.B) {
	payload := make([]byte, 4<<10)
	reqCtx := benchMirrorReqCtx()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	var step *Step
	for i := 0; i < b.N; i++ {
		if i%512 == 0 {
			step = benchMirrorStep(mirrorSubmitQueueSize)
		}
		if _, ok := step.mirrorRequest(ctx, reqCtx, asyncModePassthrough, "team-a", 0, payload); !ok {
			b.Fatal("admission into non-full queue dropped")
		}
	}
}

// BenchmarkMirrorSubmitQueueRetainedBytes fills a fresh submit queue with
// distinct payloads and reports the exact retained payload bytes admitted
// (sum of len(job.payload) over queued jobs) and the drop count. This is
// the heap-bound claim: count-only admission retains jobs*payload, byte
// admission retains at most the byte budget. Payload allocation is inside
// the loop on both sides, so ns/op and B/op are supporting numbers only;
// admitted_MiB/op is the headline exact count.
func BenchmarkMirrorSubmitQueueRetainedBytes(b *testing.B) {
	for _, tc := range []struct {
		name    string
		payload int
		jobs    int
	}{
		{name: "4KiB_x256", payload: 4 << 10, jobs: 256},
		{name: "128KiB_x256", payload: 128 << 10, jobs: 256},
		{name: "256KiB_x256", payload: 256 << 10, jobs: 256},
		{name: "1MiB_x64", payload: 1 << 20, jobs: 64},
	} {
		b.Run(tc.name, func(b *testing.B) {
			reqCtx := benchMirrorReqCtx()
			ctx := context.Background()
			var admittedBytes, dropped int64
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				step := benchMirrorStep(mirrorSubmitQueueSize)
				for j := 0; j < tc.jobs; j++ {
					payload := make([]byte, tc.payload)
					payload[0] = byte(j)
					reqCtx.RequestID = fmt.Sprintf("req-bench-%d", j)
					if _, ok := step.mirrorRequest(ctx, reqCtx, asyncModePassthrough, "team-a", 0, payload); !ok {
						dropped++
					}
				}
				for len(step.mirrors.submitCh) > 0 {
					job := <-step.mirrors.submitCh
					admittedBytes += int64(len(job.payload))
				}
			}
			b.ReportMetric(float64(admittedBytes)/float64(b.N)/(1<<20), "admitted_MiB/op")
			b.ReportMetric(float64(dropped)/float64(b.N), "dropped/op")
		})
	}
}
