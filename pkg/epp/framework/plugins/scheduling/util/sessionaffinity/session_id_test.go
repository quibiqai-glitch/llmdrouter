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

package sessionaffinity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	k8stypes "k8s.io/apimachinery/pkg/types"

	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/interface/plugin"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/interface/scheduling"
	"github.com/llm-d/llm-d-router/test/utils"
)

// testPluginKey is the owning-plugin identity a test SessionIDHeader is built
// with; any stable string works since it only keys per-instance state.
const testPluginKey = plugin.StateKey("session-affinity-test")

// testOptions overrides the defaults a test SessionIDHeader is built with.
type testOptions struct {
	profileName        string
	evictionTTLSeconds float64
}

func newTestSessionIDHeader(t *testing.T, overrides func(*testOptions)) *SessionIDHeader {
	t.Helper()
	opts := testOptions{evictionTTLSeconds: 300}
	if overrides != nil {
		overrides(&opts)
	}
	config := SessionIDConfig{
		Sources:              []SessionIDSource{{Header: DefaultHeader}},
		EvictionTTLSeconds:   opts.evictionTTLSeconds,
		EvictionSweepSeconds: 10,
	}
	s, err := NewSessionIDHeader(
		config, opts.profileName, testPluginKey,
		utils.NewTestHandle(utils.NewTestContext(t)),
	)
	if err != nil {
		t.Fatalf("NewSessionIDHeader: %v", err)
	}
	return s
}

// newTestEndpoint returns an endpoint whose pod key (NamespacedName.String())
// is "/"+name, since these test pods have no namespace set.
func newTestEndpoint(name string) scheduling.Endpoint {
	return scheduling.NewEndpoint(
		&fwkdl.EndpointMetadata{ID: k8stypes.NamespacedName{Name: name}},
		&fwkdl.Metrics{},
		nil,
	)
}

func podKey(name string) string {
	return k8stypes.NamespacedName{Name: name}.String()
}

func requestWithSession(sessionID string) *scheduling.InferenceRequest {
	return &scheduling.InferenceRequest{
		RequestID: "req-" + sessionID,
		Headers:   map[string]string{DefaultHeader: sessionID},
	}
}

func schedulingResultFor(endpoint scheduling.Endpoint) *scheduling.SchedulingResult {
	return &scheduling.SchedulingResult{
		PrimaryProfileName: "default",
		ProfileResults: map[string]*scheduling.ProfileRunResult{
			"default": {TargetEndpoints: []scheduling.Endpoint{endpoint}},
		},
	}
}

func TestSessionIDHeader_Choose_BoundSessionPresent(t *testing.T) {
	s := newTestSessionIDHeader(t, nil)
	endpointA := newTestEndpoint("pod-a")
	endpointB := newTestEndpoint("pod-b")
	endpoints := []scheduling.Endpoint{endpointA, endpointB}

	req := requestWithSession("s1")
	s.PreRequest(context.Background(), req, schedulingResultFor(endpointB))

	got, ok := s.Choose(context.Background(), requestWithSession("s1"), endpoints)
	if !ok || got != endpointB {
		t.Errorf("Choose = (%v, %v), want (pod-b, true)", got.GetMetadata().ID.Name, ok)
	}
}

func TestSessionIDHeader_Choose_UnboundAbstains(t *testing.T) {
	s := newTestSessionIDHeader(t, nil)
	endpointA := newTestEndpoint("pod-a")
	endpointB := newTestEndpoint("pod-b")
	endpoints := []scheduling.Endpoint{endpointA, endpointB}

	// A prior session is bound: an unbound session still expresses no
	// preference. The plugin does not place it; the consumer decides.
	s.PreRequest(context.Background(), requestWithSession("s1"), schedulingResultFor(endpointA))

	if got, ok := s.Choose(context.Background(), requestWithSession("s2"), endpoints); ok || got != nil {
		t.Errorf("Choose for unbound session = (%v, %v), want (nil, false)", got, ok)
	}
}

func TestSessionIDHeader_Choose_NoEndpoints(t *testing.T) {
	s := newTestSessionIDHeader(t, nil)
	if got, ok := s.Choose(context.Background(), requestWithSession("s1"), []scheduling.Endpoint{}); ok || got != nil {
		t.Errorf("Choose with no endpoints = (%v, %v), want (nil, false)", got, ok)
	}
}

func TestSessionIDHeader_Choose_NoSessionAbstains(t *testing.T) {
	s := newTestSessionIDHeader(t, nil)
	endpointA := newTestEndpoint("pod-a")
	endpointB := newTestEndpoint("pod-b")
	endpoints := []scheduling.Endpoint{endpointA, endpointB}

	// A prior session is bound; the no-session request must still get no
	// preference. No session means abstain.
	s.PreRequest(context.Background(), requestWithSession("s1"), schedulingResultFor(endpointA))

	noSession := &scheduling.InferenceRequest{RequestID: "req-no-session"}
	if got, ok := s.Choose(context.Background(), noSession, endpoints); ok || got != nil {
		t.Errorf("Choose with no session = (%v, %v), want (nil, false)", got, ok)
	}
}

func TestSessionIDHeader_PreRequest_FirstBind(t *testing.T) {
	s := newTestSessionIDHeader(t, nil)
	endpointA := newTestEndpoint("pod-a")

	s.PreRequest(context.Background(), requestWithSession("s1"), schedulingResultFor(endpointA))

	if got, want := s.boundPod("s1"), podKey("pod-a"); got != want {
		t.Errorf("boundPod(s1) = %q, want %q", got, want)
	}
}

