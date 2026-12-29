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

package profiling

import (
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
)

func TestPprofHandlersKeepsMutexProfileFraction(t *testing.T) {
	previous := runtime.SetMutexProfileFraction(5)
	t.Cleanup(func() { runtime.SetMutexProfileFraction(previous) })

	if _, ok := PprofHandlers()["/debug/pprof/mutex"]; !ok {
		t.Error("PprofHandlers() does not serve /debug/pprof/mutex")
	}
	if got := runtime.SetMutexProfileFraction(-1); got != 5 {
		t.Errorf("mutex profile fraction after PprofHandlers() = %d, want 5", got)
	}
}

func TestPprofHandlersServesGoroutineLeak(t *testing.T) {
	previousMutex := runtime.SetMutexProfileFraction(0)
	t.Cleanup(func() { runtime.SetMutexProfileFraction(previousMutex) })

	handlers := PprofHandlers()
	wantPaths := []string{
		"/debug/pprof/",
		"/debug/pprof/cmdline",
		"/debug/pprof/profile",
		"/debug/pprof/symbol",
		"/debug/pprof/trace",
		"/debug/pprof/heap",
		"/debug/pprof/goroutine",
		"/debug/pprof/goroutineleak",
		"/debug/pprof/allocs",
		"/debug/pprof/threadcreate",
		"/debug/pprof/block",
		"/debug/pprof/mutex",
	}
	if len(handlers) != len(wantPaths) {
		t.Errorf("PprofHandlers() serves %d paths, want %d: %v", len(handlers), len(wantPaths), handlers)
	}
	for _, path := range wantPaths {
		if handlers[path] == nil {
			t.Errorf("PprofHandlers() does not serve %s", path)
		}
	}

	handler, ok := handlers["/debug/pprof/goroutineleak"]
	if !ok {
		t.Fatal("PprofHandlers() does not serve /debug/pprof/goroutineleak")
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/debug/pprof/goroutineleak?debug=1", nil)
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("goroutineleak status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "goroutineleak profile: total") {
		t.Errorf("goroutineleak body missing profile header: %q", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/debug/pprof/goroutineleak?debug=0", nil)
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() == 0 || strings.Contains(rec.Body.String(), "goroutineleak profile: total") {
		t.Errorf("goroutineleak debug=0 = status %d, %d bytes; want 200 with a non-empty binary profile", rec.Code, rec.Body.Len())
	}
	if got := runtime.SetMutexProfileFraction(-1); got != 0 {
		t.Errorf("mutex profile fraction = %d, want 0 (handler must not enable sampling)", got)
	}
}

var pprofHandlersSink map[string]http.Handler

// BenchmarkPprofHandlers measures handler-map construction, the only work
// adding an endpoint adds at startup; serving a profile is on demand.
func BenchmarkPprofHandlers(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		pprofHandlersSink = PprofHandlers()
	}
}
