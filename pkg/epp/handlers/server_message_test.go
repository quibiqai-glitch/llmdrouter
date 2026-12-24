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

package handlers

import (
	"errors"
	"testing"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"

	errcommon "github.com/llm-d/llm-d-router/pkg/common/error"
	"github.com/llm-d/llm-d-router/pkg/epp/engine"
	eppmetrics "github.com/llm-d/llm-d-router/pkg/epp/metrics"
)

func TestProcessMissingMessage(t *testing.T) {
	eppmetrics.Register()
	eppmetrics.Reset()
	t.Cleanup(eppmetrics.Reset)
	for _, tt := range []struct {
		name string
		req  *extProcPb.ProcessingRequest
	}{
		{"empty", &extProcPb.ProcessingRequest{}},
		{"nil_request", nil},
		{"nil_request_headers", &extProcPb.ProcessingRequest{Request: (*extProcPb.ProcessingRequest_RequestHeaders)(nil)}},
		{"nil_request_body", &extProcPb.ProcessingRequest{Request: (*extProcPb.ProcessingRequest_RequestBody)(nil)}},
		{"nil_request_trailers", &extProcPb.ProcessingRequest{Request: (*extProcPb.ProcessingRequest_RequestTrailers)(nil)}},
		{"nil_response_headers", &extProcPb.ProcessingRequest{Request: (*extProcPb.ProcessingRequest_ResponseHeaders)(nil)}},
		{"nil_response_body", &extProcPb.ProcessingRequest{Request: (*extProcPb.ProcessingRequest_ResponseBody)(nil)}},
		{"nil_response_trailers", &extProcPb.ProcessingRequest{Request: (*extProcPb.ProcessingRequest_ResponseTrailers)(nil)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := &replayProcessServer{ctx: t.Context(), reqs: []*extProcPb.ProcessingRequest{tt.req}}
			server := newTestStreamingServer(engine.Dependencies{Director: &mockDirector{}})
			// A protocol violation is answered, not returned as a stream
			// error: failure_mode_allow would fail it open.
			require.NoError(t, server.Process(srv))
			require.Len(t, srv.sentResponses, 1)
			imm := srv.sentResponses[0].GetImmediateResponse()
			require.NotNil(t, imm)
			require.Equal(t, int32(400), int32(imm.GetStatus().GetCode()))
			require.Zero(t, requestErrorCount(t, errcommon.Unknown))
		})
	}
}

func TestProcessOmittedFields(t *testing.T) {
	for _, tt := range []struct {
		name    string
		headers *extProcPb.HttpHeaders
	}{
		{"no_headers", nil},
		{"no_header_map", &extProcPb.HttpHeaders{}},
		{"nil_entry", &extProcPb.HttpHeaders{Headers: &corev3.HeaderMap{Headers: []*corev3.HeaderValue{nil}}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := &replayProcessServer{ctx: t.Context(), reqs: []*extProcPb.ProcessingRequest{
				{Request: &extProcPb.ProcessingRequest_RequestHeaders{RequestHeaders: tt.headers}},
				{Request: &extProcPb.ProcessingRequest_RequestBody{}},
				{Request: &extProcPb.ProcessingRequest_ResponseHeaders{ResponseHeaders: tt.headers}},
				{Request: &extProcPb.ProcessingRequest_ResponseBody{}},
			}}
			server := newTestStreamingServer(engine.Dependencies{Director: &mockDirector{}})
			require.NoError(t, server.Process(srv))
			require.Len(t, srv.sentResponses, 1)
			require.NotNil(t, srv.sentResponses[0].GetResponseHeaders())
		})
	}
}

func TestHandleNilHeaders(t *testing.T) {
	var reqIn inboundRequest
	reqIn.populate(nil)
	require.Nil(t, reqIn.headers)

	var respIn inboundResponse
	meta := respIn.populate(nil, logr.Discard())
	require.Empty(t, respIn.headers)
	require.Empty(t, meta.grpcStatus)
}

// The fail-open cause counter counts delivered answers only: a protocol
// answer that fails to send must not increment it.
func TestProcessMissingMessageCountsOnlyAfterSend(t *testing.T) {
	eppmetrics.Register()
	eppmetrics.Reset()
	t.Cleanup(eppmetrics.Reset)
	protocolCount := func() float64 {
		return counterSum(t, "llm_d_epp_extproc_failopen_cause_total", map[string]string{"cause": eppmetrics.ExtProcFailOpenCauseProtocol})
	}
	server := newTestStreamingServer(engine.Dependencies{Director: &mockDirector{}})

	srv := &replayProcessServer{ctx: t.Context(), reqs: []*extProcPb.ProcessingRequest{{}}}
	require.NoError(t, server.Process(srv))
	require.Equal(t, 1.0, protocolCount())

	failing := &replayProcessServer{ctx: t.Context(), reqs: []*extProcPb.ProcessingRequest{{}}, sendErr: errors.New("send failed")}
	require.Error(t, server.Process(failing))
	require.Equal(t, 1.0, protocolCount(), "failed send must not count as a delivered protocol answer")
}