func TestSessionIDHeader_PreRequest_MigratesOnGenuineAbsence(t *testing.T) {
	s := newTestSessionIDHeader(t, nil)
	endpointA := newTestEndpoint("pod-a")
	endpointB := newTestEndpoint("pod-b")

	// Bind s1 to pod-a.
	s.PreRequest(context.Background(), requestWithSession("s1"), schedulingResultFor(endpointA))

	// Choose with only pod-b as a candidate records pod-a as genuinely absent.
	req := requestWithSession("s1")
	s.Choose(context.Background(), req, []scheduling.Endpoint{endpointB})

	// PreRequest for the same request now sees the picker chose pod-b.
	s.PreRequest(context.Background(), req, schedulingResultFor(endpointB))

	if got, want := s.boundPod("s1"), podKey("pod-b"); got != want {
		t.Errorf("boundPod(s1) = %q, want %q after migration", got, want)
	}
}

func TestSessionIDHeader_PreRequest_HoldsPinWhenPresentButOutvoted(t *testing.T) {
	s := newTestSessionIDHeader(t, nil)
	endpointA := newTestEndpoint("pod-a")
	endpointB := newTestEndpoint("pod-b")

	// Bind s1 to pod-a.
	s.PreRequest(context.Background(), requestWithSession("s1"), schedulingResultFor(endpointA))

	// Choose with pod-a present as a candidate (not absent).
	req := requestWithSession("s1")
	s.Choose(context.Background(), req, []scheduling.Endpoint{endpointA, endpointB})

	// The picker chooses pod-b anyway (another scorer outvoted affinity).
	s.PreRequest(context.Background(), req, schedulingResultFor(endpointB))

	if got, want := s.boundPod("s1"), podKey("pod-a"); got != want {
		t.Errorf("boundPod(s1) = %q, want %q (pin should hold)", got, want)
	}
}

func TestSessionIDHeader_PreRequest_StaleAbsenceDoesNotMoveMigratedBinding(t *testing.T) {
	s := newTestSessionIDHeader(t, nil)
	endpointA := newTestEndpoint("pod-a")
	endpointB := newTestEndpoint("pod-b")
	endpointC := newTestEndpoint("pod-c")

	// Bind s1 to pod-a.
	s.PreRequest(context.Background(), requestWithSession("s1"), schedulingResultFor(endpointA))

	// Two concurrent requests of s1 both run Choose while pod-a is absent.
	req1 := requestWithSession("s1")
	req2 := &scheduling.InferenceRequest{RequestID: "req-s1-2", Headers: req1.Headers}
	s.Choose(context.Background(), req1, []scheduling.Endpoint{endpointB, endpointC})
	s.Choose(context.Background(), req2, []scheduling.Endpoint{endpointB, endpointC})

	// req1 migrates the session to pod-c. req2's absence record is about pod-a,
	// so it must not move the binding off pod-c.
	s.PreRequest(context.Background(), req1, schedulingResultFor(endpointC))
	s.PreRequest(context.Background(), req2, schedulingResultFor(endpointB))

	if got, want := s.boundPod("s1"), podKey("pod-c"); got != want {
		t.Errorf("boundPod(s1) = %q, want %q (binding should stay where it migrated)", got, want)
	}
}

func TestSessionIDHeader_PreRequest_FirstBindRaceKeepsSingleBinding(t *testing.T) {
	// Two concurrent requests for the same never-before-seen session ID, each
	// picking a DIFFERENT pod. Neither had Choose() write a presence record
	// (Choose only writes one when a binding already existed), so the request
	// that loses the LoadOrStore sees existing.podName != podName with no
	// record to consult. It must not read that absent record as "bound pod
	// gone" and migrate: the first bind stands. Repeated so either goroutine
	// can win.
	for i := 0; i < 200; i++ {
		s := newTestSessionIDHeader(t, nil)
		endpointA := newTestEndpoint("pod-a")
		endpointB := newTestEndpoint("pod-b")

		req1 := requestWithSession("new-session")
		req2 := &scheduling.InferenceRequest{RequestID: "req-new-session-2", Headers: req1.Headers}

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			s.PreRequest(context.Background(), req1, schedulingResultFor(endpointA))
		}()
		go func() {
			defer wg.Done()
			<-start
			s.PreRequest(context.Background(), req2, schedulingResultFor(endpointB))
		}()
		close(start)
		wg.Wait()

		got := s.boundPod("new-session")
		if got != podKey("pod-a") && got != podKey("pod-b") {
			t.Fatalf("iteration %d: boundPod = %q, want the pod of whichever request won the first bind", i, got)
		}
	}

	// Same race with the ordering pinned, so the outcome is checkable: pod-a
	// binds first, then a second request for the same session picks pod-b with
	// no presence record of its own. The pin must hold on pod-a.
	s := newTestSessionIDHeader(t, nil)
	endpointA := newTestEndpoint("pod-a")
	endpointB := newTestEndpoint("pod-b")

	req1 := requestWithSession("pinned-session")
	req2 := &scheduling.InferenceRequest{RequestID: "req-pinned-session-2", Headers: req1.Headers}

	s.PreRequest(context.Background(), req1, schedulingResultFor(endpointA))
	s.PreRequest(context.Background(), req2, schedulingResultFor(endpointB))

	if got, want := s.boundPod("pinned-session"), podKey("pod-a"); got != want {
		t.Errorf("boundPod = %q, want %q: a missing presence record must not force a migration", got, want)
	}
}

func TestSessionIDHeader_ProfileName_BindsProfilePod(t *testing.T) {
	s := newTestSessionIDHeader(t, func(o *testOptions) {
		o.profileName = "prefill"
	})
	prefillPod := newTestEndpoint("prefill-pod")

	schedResult := &scheduling.SchedulingResult{
		PrimaryProfileName: "decode",
		ProfileResults: map[string]*scheduling.ProfileRunResult{
			"prefill": {TargetEndpoints: []scheduling.Endpoint{prefillPod}},
		},
	}

	s.PreRequest(context.Background(), requestWithSession("s1"), schedResult)

	if got, want := s.boundPod("s1"), podKey("prefill-pod"); got != want {
		t.Errorf("boundPod(s1) = %q, want %q", got, want)
	}
}

