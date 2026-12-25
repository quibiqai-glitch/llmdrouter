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

	logutil "github.com/llm-d/llm-d-router/pkg/common/observability/logging"
	fwkrequest "github.com/llm-d/llm-d-router/pkg/epp/framework/common/request"
)

// usageSource is the provenance of the token counts merged into a session.
// Worst source wins: salvaged counts came from a dropped oversized SSE line,
// so a session that merged any salvaged usage is not clean-reported even if
// the parser also reported usage. No estimation is performed; a session that
// merged nothing is missing, never synthesised.
type usageSource string

const (
	usageSourceReported usageSource = "reported"
	usageSourceSalvaged usageSource = "salvaged"
	usageSourceMissing  usageSource = "missing"
)

// usageHasCounts reports whether a merged usage block carried any count. An
// empty usage object ({}) decodes to a non-nil zero Usage; treating it as
// reported would audit an authoritative-looking zero for a session whose
// consumption is unknown, closing the reconciliation gap with a false number.
// It is therefore missing, like a session that merged nothing. A block with
// any nonzero count, including a cached-token count in prompt-token details,
// is reported even when another count is zero. Empty details carry no count.
func usageHasCounts(u fwkrequest.Usage) bool {
	return u.PromptTokens != 0 || u.CompletionTokens != 0 || u.TotalTokens != 0 ||
		(u.PromptTokenDetails != nil && u.PromptTokenDetails.CachedTokens != 0)
}

func (s *Session) usageSource() usageSource {
	switch {
	case s.usageSalvaged:
		return usageSourceSalvaged
	case s.usageReported:
		return usageSourceReported
	default:
		return usageSourceMissing
	}
}

// auditOutcome names how the session terminated, for the audit record.
func (s *Session) auditOutcome(ctxErr error) string {
	switch {
	case s.responseComplete:
		return "completed"
	case s.evicted:
		return "evicted"
	case s.responseProcessingSkipped:
		return "not_observed"
	case ctxErr != nil:
		return "client_disconnect"
	case s.lastErr != nil || s.responseStatusCode != "":
		return "error"
	default:
		return "incomplete"
	}
}

// emitUsageAudit writes exactly one per-session usage audit record. It is
// called only from Close, whose closed guard makes emission once per session
// lifecycle in-process; a process crash before Close emits nothing, so
// consumers must tolerate gaps keyed by requestID. Token histograms remain
// the aggregate source and are recorded only at end of stream; this record
// is the per-request source, including for sessions that never reach end of
// stream (cancelled, evicted, not observed), whose merged usage would
// otherwise be dropped unrecorded. The record carries no prompt, completion,
// headers or credentials. It is a log line, not a metric, so it adds no
// Prometheus cardinality; operators control volume via log verbosity.
func (s *Session) emitUsageAudit(ctx context.Context, ctxErr error) {
	logger := s.sessionLogger(ctx).V(logutil.DEFAULT)
	if !logger.Enabled() {
		return
	}
	fairnessID, _ := s.extractFairnessAndPriority()
	var requestID string
	if s.Request != nil {
		requestID = s.Request.ID
	}
	logger.Info("request usage audit",
		"requestID", requestID,
		"model", s.IncomingModelName,
		"targetModel", s.TargetModelName,
		"apiSurface", s.apiSurface.String(),
		"fairnessID", fairnessID,
		"outcome", s.auditOutcome(ctxErr),
		"partial", !s.responseComplete,
		"usageSource", string(s.usageSource()),
		"promptTokens", s.Usage.PromptTokens,
		"completionTokens", s.Usage.CompletionTokens,
		"totalTokens", s.Usage.TotalTokens,
	)
}
