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

package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	reqcommon "github.com/llm-d/llm-d-router/pkg/common/request"
	"github.com/llm-d/llm-d-router/pkg/common/routing"
)

const (
	metricProxiedResponses = "llm_d_disagg_sidecar_proxied_responses_total"
	metricProxiedBytes     = "llm_d_disagg_sidecar_proxied_response_bytes_total"
	metricHostCreations    = "llm_d_disagg_sidecar_proxy_host_creations_total"
	metricHostEvictions    = "llm_d_disagg_sidecar_proxy_host_evictions_total"
)

func proxiedDelta(t *testing.T, route string, before [2]float64) [2]float64 {
	t.Helper()
	return [2]float64{
		counterValue(t, metricProxiedResponses, "route", route) - before[0],
		counterValue(t, metricProxiedBytes, "route", route) - before[1],
	}
}

func proxiedBefore(t *testing.T, route string) [2]float64 {
	t.Helper()
	return [2]float64{
		counterValue(t, metricProxiedResponses, "route", route),
		counterValue(t, metricProxiedBytes, "route", route),
	}
}

// The decoder catch-all bypasses the intercepted handler, so it must record
// its own proxied response; otherwise the denominator misses every
// non-inference response the shared buffer pool copies.
func TestProxiedMetricsCatchAll(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("hel"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		_, _ = w.Write([]byte("lo"))
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	s := NewProxy(Config{Port: "0", DecoderURL: upstreamURL})
	s.allowlistValidator = &AllowlistValidator{}

	catchAllBefore := proxiedBefore(t, "catch_all")
	interceptedBefore := proxiedBefore(t, "intercepted")
	recorder := httptest.NewRecorder()
	s.createRoutes().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if recorder.Code != http.StatusOK || recorder.Body.String() != "hello" {
		t.Fatalf("catch-all response = %d %q, want 200 hello", recorder.Code, recorder.Body.String())
	}
	if got := proxiedDelta(t, "catch_all", catchAllBefore); got != [2]float64{1, 5} {
		t.Fatalf("catch_all delta = %v, want [1 5]", got)
	}
	if got := proxiedDelta(t, "intercepted", interceptedBefore); got != [2]float64{0, 0} {
		t.Fatalf("intercepted delta = %v, want [0 0]", got)
	}
}

func TestProxiedMetricsIntercepted(t *testing.T) {
	decoder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer decoder.Close()
	decoderURL, err := url.Parse(decoder.URL)
	if err != nil {
		t.Fatal(err)
	}
	s := NewProxy(Config{Port: "0", DecoderURL: decoderURL})
	s.allowlistValidator = &AllowlistValidator{}
	s.handlePDConnector = func(w http.ResponseWriter, _ *http.Request, _ string, _ p2pRouting, _ reqcommon.APIType) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	}

	interceptedBefore := proxiedBefore(t, "intercepted")
	catchAllBefore := proxiedBefore(t, "catch_all")
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
	req.Header.Set(routing.PrefillEndpointHeader, "127.0.0.1:9000")
	recorder := httptest.NewRecorder()
	s.createRoutes().ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("intercepted response = %d, want 200", recorder.Code)
	}
	if got := proxiedDelta(t, "intercepted", interceptedBefore); got != [2]float64{1, 11} {
		t.Fatalf("intercepted delta = %v, want [1 11]", got)
	}
	if got := proxiedDelta(t, "catch_all", catchAllBefore); got != [2]float64{0, 0} {
		t.Fatalf("catch_all delta = %v, want [0 0]", got)
	}
}

// Host creations count cache misses only, and filling the prefiller cache
// past its capacity evicts exactly the overflow.
func TestProxyHostMetrics(t *testing.T) {
	s := NewProxy(Config{Port: "0"})
	creationsBefore := counterValue(t, metricHostCreations, "role", "prefiller")
	evictionsBefore := counterValue(t, metricHostEvictions, "role", "prefiller")

	for i := range 1025 {
		if _, err := s.prefillerProxyHandler(fmt.Sprintf("10.0.0.%d:8000", i)); err != nil {
			t.Fatal(err)
		}
	}
	// A cached host creates nothing.
	if _, err := s.prefillerProxyHandler("10.0.0.1024:8000"); err != nil {
		t.Fatal(err)
	}
	if got := counterValue(t, metricHostCreations, "role", "prefiller") - creationsBefore; got != 1025 {
		t.Fatalf("prefiller creations delta = %v, want 1025", got)
	}
	if got := counterValue(t, metricHostEvictions, "role", "prefiller") - evictionsBefore; got != 1 {
		t.Fatalf("prefiller evictions delta = %v, want 1", got)
	}
	if got := s.prefillerProxies.Len(); got != 1024 {
		t.Fatalf("prefiller cache len = %d, want 1024", got)
	}
}