func TestSessionIDHeader_ProfileName_DecodeOnlyDoesNotBind(t *testing.T) {
	s := newTestSessionIDHeader(t, func(o *testOptions) {
		o.profileName = "prefill"
	})

	// Decode-only request: no "prefill" entry in ProfileResults.
	schedResult := &scheduling.SchedulingResult{
		PrimaryProfileName: "decode",
		ProfileResults:     map[string]*scheduling.ProfileRunResult{},
	}

	s.PreRequest(context.Background(), requestWithSession("s1"), schedResult)

	if got := s.boundPod("s1"); got != "" {
		t.Errorf("boundPod(s1) = %q, want unbound", got)
	}
}

func TestSessionIDHeader_Expired(t *testing.T) {
	s := newTestSessionIDHeader(t, func(o *testOptions) {
		o.evictionTTLSeconds = 60
	})
	now := time.Now()

	if s.expired(now, now) {
		t.Error("a binding just seen should not be expired")
	}
	if !s.expired(now.Add(-2*time.Minute), now) {
		t.Error("a binding unused past the TTL should be expired")
	}
}

func TestSessionIDHeader_RunEvictionDropsExpiredBinding(t *testing.T) {
	s := newTestSessionIDHeader(t, nil)
	s.ttl = 10 * time.Millisecond

	s.bindings.Store("s1", binding{podName: podKey("pod-a"), lastSeen: time.Now().Add(-time.Hour)})

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		s.runEviction(ctx, 5*time.Millisecond)
		close(done)
	}()

	deadline := time.After(150 * time.Millisecond)
	for s.boundPod("s1") != "" {
		select {
		case <-deadline:
			t.Fatalf("binding was not evicted within the deadline (boundPod=%q)", s.boundPod("s1"))
		case <-time.After(5 * time.Millisecond):
		}
	}

	cancel()
	<-done
}

func TestSessionIDHeader_RunEvictionSparesRefreshedBinding(t *testing.T) {
	s := newTestSessionIDHeader(t, nil)
	// TTL comfortably longer than this test's sleeps, so the refreshed binding
	// stays genuinely unexpired for the rest of the run and only the stale
	// snapshot could ever be a candidate for eviction.
	s.ttl = 10 * time.Second

	// A binding old enough that the sweeper will select it for eviction.
	stale := binding{podName: podKey("pod-a"), lastSeen: time.Now().Add(-time.Hour)}
	s.bindings.Store("s1", stale)

	// Hold the lock so the sweeper blocks after it has already snapshotted the
	// stale value in Range but before it acts on it, then refresh the binding
	// underneath it. This is the interleaving the CompareAndDelete guard exists
	// for: on release the sweeper's compare must fail against the new value.
	s.mu.Lock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		s.runEviction(ctx, time.Millisecond)
		close(done)
	}()

	// Give the sweeper time to reach the blocked critical section.
	time.Sleep(30 * time.Millisecond)

	// The concurrent legitimate refresh, as PreRequest's CompareAndSwap path
	// would perform it.
	refreshed := binding{podName: podKey("pod-a"), lastSeen: time.Now()}
	if !s.bindings.CompareAndSwap("s1", stale, refreshed) {
		s.mu.Unlock()
		cancel()
		<-done
		t.Fatal("refresh CompareAndSwap failed: binding was already evicted")
	}

	s.mu.Unlock()

	// The refresh won, so the binding must survive the sweep that was in flight.
	time.Sleep(30 * time.Millisecond)

	cancel()
	<-done

	if got, want := s.boundPod("s1"), podKey("pod-a"); got != want {
		t.Errorf("boundPod(s1) = %q, want %q: a refreshed binding must not be evicted", got, want)
	}
}

// With the default TTL of 300s and sweep of 10s, pastTTL expires any binding
// that is not in use and withinTTL expires none.
const (
	withinTTL = 290 * time.Second
	pastTTL   = 320 * time.Second
)

// startRequest runs PreRequest for a request of session s1 routed to pod and
// returns the function that ends its stream.
func startRequest(t *testing.T, s *SessionIDHeader, pod string) (end func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	s.PreRequest(ctx, requestWithSession("s1"), schedulingResultFor(newTestEndpoint(pod)))
	return func() {
		cancel()
		synctest.Wait()
	}
}

func TestSessionIDHeader_RunningRequestHoldsBinding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestSessionIDHeader(t, nil)
		end := startRequest(t, s, "pod-a")

		time.Sleep(pastTTL)
		if got, want := s.boundPod("s1"), podKey("pod-a"); got != want {
			t.Errorf("boundPod while the request runs = %q, want %q", got, want)
		}

		end()
		time.Sleep(withinTTL)
		if got, want := s.boundPod("s1"), podKey("pod-a"); got != want {
			t.Errorf("boundPod within the TTL from the end of the request = %q, want %q", got, want)
		}

		time.Sleep(pastTTL - withinTTL)
		if got := s.boundPod("s1"); got != "" {
			t.Errorf("boundPod past the TTL from the end of the request = %q, want unbound", got)
		}
	})
}

func TestSessionIDHeader_LastRunningRequestReleasesBinding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestSessionIDHeader(t, nil)
		endLong := startRequest(t, s, "pod-a")
		endShort := startRequest(t, s, "pod-a")

		endShort()
		time.Sleep(pastTTL)
		if got, want := s.boundPod("s1"), podKey("pod-a"); got != want {
			t.Errorf("boundPod with one request running = %q, want %q", got, want)
		}

		endLong()
		time.Sleep(pastTTL)
		if got := s.boundPod("s1"); got != "" {
			t.Errorf("boundPod with no request running = %q, want unbound", got)
		}
		if len(s.running) != 0 {
			t.Errorf("running = %v, want empty", s.running)
		}
	})
}

