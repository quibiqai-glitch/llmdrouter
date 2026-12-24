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

// Command envoy-wire is a test harness: an ext_proc server that answers
// request headers according to the x-wire-mode header, plus a counting
// backend. It lets CI prove, through a real Envoy with
// failure_mode_allow, that a reachable processor error is answered
// directly (backend never hit) while a stream error fails open.
package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/llm-d/llm-d-router/pkg/common/envoy"
	errcommon "github.com/llm-d/llm-d-router/pkg/common/error"
	reqcommon "github.com/llm-d/llm-d-router/pkg/common/request"
)

type processor struct {
	extProcPb.UnimplementedExternalProcessorServer
}

func (processor) Process(stream extProcPb.ExternalProcessor_ProcessServer) error {
	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		headers := req.GetRequestHeaders()
		if headers == nil {
			continue
		}
		mode := ""
		for _, h := range headers.GetHeaders().GetHeaders() {
			if h.GetKey() == "x-wire-mode" {
				mode = string(h.GetRawValue())
				if mode == "" {
					mode = h.GetValue()
				}
			}
		}
		switch mode {
		case "stream-error":
			// Control arm: a stream error is what failure_mode_allow
			// fails open on, so the backend must be hit.
			return status.Error(codes.Internal, "wire harness stream error")
		case "rate-limit":
			resp, err := envoy.BuildErrResponse(
				errcommon.Error{Code: errcommon.ResourceExhausted, Msg: "wire harness"},
				reqcommon.APITypeChatCompletions, "wire-1")
			if err != nil {
				return err
			}
			if err := stream.Send(resp); err != nil {
				return err
			}
		default: // "error": unmapped plain error from a reachable processor.
			resp, err := envoy.BuildErrResponse(
				errors.New("wire harness unmapped failure"),
				reqcommon.APITypeChatCompletions, "wire-1")
			if err != nil {
				return err
			}
			if err := stream.Send(resp); err != nil {
				return err
			}
		}
	}
}

func main() {
	extProcAddr, backendAddr := "127.0.0.1:18081", "127.0.0.1:18080"
	if len(os.Args) > 2 {
		extProcAddr, backendAddr = os.Args[1], os.Args[2]
	}

	var hits atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/hits", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "%d", hits.Load())
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "backend")
	})
	backend := &http.Server{Addr: backendAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { log.Fatal(backend.ListenAndServe()) }()

	lis, err := net.Listen("tcp", extProcAddr)
	if err != nil {
		log.Fatal(err)
	}
	srv := grpc.NewServer()
	extProcPb.RegisterExternalProcessorServer(srv, processor{})
	// Do not log the CLI-supplied addresses: they are untrusted input
	// (gosec G706 log injection). The wire harness knows its own ports.
	log.Print("ext_proc and backend listening")
	log.Fatal(srv.Serve(lis))
}
