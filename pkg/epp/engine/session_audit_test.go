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

package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	fwkrequest "github.com/llm-d/llm-d-router/pkg/epp/framework/common/request"
	"github.com/llm-d/llm-d-router/pkg/epp/requestcontrol"
)

// auditLines returns a session whose log output is captured, plus the
// captured lines. Verbosity is set high enough for DEFAULT records.
func auditSession(t *testing.T) (*Session, *[]string) {
	t.Helper()
	var lines []string
	sess := &Session{deps: &SessionDeps{}, ctx: context.Background()}
	sess.logger = funcr.New(func(_, args string) {
		lines = append(lines, args)
	}, funcr.Options{Verbosity: 5})
	sess.Request = &requestcontrol.Request{ID: "req-audit-1"}
	sess.IncomingModelName = "model-a"
	sess.TargetModelName = "model-a"
	return sess, &lines
}

func auditRecords(lines []string) []string {
	var out []string
	for _, l := range lines {
		if strings.Contains(l, "request usage audit") {
			out = append(out, l)
		}
	}
	return out
}

func TestSessionClose_EmitsOneUsageAuditRecord(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		arrange func(*Session)
		ctx     func() context.Context
		want    []string
	}{
		{
			name: "completed_reported",
			arrange: func(s *Session) {
				s.responseComplete = true
				s.usageReported = true
				s.Usage = fwkrequest.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}
			},
			want: []string{`"outcome"="completed"`, `"partial"=false`, `"usageSource"="reported"`, `"promptTokens"=10`, `"completionTokens"=5`},
		},
		{
			name:    "cancelled_missing_usage",
			arrange: func(s *Session) {},
			ctx: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			want: []string{`"outcome"="client_disconnect"`, `"partial"=true`, `"usageSource"="missing"`, `"promptTokens"=0`},
		},
		{
			name: "evicted_salvaged_wins_over_reported",
			arrange: func(s *Session) {
				s.evicted = true
				s.usageReported = true
				s.usageSalvaged = true
				s.Usage = fwkrequest.Usage{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10}
			},
			want: []string{`"outcome"="evicted"`, `"partial"=true`, `"usageSource"="salvaged"`},
		},
		{
			name:    "not_observed_still_recorded",
			arrange: func(s *Session) { s.responseProcessingSkipped = true },
			want:    []string{`"outcome"="not_observed"`, `"usageSource"="missing"`},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess, lines := auditSession(t)
			tc.arrange(sess)
			ctx := context.Background()
			if tc.ctx != nil {
				ctx = tc.ctx()
			}
			sess.Close(ctx)
			sess.Close(ctx) // second Close must not emit a second record
			records := auditRecords(*lines)
			require.Len(t, records, 1, "exactly one audit record per session")
			assert.Contains(t, records[0], `"requestID"="req-audit-1"`)
			for _, want := range tc.want {
				assert.Contains(t, records[0], want)
			}
		})
	}
}

// TestSessionClose_UsageAuditWiringThroughResponseBody drives usage through
// the real merge sites in handleResponseBodyAt instead of setting the
// provenance flags directly, so deleting either flag set there — or the
// emit call in Close — fails this test.
func TestSessionClose_UsageAuditWiringThroughResponseBody(t *testing.T) {
	t.Parallel()

	newWiredSession := func(t *testing.T) (*Session, *[]string) {
		t.Helper()
		var lines []string
		sess := NewSession(context.Background(), SessionDeps{
			ParserRegistry: newTestParserRegistry(),
			Director:       &noopDirector{},
		})
		sess.logger = funcr.New(func(_, args string) {
			lines = append(lines, args)
		}, funcr.Options{Verbosity: 5})
		sess.Request.ID = "req-audit-1"
		sess.IncomingModelName = "model-a"
		sess.TargetModelName = "model-a"
		return sess, &lines
	}

	t.Run("parsed_usage_reported", func(t *testing.T) {
		t.Parallel()
		sess, lines := newWiredSession(t)
		sess.Response.Headers = map[string]string{}
		sess.OnResponseBodyChunk(context.Background(), []byte(respBodyFixture), true)
		require.Equal(t, 11, sess.Usage.PromptTokens)
		require.Equal(t, 100, sess.Usage.CompletionTokens)

		sess.Close(context.Background())
		records := auditRecords(*lines)
		require.Len(t, records, 1, "exactly one audit record per session")
		assert.Contains(t, records[0], `"outcome"="completed"`)
		assert.Contains(t, records[0], `"usageSource"="reported"`)
		assert.Contains(t, records[0], `"promptTokens"=11`)
		assert.Contains(t, records[0], `"completionTokens"=100`)
	})

	t.Run("salvaged_usage_from_dropped_oversized_line", func(t *testing.T) {
		t.Parallel()
		sess, lines := newWiredSession(t)
		sess.Response.Headers = map[string]string{"content-type": "text/event-stream"}
		stream := `data: {"choices":[{"delta":{"content":"` + strings.Repeat("x", maxSSELineBytes) +
			`"}}],"usage":{"prompt_tokens":42,"completion_tokens":7,"total_tokens":49}}`
		for i := 0; i < len(stream); i += 65536 {
			end := min(i+65536, len(stream))
			sess.handleResponseBody(context.Background(), []byte(stream[i:end]), end == len(stream))
		}
		require.Equal(t, 42, sess.Usage.PromptTokens)
		require.Equal(t, 7, sess.Usage.CompletionTokens)

		sess.Close(context.Background())
		records := auditRecords(*lines)
		require.Len(t, records, 1, "exactly one audit record per session")
		assert.Contains(t, records[0], `"outcome"="incomplete"`)
		assert.Contains(t, records[0], `"partial"=true`)
		assert.Contains(t, records[0], `"usageSource"="salvaged"`)
		assert.Contains(t, records[0], `"promptTokens"=42`)
		assert.Contains(t, records[0], `"completionTokens"=7`)
	})
}