// A request still running on the pod the session left neither holds nor
// refreshes the binding to the pod the session migrated to.
func TestSessionIDHeader_RequestOnPreviousPodDoesNotHoldBinding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestSessionIDHeader(t, nil)
		startRequest(t, s, "pod-a")
		endEarlier := startRequest(t, s, "pod-a")
		s.Choose(t.Context(), requestWithSession("s1"), []scheduling.Endpoint{newTestEndpoint("pod-b")})
		endOnB := startRequest(t, s, "pod-b")
		if got, want := s.boundPod("s1"), podKey("pod-b"); got != want {
			t.Fatalf("boundPod after migration = %q, want %q", got, want)
		}

		endOnB()
		time.Sleep(withinTTL)
		endEarlier()
		time.Sleep(pastTTL - withinTTL)
		if got := s.boundPod("s1"); got != "" {
			t.Errorf("boundPod past the TTL = %q, want unbound", got)
		}
	})
}

// A request that ran on another pod than the one its session was bound to does
// not bind the session when it ends after the binding expired.
func TestSessionIDHeader_RequestEndDoesNotBind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestSessionIDHeader(t, nil)
		endOnA := startRequest(t, s, "pod-a")
		endOutvoted := startRequest(t, s, "pod-b")
		endOnA()
		time.Sleep(pastTTL)

		endOutvoted()
		if got := s.boundPod("s1"); got != "" {
			t.Errorf("boundPod = %q, want unbound", got)
		}
	})
}

// A context that is never done gives no request end, so the request does not
// hold its binding.
func TestSessionIDHeader_UncancellableContextDoesNotHoldBinding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestSessionIDHeader(t, nil)
		s.PreRequest(context.Background(), requestWithSession("s1"), schedulingResultFor(newTestEndpoint("pod-a")))

		time.Sleep(pastTTL)
		if got := s.boundPod("s1"); got != "" {
			t.Errorf("boundPod = %q, want unbound", got)
		}
	})
}

// NewSessionIDHeader rejects an eviction schedule that does not convert to
// positive durations, since the sweep ticker panics on a zero interval.
func TestNewSessionIDHeader_RejectsUnrepresentableSchedule(t *testing.T) {
	for _, tt := range []struct {
		config  SessionIDConfig
		wantErr string
	}{
		{SessionIDConfig{EvictionTTLSeconds: 300}, "evictionSweepSeconds must be > 0, got 0"},
		{SessionIDConfig{EvictionTTLSeconds: 1e-10, EvictionSweepSeconds: 10}, "evictionTtlSeconds 1e-10 is too small to represent as a duration"},
		{SessionIDConfig{EvictionTTLSeconds: 300, EvictionSweepSeconds: 1e300}, "evictionSweepSeconds 1e+300 exceeds the representable duration"},
	} {
		_, err := NewSessionIDHeader(tt.config, "", testPluginKey, utils.NewTestHandle(utils.NewTestContext(t)))
		if err == nil || err.Error() != tt.wantErr {
			t.Errorf("NewSessionIDHeader(%+v) error = %v, want %q", tt.config, err, tt.wantErr)
		}
	}
}

// Choose records, per request, whether the bound pod was a candidate; PreRequest
// is its only reader and must release it, or it stays until the janitor reaps it.
func TestSessionIDHeader_PreRequest_ReleasesPresenceRecord(t *testing.T) {
	endpointA := newTestEndpoint("pod-a")
	endpointB := newTestEndpoint("pod-b")

	tests := []struct {
		name       string
		candidates []scheduling.Endpoint
		result     *scheduling.SchedulingResult
		// dropHeader removes the session header between Choose and PreRequest,
		// as an earlier PreRequest plugin that rewrites request headers can.
		dropHeader bool
		wantPod    string
	}{
		{
			name:       "bound pod present and picked",
			candidates: []scheduling.Endpoint{endpointA, endpointB},
			result:     schedulingResultFor(endpointA),
			wantPod:    podKey("pod-a"),
		},
		{
			name:       "bound pod absent, session migrates",
			candidates: []scheduling.Endpoint{endpointB},
			result:     schedulingResultFor(endpointB),
			wantPod:    podKey("pod-b"),
		},
		{
			name:       "profile not scheduled",
			candidates: []scheduling.Endpoint{endpointA, endpointB},
			result:     nil,
			wantPod:    podKey("pod-a"),
		},
		{
			name:       "session header removed before PreRequest",
			candidates: []scheduling.Endpoint{endpointA, endpointB},
			result:     schedulingResultFor(endpointA),
			dropHeader: true,
			wantPod:    podKey("pod-a"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestSessionIDHeader(t, nil)
			s.PreRequest(context.Background(), requestWithSession("s1"), schedulingResultFor(endpointA))

			req := requestWithSession("s1")
			s.Choose(context.Background(), req, tt.candidates)
			if _, err := plugin.ReadPluginStateKey[*boundPodPresence](s.pluginState, req.RequestID, testPluginKey); err != nil {
				t.Fatalf("Choose did not record the bound pod's presence: %v", err)
			}
			if tt.dropHeader {
				delete(req.Headers, DefaultHeader)
			}

			s.PreRequest(context.Background(), req, tt.result)

			if got := s.boundPod("s1"); got != tt.wantPod {
				t.Errorf("boundPod(s1) = %q, want %q", got, tt.wantPod)
			}
			if _, err := plugin.ReadPluginStateKey[*boundPodPresence](s.pluginState, req.RequestID, testPluginKey); !errors.Is(err, plugin.ErrNotFound) {
				t.Errorf("presence record after PreRequest: err = %v, want %v", err, plugin.ErrNotFound)
			}
			if _, ok := s.pluginState.LastAccessTime(req.RequestID); ok {
				t.Errorf("request %q still has an entry in the PluginState after PreRequest", req.RequestID)
			}
		})
	}
}

func TestSessionIDHeader_ResponseHeader_IsNoOp(t *testing.T) {
	s := newTestSessionIDHeader(t, nil)
	s.ResponseHeader(context.Background(), nil, nil, nil)
}

// headerWithSources builds a SessionIDHeader configured with the given sources,
// for exercising resolveSessionID in isolation.
func headerWithSources(t *testing.T, sources ...SessionIDSource) *SessionIDHeader {
	t.Helper()
	s, err := NewSessionIDHeader(
		SessionIDConfig{Sources: sources, EvictionTTLSeconds: 300, EvictionSweepSeconds: 10},
		"", testPluginKey, utils.NewTestHandle(utils.NewTestContext(t)),
	)
	if err != nil {
		t.Fatalf("NewSessionIDHeader: %v", err)
	}
	return s
}

// namedSessionID mimics a producer publishing its identifier under a named
// string type (e.g. session.SessionID) rather than a plain string.
type namedSessionID string

func TestResolveSessionID(t *testing.T) {
	const attr = "agent-identity"
	attrKey := plugin.NewDataKey(attr, "")

	withHeader := func(name, value string) *scheduling.InferenceRequest {
		return &scheduling.InferenceRequest{Headers: map[string]string{name: value}}
	}
	withAttr := func(value string) *scheduling.InferenceRequest {
		req := &scheduling.InferenceRequest{Headers: map[string]string{}}
		req.PutAttribute(attrKey, value)
		return req
	}
	// withAttrValue stores an arbitrary value under the attribute key, to cover
	// producers that publish a named string type or a non-string value.
	withAttrValue := func(value any) *scheduling.InferenceRequest {
		req := &scheduling.InferenceRequest{Headers: map[string]string{}}
		req.PutAttribute(attrKey, value)
		return req
	}

	tests := []struct {
		name    string
		sources []SessionIDSource
		request *scheduling.InferenceRequest
		want    string
	}{
		{
			name:    "header source resolves",
			sources: []SessionIDSource{{Header: "x-session-id"}},
			request: withHeader("x-session-id", "sess-1"),
			want:    "sess-1",
		},
		{
			name:    "attribute source resolves",
			sources: []SessionIDSource{{Attribute: attr}},
			request: withAttr("agent-42"),
			want:    "agent-42",
		},
		{
			name:    "attribute stored as a named string type resolves",
			sources: []SessionIDSource{{Attribute: attr}},
			request: withAttrValue(namedSessionID("agent-99")),
			want:    "agent-99",
		},
		{
			name:    "attribute stored as a non-string value is skipped",
			sources: []SessionIDSource{{Attribute: attr}},
			request: withAttrValue(42),
			want:    "",
		},
		{
			name:    "header wins over attribute in priority order",
			sources: []SessionIDSource{{Header: "x-session-id"}, {Attribute: attr}},
			request: func() *scheduling.InferenceRequest {
				req := withHeader("x-session-id", "from-header")
				req.PutAttribute(attrKey, "from-attr")
				return req
			}(),
			want: "from-header",
		},
		{
			name:    "falls through to attribute when header empty",
			sources: []SessionIDSource{{Header: "x-session-id"}, {Attribute: attr}},
			request: withAttr("from-attr"),
			want:    "from-attr",
		},
		{
			name:    "none match yields empty",
			sources: []SessionIDSource{{Header: "x-session-id"}, {Attribute: attr}},
			request: &scheduling.InferenceRequest{Headers: map[string]string{}},
			want:    "",
		},
		{
			name:    "whitespace-only value is treated as empty",
			sources: []SessionIDSource{{Header: "x-session-id"}},
			request: withHeader("x-session-id", "   "),
			want:    "",
		},
		{
			name:    "nil request yields empty",
			sources: []SessionIDSource{{Header: "x-session-id"}},
			request: nil,
			want:    "",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := headerWithSources(t, test.sources...)
			if got := s.resolveSessionID(context.Background(), test.request); got != test.want {
				t.Errorf("resolveSessionID = %q, want %q", got, test.want)
			}
		})
	}
}

func TestSessionIDConfig_ApplyDefaults(t *testing.T) {
	t.Run("empty config gets default source and eviction schedule", func(t *testing.T) {
		c := SessionIDConfig{}
		c.ApplyDefaults()
		if len(c.Sources) != 1 || c.Sources[0].Header != DefaultSessionIDHeader {
			t.Errorf("Sources = %+v, want single %q header source", c.Sources, DefaultSessionIDHeader)
		}
		if c.EvictionTTLSeconds != defaultEvictionTTLSeconds || c.EvictionSweepSeconds != defaultEvictionSweepSeconds {
			t.Errorf("eviction = (%v, %v), want (%v, %v)", c.EvictionTTLSeconds, c.EvictionSweepSeconds, defaultEvictionTTLSeconds, defaultEvictionSweepSeconds)
		}
	})

	t.Run("configured sources are left untouched", func(t *testing.T) {
		c := SessionIDConfig{Sources: []SessionIDSource{{Attribute: "agent-identity"}}}
		c.ApplyDefaults()
		if len(c.Sources) != 1 || c.Sources[0].Attribute != "agent-identity" {
			t.Errorf("Sources = %+v, want the configured attribute source unchanged", c.Sources)
		}
	})
}

func TestSessionIDConfig_Validate(t *testing.T) {
	tests := []struct {
		name        string
		config      SessionIDConfig
		expectErr   bool
		errContains string
	}{
		{
			name: "single header source is valid",
			config: SessionIDConfig{
				Sources:              []SessionIDSource{{Header: DefaultSessionIDHeader}},
				EvictionTTLSeconds:   300,
				EvictionSweepSeconds: 10,
			},
		},
		{
			name: "source with both header and attribute rejected",
			config: SessionIDConfig{
				Sources:              []SessionIDSource{{Header: "h", Attribute: "a"}},
				EvictionTTLSeconds:   300,
				EvictionSweepSeconds: 10,
			},
			expectErr: true,
		},
		{
			name: "source with neither header nor attribute rejected",
			config: SessionIDConfig{
				Sources:              []SessionIDSource{{}},
				EvictionTTLSeconds:   300,
				EvictionSweepSeconds: 10,
			},
			expectErr: true,
		},
		{
			name: "zero ttl rejected",
			config: SessionIDConfig{
				Sources:              []SessionIDSource{{Header: "x-session-id"}},
				EvictionTTLSeconds:   0,
				EvictionSweepSeconds: 10,
			},
			expectErr: true,
		},
		{
			name: "negative sweep rejected",
			config: SessionIDConfig{
				Sources:              []SessionIDSource{{Header: "x-session-id"}},
				EvictionTTLSeconds:   300,
				EvictionSweepSeconds: -1,
			},
			expectErr: true,
		},
		{
			name: "sweep shorter than 1ns rejected",
			config: SessionIDConfig{
				Sources:              []SessionIDSource{{Header: "x-session-id"}},
				EvictionTTLSeconds:   300,
				EvictionSweepSeconds: 1e-10,
			},
			expectErr:   true,
			errContains: "evictionSweepSeconds 1e-10 is too small to represent as a duration",
		},
		{
			name: "ttl shorter than 1ns rejected",
			config: SessionIDConfig{
				Sources:              []SessionIDSource{{Header: "x-session-id"}},
				EvictionTTLSeconds:   1e-10,
				EvictionSweepSeconds: 10,
			},
			expectErr:   true,
			errContains: "evictionTtlSeconds 1e-10 is too small to represent as a duration",
		},
		{
			name: "sweep beyond the duration range rejected",
			config: SessionIDConfig{
				Sources:              []SessionIDSource{{Header: "x-session-id"}},
				EvictionTTLSeconds:   300,
				EvictionSweepSeconds: 1e10,
			},
			expectErr:   true,
			errContains: "evictionSweepSeconds 1e+10 exceeds the representable duration",
		},
		{
			name: "sweep at the duration range bound rejected",
			config: SessionIDConfig{
				Sources:              []SessionIDSource{{Header: "x-session-id"}},
				EvictionTTLSeconds:   300,
				EvictionSweepSeconds: float64(math.MaxInt64) / float64(time.Second),
			},
			expectErr:   true,
			errContains: "exceeds the representable duration",
		},
		{
			name: "1ns sweep and 9e9 second ttl accepted",
			config: SessionIDConfig{
				Sources:              []SessionIDSource{{Header: "x-session-id"}},
				EvictionTTLSeconds:   9e9,
				EvictionSweepSeconds: 1e-9,
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := test.config.Validate()
			if test.expectErr && err == nil {
				t.Error("expected error, got nil")
			}
			if !test.expectErr && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if test.errContains != "" && (err == nil || !strings.Contains(err.Error(), test.errContains)) {
				t.Errorf("expected error containing %q, got %v", test.errContains, err)
			}
		})
	}
}

// Consumes must name every attribute source configured, so the runtime scope
// lets the reads in resolveSessionID through. Header sources contribute
// nothing: headers are not part of the attribute store.
func TestSessionIDHeader_Consumes(t *testing.T) {
	handle := utils.NewTestHandle(utils.NewTestContext(t))

	tests := []struct {
		name    string
		sources []SessionIDSource
		want    []plugin.DataKey
	}{
		{
			name:    "header source only",
			sources: []SessionIDSource{{Header: DefaultHeader}},
		},
		{
			name:    "attribute with a named producer",
			sources: []SessionIDSource{{Attribute: "session-id", Producer: "session-id-producer"}},
			want:    []plugin.DataKey{plugin.NewDataKey("session-id", "session-id-producer")},
		},
		{
			name:    "producer-agnostic attribute",
			sources: []SessionIDSource{{Attribute: "agent-identity"}},
			want:    []plugin.DataKey{plugin.NewDataKey("agent-identity", "")},
		},
		{
			name: "header and attribute sources mixed",
			sources: []SessionIDSource{
				{Header: DefaultHeader},
				{Attribute: "session-id", Producer: "session-id-producer"},
				{Attribute: "agent-identity"},
			},
			want: []plugin.DataKey{
				plugin.NewDataKey("session-id", "session-id-producer"),
				plugin.NewDataKey("agent-identity", ""),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := NewSessionIDHeader(
				SessionIDConfig{Sources: tt.sources, EvictionTTLSeconds: 300, EvictionSweepSeconds: 10},
				"", testPluginKey, handle,
			)
			if err != nil {
				t.Fatalf("NewSessionIDHeader: %v", err)
			}

			consumes := s.Consumes()
			if len(consumes.Required) != 0 {
				t.Errorf("Required = %v, want empty", consumes.Required)
			}
			if len(consumes.Optional) != len(tt.want) {
				t.Fatalf("Optional = %v, want %d keys", consumes.Optional, len(tt.want))
			}
			for _, key := range tt.want {
				if _, ok := consumes.Optional[key]; !ok {
					t.Errorf("Optional is missing %v", key)
				}
			}
		})
	}
}

func TestResolveSessionID_BoundsLongIdentifiers(t *testing.T) {
	const attr = "agent-identity"
	attrKey := plugin.NewDataKey(attr, "")
	headerSources := []SessionIDSource{{Header: "x-session-id"}}
	fromHeader := func(value string) string {
		req := &scheduling.InferenceRequest{Headers: map[string]string{"x-session-id": value}}
		return ResolveSessionID(context.Background(), req, headerSources)
	}
	hashOf := func(value string) string {
		sum := sha256.Sum256([]byte(value))
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	atBound := strings.Repeat("a", 128)
	overBound := strings.Repeat("a", 129)

	t.Run("identifier_at_bound_is_unchanged", func(t *testing.T) {
		if got := fromHeader(atBound); got != atBound {
			t.Errorf("ResolveSessionID(%d bytes) = %q, want unchanged", len(atBound), got)
		}
	})

	// Oracle rows pin the chunked digest against the one-shot hash at and
	// around every chunk boundary, so a dropped or duplicated chunk fails.
	for _, n := range []int{129, 255, 256, 257, 511, 512, 513, 8192, 65536} {
		id := strings.Repeat("a", n)
		if got := fromHeader(id); got != hashOf(id) {
			t.Errorf("ResolveSessionID(%d bytes) = %q, want oracle %q", n, got, hashOf(id))
		}
		if got := fromHeader(id); len(got) != 71 {
			t.Errorf("hashed %d-byte identifier is %d bytes, want 71", n, len(got))
		}
	}

	t.Run("multibyte_straddling_chunk_boundary", func(t *testing.T) {
		// é is two bytes at offsets 255 and 256, split across chunks.
		id := strings.Repeat("a", 255) + "é" + strings.Repeat("b", 64)
		if len(id) != 321 {
			t.Fatalf("fixture is %d bytes, want 321", len(id))
		}
		if got := fromHeader(id); got != hashOf(id) {
			t.Errorf("straddling identifier = %q, want oracle %q", got, hashOf(id))
		}
	})

	t.Run("distinct_long_identifiers_stay_distinct", func(t *testing.T) {
		other := strings.Repeat("a", 128) + "b"
		if fromHeader(overBound) == fromHeader(other) {
			t.Errorf("long identifiers differing in the last byte resolved to the same value")
		}
	})

	t.Run("attribute_and_header_sources_hash_identically", func(t *testing.T) {
		req := &scheduling.InferenceRequest{Headers: map[string]string{}}
		req.PutAttribute(attrKey, overBound)
		got := ResolveSessionID(context.Background(), req, []SessionIDSource{{Attribute: attr}})
		if got != fromHeader(overBound) {
			t.Errorf("attribute resolve = %q, want header resolve %q", got, fromHeader(overBound))
		}
	})

	t.Run("whitespace_is_trimmed_before_bounding", func(t *testing.T) {
		if got := fromHeader("  " + overBound + "  "); got != hashOf(overBound) {
			t.Errorf("padded long identifier = %q, want %q", got, hashOf(overBound))
		}
		if got := fromHeader("  sha256:" + strings.Repeat("a", 64) + "  "); got != hashOf("sha256:"+strings.Repeat("a", 64)) {
			t.Errorf("padded literal hashed form = %q, want rehashed", got)
		}
	})

	t.Run("literal_hashed_form_does_not_collide_with_hashed_identifier", func(t *testing.T) {
		literal := hashOf(overBound)
		if got := fromHeader(literal); got == literal {
			t.Errorf("literal %q resolved to itself, colliding with the hashed long identifier", literal)
		} else if got != hashOf(literal) {
			t.Errorf("literal hashed form = %q, want %q", got, hashOf(literal))
		}
		// Exactly at the bound but carrying the prefix: still rehashed.
		exact := "sha256:" + strings.Repeat("a", 121)
		if len(exact) != 128 {
			t.Fatalf("fixture is %d bytes, want 128", len(exact))
		}
		if got := fromHeader(exact); got != hashOf(exact) {
			t.Errorf("128-byte prefixed identifier = %q, want %q", got, hashOf(exact))
		}
		if got := fromHeader("sha256:"); got != hashOf("sha256:") {
			t.Errorf("bare prefix = %q, want %q", got, hashOf("sha256:"))
		}
	})

	// The bound counts bytes, the unit retained as a binding key: 64
	// two-byte runes sit exactly at it and pass through, 65 hash.
	t.Run("bound_counts_bytes_not_runes", func(t *testing.T) {
		atBoundRunes := strings.Repeat("é", 64)
		if got := fromHeader(atBoundRunes); got != atBoundRunes {
			t.Errorf("ResolveSessionID(%d bytes) = %q, want unchanged", len(atBoundRunes), got)
		}
		overBoundRunes := strings.Repeat("é", 65)
		if got := fromHeader(overBoundRunes); got != hashOf(overBoundRunes) {
			t.Errorf("ResolveSessionID(%d bytes) = %q, want %q", len(overBoundRunes), got, hashOf(overBoundRunes))
		}
	})

	// Only the exact lowercase prefix the hashed form carries is rehashed;
	// a differently-cased short identifier cannot collide with it and is
	// returned unchanged.
	t.Run("uppercase_prefix_is_unchanged", func(t *testing.T) {
		upper := "SHA256:" + strings.Repeat("a", 64)
		if got := fromHeader(upper); got != upper {
			t.Errorf("ResolveSessionID(%q) = %q, want unchanged", upper, got)
		}
	})

	// A short identifier trimmed out of a huge padded header must not
	// retain the header's backing allocation as a binding key.
	t.Run("trimmed_short_identifier_is_cloned", func(t *testing.T) {
		raw := strings.Repeat(" ", 8192) + "session-1" + strings.Repeat(" ", 8192)
		got := fromHeader(raw)
		if got != "session-1" {
			t.Fatalf("ResolveSessionID(padded) = %q, want %q", got, "session-1")
		}
		if unsafe.StringData(got) == unsafe.StringData(raw[8192:]) {
			t.Errorf("trimmed identifier retains padded header backing allocation")
		}
	})

	t.Run("whitespace_only_header_falls_through_to_attribute", func(t *testing.T) {
		req := &scheduling.InferenceRequest{Headers: map[string]string{"x-session-id": "   "}}
		req.PutAttribute(attrKey, "from-attribute")
		got := ResolveSessionID(context.Background(), req,
			[]SessionIDSource{{Header: "x-session-id"}, {Attribute: attr}})
		if got != "from-attribute" {
			t.Errorf("ResolveSessionID = %q, want attribute value", got)
		}
	})
}

// Boundary semantics pinned so a future trim/hash change cannot silently
// rebind sessions: invalid UTF-8 hashes by bytes, NBSP is trimmed by
// strings.TrimSpace, ZWSP/BOM are not, NUL and a colon-less "sha256"
// pass through unchanged, and 127 bytes stays under the bound.
func TestResolveSessionID_BoundarySemantics(t *testing.T) {
	sources := []SessionIDSource{{Header: "x-session-id"}}
	fromHeader := func(value string) string {
		req := &scheduling.InferenceRequest{Headers: map[string]string{"x-session-id": value}}
		return ResolveSessionID(context.Background(), req, sources)
	}
	hashOf := func(value string) string {
		sum := sha256.Sum256([]byte(value))
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	invalidUTF8 := strings.Repeat("\xff", 200)
	if got := fromHeader(invalidUTF8); got != hashOf(invalidUTF8) {
		t.Errorf("invalid UTF-8 long identifier = %q, want byte oracle %q", got, hashOf(invalidUTF8))
	}
	if got := fromHeader("\u00a0session-1\u00a0"); got != "session-1" {
		t.Errorf("NBSP-padded identifier = %q, want trimmed %q", got, "session-1")
	}
	for _, tc := range []struct{ name, id string }{
		{"zwsp", "\u200bsession-1"},
		{"bom", "\ufeffsession-1"},
		{"nul", "session\x001"},
		{"colonless_prefix", "sha256"},
		{"127_bytes", strings.Repeat("a", 127)},
	} {
		if got := fromHeader(tc.id); got != tc.id {
			t.Errorf("%s identifier = %q, want unchanged %q", tc.name, got, tc.id)
		}
	}
}

// The bound is on the identifier's logical length. A short identifier
// that arrives untrimmed as a substring of a larger backing string is
// returned as that substring and retains the backing allocation; only
// a trimmed identifier is cloned. Documented here so the claim and the
// behaviour cannot drift apart unnoticed.
func TestResolveSessionID_UntrimmedSubstringRetainsBacking(t *testing.T) {
	huge := strings.Repeat("a", 36) + strings.Repeat("b", 8192)
	req := &scheduling.InferenceRequest{Headers: map[string]string{"x-session-id": huge[:36]}}
	got := ResolveSessionID(context.Background(), req, []SessionIDSource{{Header: "x-session-id"}})
	if got != huge[:36] {
		t.Fatalf("ResolveSessionID = %q, want %q", got, huge[:36])
	}
	if unsafe.StringData(got) != unsafe.StringData(huge) {
		t.Errorf("untrimmed substring no longer retains backing; update the documented bound")
	}
}

// Allocation ceiling as a unit test, so reverting the chunked digest to
// a whole-string copy fails here rather than only in a benchmark row:
// the normal path allocates nothing, hashing allocates once regardless
// of identifier length, and a padded short identifier allocates once
// for the trimmed clone.
func TestResolveSessionID_AllocCeiling(t *testing.T) {
	sources := []SessionIDSource{{Header: DefaultHeader}}
	for _, tc := range []struct {
		name string
		id   string
		max  float64
	}{
		{"short_36", strings.Repeat("a", 36), 0},
		{"exact_128", strings.Repeat("a", 128), 0},
		{"long_8192", strings.Repeat("a", 8192), 1},
		{"long_65536", strings.Repeat("a", 65536), 1},
		{"padded_short", strings.Repeat(" ", 8192) + strings.Repeat("a", 36) + strings.Repeat(" ", 8192), 1},
	} {
		req := &scheduling.InferenceRequest{Headers: map[string]string{DefaultHeader: tc.id}}
		allocs := testing.AllocsPerRun(20, func() {
			resolveSessionIDSink = ResolveSessionID(context.Background(), req, sources)
		})
		if allocs > tc.max {
			t.Errorf("%s allocates %.0f/op, want <= %.0f", tc.name, allocs, tc.max)
		}
	}
}

var resolveSessionIDSink string

func BenchmarkResolveSessionID(b *testing.B) {
	sources := []SessionIDSource{{Header: DefaultHeader}}
	for _, tc := range []struct{ name, id string }{
		{"short_36", strings.Repeat("a", 36)},
		{"exact_128", strings.Repeat("a", 128)},
		{"long_1024", strings.Repeat("a", 1024)},
		{"long_8192", strings.Repeat("a", 8192)},
		{"long_65536", strings.Repeat("a", 65536)},
		{"prefixed_71", "sha256:" + strings.Repeat("a", 64)},
		{"padded_short", strings.Repeat(" ", 8192) + strings.Repeat("a", 36) + strings.Repeat(" ", 8192)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			req := &scheduling.InferenceRequest{Headers: map[string]string{DefaultHeader: tc.id}}
			b.ReportAllocs()
			for b.Loop() {
				resolveSessionIDSink = ResolveSessionID(context.Background(), req, sources)
			}
		})
	}
}
