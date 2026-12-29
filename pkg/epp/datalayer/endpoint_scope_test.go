/*
Copyright 2025 The llm-d Authors.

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

package datalayer

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	fwkplugin "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/plugin"
	fwksched "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/scheduling"
	"github.com/llm-d/llm-d-router/pkg/epp/metrics"
)

type cloneableStr string

func (s cloneableStr) Clone() fwkdl.Cloneable { return s }

var (
	producedKey   = fwkplugin.NewDataKey("produced", "testPlugin")
	consumedKey   = fwkplugin.NewDataKey("consumed", "otherPlugin")
	undeclaredKey = fwkplugin.NewDataKey("undeclared", "otherPlugin")
)

// testPlugin implements Plugin plus whichever of Produces/Consumes the test
// populates, mirroring how real plugins opt into each role. The scope registry
// is keyed by typed name, so tests that must not see another test's spec set a
// distinct name.
type testPlugin struct {
	name     string
	produces map[fwkplugin.DataKey]any
	consumes *fwkplugin.DataDependencies
}

func (p *testPlugin) TypedName() fwkplugin.TypedName {
	name := p.name
	if name == "" {
		name = "mock"
	}
	return fwkplugin.TypedName{Type: "testPlugin", Name: name}
}

type producerPlugin struct{ testPlugin }

func (p *producerPlugin) Produces() map[fwkplugin.DataKey]any { return p.produces }

type producerConsumerPlugin struct{ producerPlugin }

func (p *producerConsumerPlugin) Consumes() fwkplugin.DataDependencies { return *p.consumes }

func newEndpoint(t *testing.T) fwksched.Endpoint {
	t.Helper()
	attrs := fwkdl.NewAttributes()
	attrs.Put(consumedKey, cloneableStr("consumed-value"))
	attrs.Put(undeclaredKey, cloneableStr("secret"))
	return fwksched.NewEndpoint(
		&fwkdl.EndpointMetadata{ID: types.NamespacedName{Namespace: "ns", Name: "ep"}},
		&fwkdl.Metrics{},
		attrs,
	)
}

func testLogger() logr.Logger { return log.FromContext(context.Background()) }

func scopeProducerConsumer(t *testing.T, endpoint fwksched.Endpoint) (fwksched.Endpoint, *Violations) {
	t.Helper()
	plug := &producerConsumerPlugin{}
	plug.produces = map[fwkplugin.DataKey]any{producedKey: nil}
	plug.consumes = &fwkplugin.DataDependencies{Optional: map[fwkplugin.DataKey]any{consumedKey: nil}}
	RegisterScopeSpecs([]fwkplugin.Plugin{plug})
	scoped, violation := Scope(testLogger(), "test-extension-point", plug, []fwksched.Endpoint{endpoint})
	require.Len(t, scoped, 1)
	return scoped[0], violation
}

func TestScope_PutHonoursProduces(t *testing.T) {
	endpoint := newEndpoint(t)
	scoped, violation := scopeProducerConsumer(t, endpoint)

	scoped.Put(producedKey, cloneableStr("written"))
	got, ok := endpoint.Get(producedKey)
	assert.True(t, ok, "a declared write must reach the endpoint")
	assert.Equal(t, cloneableStr("written"), got)
	assert.NoError(t, violation.Write())
}

func TestScope_PutOutsideProducesIsRejectedAndReported(t *testing.T) {
	endpoint := newEndpoint(t)
	scoped, violation := scopeProducerConsumer(t, endpoint)

	scoped.Put(undeclaredKey, cloneableStr("overwritten"))

	value, ok := endpoint.Get(undeclaredKey)
	assert.True(t, ok)
	assert.Equal(t, cloneableStr("secret"), value, "an undeclared write must not overwrite another plugin's attribute")
	require.Error(t, violation.Write(), "an undeclared write must be reportable by the caller")
	assert.Contains(t, violation.Write().Error(), "Produces()")
}

// Every wrapper from one Scope call shares its Violations, so a plugin that
// misreaches on each of N candidates is reported once rather than N times.
func TestScope_ViolationsAreSharedAndReportTheFirstWrite(t *testing.T) {
	endpoints := []fwksched.Endpoint{newEndpoint(t), newEndpoint(t), newEndpoint(t)}

	plug := &producerPlugin{}
	plug.produces = map[fwkplugin.DataKey]any{producedKey: nil}
	RegisterScopeSpecs([]fwkplugin.Plugin{plug})
	scoped, violations := Scope(testLogger(), "test-extension-point", plug, endpoints)

	first := fwkplugin.NewDataKey("first-undeclared", "otherPlugin")
	second := fwkplugin.NewDataKey("second-undeclared", "otherPlugin")
	for _, endpoint := range scoped {
		endpoint.Put(first, cloneableStr("a"))
		endpoint.Put(second, cloneableStr("b"))
	}

	require.Error(t, violations.Write())
	assert.Contains(t, violations.Write().Error(), first.String(),
		"the reported violation must be the first one, not the last")
}

// Reads have no error channel, so a denied read must leave Write() nil while
// still resolving as absent.
func TestScope_DeniedReadDoesNotBecomeAWriteViolation(t *testing.T) {
	endpoint := newEndpoint(t)
	scoped, violations := scopeProducerConsumer(t, endpoint)

	_, ok := scoped.Get(undeclaredKey)
	assert.False(t, ok)
	assert.NoError(t, violations.Write(), "a denied read must not be reported as a rejected write")
}

func TestScope_GetHonoursConsumesAndProduces(t *testing.T) {
	endpoint := newEndpoint(t)
	scoped, _ := scopeProducerConsumer(t, endpoint)

	got, ok := scoped.Get(consumedKey)
	assert.True(t, ok, "a declared read must resolve")
	assert.Equal(t, cloneableStr("consumed-value"), got)

	scoped.Put(producedKey, cloneableStr("self"))
	got, ok = scoped.Get(producedKey)
	assert.True(t, ok, "a producer must be able to read back its own output")
	assert.Equal(t, cloneableStr("self"), got)

	got, ok = scoped.Get(undeclaredKey)
	assert.False(t, ok, "an undeclared read must resolve as absent")
	assert.Nil(t, got)
}

// A plugin that declares nothing exchanges no data, so it reaches nothing --
// the case that previously fell through to unrestricted reads.
func TestScope_PluginDeclaringNothingReachesNothing(t *testing.T) {
	endpoint := newEndpoint(t)
	plug := &testPlugin{}
	RegisterScopeSpecs([]fwkplugin.Plugin{plug})
	scoped, violation := Scope(testLogger(), "test-extension-point", plug, []fwksched.Endpoint{endpoint})
	require.Len(t, scoped, 1)

	_, ok := scoped[0].Get(consumedKey)
	assert.False(t, ok)

	scoped[0].Put(producedKey, cloneableStr("nope"))
	_, ok = endpoint.Get(producedKey)
	assert.False(t, ok)
	assert.Error(t, violation.Write())
}

// A producer that declares no Consumes still reads nothing beyond its own
// output, rather than being exempted from the scope.
func TestScope_ProducerWithoutConsumesReadsOnlyItsOwnOutput(t *testing.T) {
	endpoint := newEndpoint(t)
	plug := &producerPlugin{}
	plug.produces = map[fwkplugin.DataKey]any{producedKey: nil}
	RegisterScopeSpecs([]fwkplugin.Plugin{plug})

	scoped, _ := Scope(testLogger(), "test-extension-point", plug, []fwksched.Endpoint{endpoint})

	_, ok := scoped[0].Get(consumedKey)
	assert.False(t, ok, "a producer that consumes nothing must not read another plugin's attribute")

	scoped[0].Put(producedKey, cloneableStr("own"))
	got, ok := scoped[0].Get(producedKey)
	assert.True(t, ok)
	assert.Equal(t, cloneableStr("own"), got)
}

func TestScope_KeysAndCloneCannotEscapeTheScope(t *testing.T) {
	endpoint := newEndpoint(t)
	scoped, _ := scopeProducerConsumer(t, endpoint)

	assert.Equal(t, []fwkplugin.DataKey{consumedKey}, scoped.Keys(),
		"enumeration must not reveal an attribute the plugin may not read")

	clone := scoped.Clone()
	_, ok := clone.Get(undeclaredKey)
	assert.False(t, ok, "cloning must not hand out an attribute the plugin may not read")
	value, ok := clone.Get(consumedKey)
	assert.True(t, ok)
	assert.Equal(t, cloneableStr("consumed-value"), value)
}

func TestScope_PassesThroughIdentityAndMetadata(t *testing.T) {
	endpoint := newEndpoint(t)
	scoped, _ := scopeProducerConsumer(t, endpoint)

	assert.Equal(t, endpoint.GetMetadata(), scoped.GetMetadata())
	assert.Equal(t, endpoint.GetMetrics(), scoped.GetMetrics())
	assert.Equal(t, endpoint.String(), scoped.String())
	assert.Equal(t, endpoint, scoped.(*ScopedEndpoint).Unwrap())
}

// The scheduler sums scorer results in a map keyed by endpoint, so a scope that
// survived the round trip would split one endpoint's score across entries.
func TestUnscope_RestoresEndpointIdentity(t *testing.T) {
	first, second := newEndpoint(t), newEndpoint(t)
	endpoints := []fwksched.Endpoint{first, second}

	plug := &producerPlugin{}
	plug.produces = map[fwkplugin.DataKey]any{producedKey: nil}
	scopedA, _ := Scope(testLogger(), "test-extension-point", plug, endpoints)
	scopedB, _ := Scope(testLogger(), "test-extension-point", plug, endpoints)

	assert.Equal(t, endpoints, Unscope(scopedA))

	totals := map[fwksched.Endpoint]float64{}
	for endpoint, score := range map[fwksched.Endpoint]float64{scopedA[0]: 1, scopedA[1]: 2} {
		totals[UnscopeEndpoint(endpoint)] += score
	}
	for endpoint, score := range map[fwksched.Endpoint]float64{scopedB[0]: 10, scopedB[1]: 20} {
		totals[UnscopeEndpoint(endpoint)] += score
	}

	require.Len(t, totals, 2, "scores from two scorers must land on the same two endpoints")
	assert.Equal(t, 11.0, totals[first])
	assert.Equal(t, 22.0, totals[second])
}

func TestUnscope_LeavesUnwrappedEndpointsAlone(t *testing.T) {
	endpoints := []fwksched.Endpoint{newEndpoint(t)}
	assert.Equal(t, endpoints, Unscope(endpoints))
}

// A picker returns candidates as ScoredEndpoints, including copies of the ones
// it was given, so a scoped endpoint can reach a result inside one.
func TestUnscope_RestoresEndpointInsideScoredEndpoint(t *testing.T) {
	endpoint := newEndpoint(t)
	plug := &producerPlugin{}
	plug.produces = map[fwkplugin.DataKey]any{producedKey: nil}
	scoped, _ := Scope(testLogger(), "test-extension-point", plug, []fwksched.Endpoint{endpoint})

	unscoped := Unscope([]fwksched.Endpoint{&fwksched.ScoredEndpoint{Endpoint: scoped[0], Score: 0.5}})

	require.Len(t, unscoped, 1)
	scored, ok := unscoped[0].(*fwksched.ScoredEndpoint)
	require.True(t, ok, "the result keeps its ScoredEndpoint form")
	assert.Same(t, endpoint, scored.Endpoint)
	assert.Equal(t, 0.5, scored.Score)
}

// A plugin that startup registration missed is still confined to its own
// declarations rather than to nothing: the spec is derived from the plugin on
// first use. Missing the registration is a wiring bug, not grounds for cutting
// the plugin off from data it declared.
func TestScope_UnregisteredPluginFallsBackToItsOwnDeclarations(t *testing.T) {
	plug := &producerConsumerPlugin{}
	plug.name = "never-registered"
	plug.produces = map[fwkplugin.DataKey]any{producedKey: nil}
	plug.consumes = &fwkplugin.DataDependencies{Optional: map[fwkplugin.DataKey]any{consumedKey: nil}}

	endpoint := newEndpoint(t)
	scoped, violations := Scope(testLogger(), "test-extension-point", plug, []fwksched.Endpoint{endpoint})
	require.Len(t, scoped, 1)

	value, ok := scoped[0].Get(consumedKey)
	assert.True(t, ok, "a declared read resolves from the derived spec")
	assert.Equal(t, cloneableStr("consumed-value"), value)
	scoped[0].Put(producedKey, cloneableStr("written"))
	written, ok := endpoint.Get(producedKey)
	assert.True(t, ok, "a declared write reaches the endpoint")
	assert.Equal(t, cloneableStr("written"), written)
	assert.NoError(t, violations.Write())

	// An undeclared key is still rejected, leaving the endpoint's value intact.
	scoped[0].Put(undeclaredKey, cloneableStr("nope"))
	kept, _ := endpoint.Get(undeclaredKey)
	assert.Equal(t, cloneableStr("secret"), kept)
	assert.Error(t, violations.Write())
}

// The registry is keyed by typed name; registering a name again replaces its
// spec rather than accumulating.
func TestRegisterScopeSpecs_ReregistrationReplacesTheSpec(t *testing.T) {
	declaring := &producerConsumerPlugin{}
	declaring.name = "replaced"
	declaring.produces = map[fwkplugin.DataKey]any{producedKey: nil}
	declaring.consumes = &fwkplugin.DataDependencies{Optional: map[fwkplugin.DataKey]any{consumedKey: nil}}
	RegisterScopeSpecs([]fwkplugin.Plugin{declaring})

	silent := &testPlugin{name: "replaced"}
	RegisterScopeSpecs([]fwkplugin.Plugin{silent})

	endpoint := newEndpoint(t)
	scoped, _ := Scope(testLogger(), "test-extension-point", declaring, []fwksched.Endpoint{endpoint})
	require.Len(t, scoped, 1)
	_, ok := scoped[0].Get(consumedKey)
	assert.False(t, ok, "the registry must serve the last spec registered for a typed name")
}

type trackingCloneable struct {
	clones int
}

func (c *trackingCloneable) Clone() fwkdl.Cloneable {
	c.clones++
	return &trackingCloneable{}
}

type nonPeekingEndpoint struct {
	fwksched.Endpoint
	gets int
}

func (e *nonPeekingEndpoint) Get(key fwkplugin.DataKey) (fwkdl.Cloneable, bool) {
	e.gets++
	return e.Endpoint.Get(key)
}

func TestScopedEndpoint_Peek(t *testing.T) {
	type peeker interface {
		Peek(fwkplugin.DataKey) (fwkdl.Cloneable, bool)
	}

	plug := &producerConsumerPlugin{}
	plug.name = "peek-scope-test"
	plug.consumes = &fwkplugin.DataDependencies{Optional: map[fwkplugin.DataKey]any{consumedKey: nil}}
	RegisterScopeSpecs([]fwkplugin.Plugin{plug})

	ep := newEndpoint(t)
	tracked := &trackingCloneable{}
	ep.Put(consumedKey, tracked)

	scoped, _ := Scope(testLogger(), "test-extension-point", plug, []fwksched.Endpoint{ep})
	require.Len(t, scoped, 1)
	pk, ok := scoped[0].(peeker)
	require.True(t, ok, "ScopedEndpoint must implement Peek")

	first, found := pk.Peek(consumedKey)
	require.True(t, found)
	second, found := pk.Peek(consumedKey)
	require.True(t, found)
	assert.Same(t, first, second, "Peek must return the stored view without cloning")

	// Undeclared keys are still denied through Peek.
	_, found = pk.Peek(undeclaredKey)
	assert.False(t, found)

	// When the wrapped endpoint does not support Peek, ScopedEndpoint falls back to Get.
	fallbackInner := &nonPeekingEndpoint{Endpoint: ep}
	fallbackScoped, _ := Scope(testLogger(), "test-extension-point", plug, []fwksched.Endpoint{fallbackInner})
	fallbackPK, ok := fallbackScoped[0].(peeker)
	require.True(t, ok)
	val, found := fallbackPK.Peek(consumedKey)
	require.True(t, found)
	assert.NotNil(t, val)
	assert.Equal(t, 1, fallbackInner.gets)
}

func TestScopeBuffer_ReusesSlicesAndTracksOwnership(t *testing.T) {
	ep1, ep2, ep3 := newEndpoint(t), newEndpoint(t), newEndpoint(t)
	endpoints := []fwksched.Endpoint{ep1, ep2, ep3}
	plug := &producerConsumerPlugin{}
	plug.name = "buffer-reuse"
	plug.produces = map[fwkplugin.DataKey]any{producedKey: nil}
	plug.consumes = &fwkplugin.DataDependencies{Optional: map[fwkplugin.DataKey]any{consumedKey: nil}}
	RegisterScopeSpecs([]fwkplugin.Plugin{plug})

	var buf ScopeBuffer
	req := &fwksched.InferenceRequest{RequestID: "req"}

	_, scoped1, _ := buf.ScopeInvocation(testLogger(), "Filter", plug, req, endpoints)
	require.Len(t, scoped1, 3)
	firstWrapper := scoped1[0].(*ScopedEndpoint)
	assert.Equal(t, 0, firstWrapper.Index())
	assert.Equal(t, 2, scoped1[2].(*ScopedEndpoint).Index())
	assert.True(t, buf.Owns(firstWrapper))

	// Passing scoped1 directly into Unscope must preserve all endpoints even
	// though Unscope writes into the buffer's separate unscoped slice.
	unscoped1 := buf.Unscope(scoped1)
	assert.Equal(t, endpoints, unscoped1)

	// A stale wrapper from an independent Scope call must not be owned by buf.
	otherScoped, _ := Scope(testLogger(), "Scorer", plug, endpoints)
	assert.False(t, buf.Owns(otherScoped[0].(*ScopedEndpoint)))

	// Re-scoping a smaller slice reuses backing storage and invalidates prior scope ownership.
	_, scoped2, _ := buf.ScopeInvocation(testLogger(), "Scorer", plug, req, unscoped1[:2])
	require.Len(t, scoped2, 2)
	assert.Equal(t, ep1, scoped2[0].(*ScopedEndpoint).Unwrap())
	assert.Equal(t, ep2, scoped2[1].(*ScopedEndpoint).Unwrap())
	assert.True(t, buf.Owns(scoped2[0].(*ScopedEndpoint)))
	assert.False(t, buf.Owns(nil))

	// Growing past prior capacity reallocates cleanly and preserves all indices.
	ep4, ep5 := newEndpoint(t), newEndpoint(t)
	larger := []fwksched.Endpoint{ep1, ep2, ep3, ep4, ep5}
	_, scopedLarger, _ := buf.ScopeInvocation(testLogger(), "Scorer", plug, req, larger)
	require.Len(t, scopedLarger, 5)
	assert.Equal(t, 4, scopedLarger[4].(*ScopedEndpoint).Index())
	assert.Equal(t, larger, buf.Unscope(scopedLarger))

	// Steady-state Scope + Unscope on a warmed buffer allocates nothing:
	// the scope lives inside the buffer.
	logger := logr.Discard()
	allocs := testing.AllocsPerRun(100, func() {
		sc, _ := buf.Scope(logger, "Scorer", plug, larger)
		_ = buf.Unscope(sc)
	})
	assert.Equal(t, float64(0), allocs, "reusing ScopeBuffer must not allocate")
}

func TestRegisterScopeSpecs_ConcurrentReadsAndWrites(t *testing.T) {
	plug := &producerConsumerPlugin{}
	plug.name = "concurrent-registry"
	plug.produces = map[fwkplugin.DataKey]any{producedKey: nil}
	plug.consumes = &fwkplugin.DataDependencies{Optional: map[fwkplugin.DataKey]any{consumedKey: nil}}
	RegisterScopeSpecs([]fwkplugin.Plugin{plug})

	ep := newEndpoint(t)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				scoped, _ := Scope(logr.Discard(), "Scorer", plug, []fwksched.Endpoint{ep})
				_, ok := scoped[0].Get(consumedKey)
				assert.True(t, ok)
			}
		}()
	}
	for range 20 {
		RegisterScopeSpecs([]fwkplugin.Plugin{plug})
	}
	wg.Wait()
}

// A warmed buffer scopes sequential invocations from its embedded scope, so
// Scope allocates nothing and ScopeInvocation allocates only the fresh
// scoped-request copy. A wrapper
// from an earlier call points at the same embedded scope, so Owns must reject
// it by generation once a later call has run.
func TestScopeBuffer_EmbeddedScopeAllocatesOnceAndOwnsByGeneration(t *testing.T) {
	plug := &producerConsumerPlugin{}
	plug.name = "buffer-embedded"
	plug.produces = map[fwkplugin.DataKey]any{producedKey: nil}
	plug.consumes = &fwkplugin.DataDependencies{Optional: map[fwkplugin.DataKey]any{consumedKey: nil}}
	RegisterScopeSpecs([]fwkplugin.Plugin{plug})

	endpoints := []fwksched.Endpoint{newEndpoint(t), newEndpoint(t)}
	req := &fwksched.InferenceRequest{RequestID: "req"}
	var buf ScopeBuffer
	logger := logr.Discard()

	_, scoped, _ := buf.ScopeInvocation(logger, "Scorer", plug, req, endpoints)
	stale := *scoped[0].(*ScopedEndpoint)
	assert.True(t, buf.Owns(scoped[0].(*ScopedEndpoint)))

	allocs := testing.AllocsPerRun(100, func() {
		scopedReq, sc, _ := buf.ScopeInvocation(logger, "Scorer", plug, req, endpoints)
		_ = scopedReq
		_ = buf.Unscope(sc)
	})
	assert.Equal(t, float64(1), allocs, "warmed ScopeInvocation must allocate only the fresh scoped request")
	assert.False(t, buf.Owns(&stale), "a wrapper from an earlier call must not be owned after a later call")

	allocs = testing.AllocsPerRun(100, func() {
		sc, _ := buf.Scope(logger, "Scorer", plug, endpoints)
		_ = buf.Unscope(sc)
	})
	assert.Equal(t, float64(0), allocs, "warmed Scope must reuse the embedded scope")
}

// The timeout path abandons the producer goroutine and resets the buffer.
// The detached scope, scoped request, and violations must survive that reset
// with confinement intact, and a later sequential invocation on a fresh
// buffer must not inherit the abandoned producer's violations.
func TestScopeBuffer_DetachedSurvivesBufferReset(t *testing.T) {
	plug := &producerConsumerPlugin{}
	plug.name = "buffer-detached"
	plug.produces = map[fwkplugin.DataKey]any{producedKey: nil}
	plug.consumes = &fwkplugin.DataDependencies{Optional: map[fwkplugin.DataKey]any{consumedKey: nil}}
	RegisterScopeSpecs([]fwkplugin.Plugin{plug})

	endpoint := newEndpoint(t)
	req := &fwksched.InferenceRequest{RequestID: "req"}
	var buf ScopeBuffer
	scopedReq, scoped, violations := buf.ScopeInvocationDetached(
		logr.Discard(), "DataProducer", plug, req, []fwksched.Endpoint{endpoint})
	require.NotNil(t, scopedReq)

	// Simulate the timeout detach: the buffer is reset while the producer
	// still holds scopedReq, scoped, and violations.
	buf.Reset()

	scoped[0].Put(undeclaredKey, cloneableStr("overwritten"))
	value, ok := endpoint.Get(undeclaredKey)
	require.True(t, ok)
	assert.Equal(t, cloneableStr("secret"), value, "detached confinement must survive the buffer reset")
	assert.Error(t, violations.Write(), "detached violations must survive the buffer reset")

	scopedReq.PutAttribute(undeclaredKey, "nope")
	_, found := req.GetAttribute(undeclaredKey)
	assert.False(t, found, "detached request confinement must survive the buffer reset")

	_, _, nextViolations := buf.ScopeInvocation(
		logr.Discard(), "DataProducer", plug, req, []fwksched.Endpoint{endpoint})
	assert.NoError(t, nextViolations.Write(), "a later invocation must not inherit detached violations")
}

// Reset must not restart the generation counter: a wrapper or scoped-request
// copy retained from before the reset would otherwise match the generation
// again once the reused buffer counts back up to it, and would inherit the
// later plugin's declarations instead of failing closed.
func TestScopeBuffer_RetainedCopyStaysFailClosedAfterResetAndReuse(t *testing.T) {
	first := &producerConsumerPlugin{}
	first.name = "buffer-reset-retained-first"
	first.produces = map[fwkplugin.DataKey]any{producedKey: nil}
	first.consumes = &fwkplugin.DataDependencies{Optional: map[fwkplugin.DataKey]any{consumedKey: nil}}
	second := &producerConsumerPlugin{}
	second.name = "buffer-reset-retained-second"
	second.produces = map[fwkplugin.DataKey]any{undeclaredKey: nil}
	second.consumes = &fwkplugin.DataDependencies{Optional: map[fwkplugin.DataKey]any{undeclaredKey: nil}}
	RegisterScopeSpecs([]fwkplugin.Plugin{first, second})

	endpoint := newEndpoint(t)
	req := &fwksched.InferenceRequest{RequestID: "req"}
	req.PutAttribute(undeclaredKey, "secret")
	var buf ScopeBuffer
	scopedReq, scoped, _ := buf.ScopeInvocation(
		logr.Discard(), "Scorer", first, req, []fwksched.Endpoint{endpoint})
	retainedReq := *scopedReq
	retainedEndpoint := *scoped[0].(*ScopedEndpoint)

	buf.Reset()
	_, _, _ = buf.ScopeInvocation(
		logr.Discard(), "Scorer", second, req, []fwksched.Endpoint{endpoint})

	retainedReq.PutAttribute(undeclaredKey, "overwritten")
	value, found := req.GetAttribute(undeclaredKey)
	require.True(t, found)
	assert.Equal(t, "secret", value,
		"a retained request copy must stay fail-closed after Reset and reuse")

	retainedEndpoint.Put(undeclaredKey, cloneableStr("overwritten"))
	endpointValue, ok := endpoint.Get(undeclaredKey)
	require.True(t, ok)
	assert.Equal(t, cloneableStr("secret"), endpointValue,
		"a retained wrapper copy must stay fail-closed after Reset and reuse")
}

// A plugin goroutine that retains its wrapper copy and Violations past the
// invocation must not race the buffer's next call, widen into the next
// plugin's declarations, or pollute the next invocation's violations: the
// retained wrapper fails closed once the buffer moves on.
func TestScopeBuffer_RetainedWrapperFailsClosedWithoutRace(t *testing.T) {
	plug := &producerConsumerPlugin{}
	plug.name = "buffer-retained"
	plug.produces = map[fwkplugin.DataKey]any{producedKey: nil}
	plug.consumes = &fwkplugin.DataDependencies{Optional: map[fwkplugin.DataKey]any{consumedKey: nil}}
	RegisterScopeSpecs([]fwkplugin.Plugin{plug})

	endpoint := newEndpoint(t)
	var buf ScopeBuffer
	logger := logr.Discard()
	scoped, violations := buf.Scope(logger, "Scorer", plug, []fwksched.Endpoint{endpoint})
	retained := *scoped[0].(*ScopedEndpoint)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			retained.Put(undeclaredKey, cloneableStr("overwritten"))
			_, _ = retained.Get(undeclaredKey)
			_ = violations.Write()
		}
	}()
	for i := 0; i < 200; i++ {
		_, nextViolations := buf.Scope(logger, "Scorer", plug, []fwksched.Endpoint{endpoint})
		assert.NoError(t, nextViolations.Write(),
			"a retained wrapper must not pollute the next invocation's violations")
	}
	close(stop)
	wg.Wait()

	value, ok := endpoint.Get(undeclaredKey)
	require.True(t, ok)
	assert.Equal(t, cloneableStr("secret"), value, "a retained wrapper must not write outside its declarations")
}

// A plugin goroutine that retains a copy of its scoped request past the
// invocation must not inherit the next plugin's request declarations, race
// the buffer's next call, or pollute the next invocation's violations.
func TestScopeBuffer_RetainedRequestFailsClosedWithoutRace(t *testing.T) {
	first := &producerConsumerPlugin{}
	first.name = "buffer-retained-req-first"
	first.produces = map[fwkplugin.DataKey]any{producedKey: nil}
	first.consumes = &fwkplugin.DataDependencies{Optional: map[fwkplugin.DataKey]any{consumedKey: nil}}
	second := &producerConsumerPlugin{}
	second.name = "buffer-retained-req-second"
	second.produces = map[fwkplugin.DataKey]any{undeclaredKey: nil}
	second.consumes = &fwkplugin.DataDependencies{Optional: map[fwkplugin.DataKey]any{undeclaredKey: nil}}
	RegisterScopeSpecs([]fwkplugin.Plugin{first, second})

	endpoint := newEndpoint(t)
	req := &fwksched.InferenceRequest{RequestID: "req"}
	req.PutAttribute(undeclaredKey, "secret")
	var buf ScopeBuffer
	logger := logr.Discard()
	scopedReq, _, violations := buf.ScopeInvocation(logger, "Scorer", first, req, []fwksched.Endpoint{endpoint})
	retained := *scopedReq

	// Deterministic stale check before the hammer: once the buffer scopes
	// the second plugin, the retained copy reaches neither the second
	// plugin's keys nor its own, and records no violation.
	_, _, staleViolations := buf.ScopeInvocation(logger, "Scorer", second, req, []fwksched.Endpoint{endpoint})
	// The retained pointer itself, not only a copy of it, must fail closed:
	// it owns its storage, so the next call cannot restamp it.
	scopedReq.PutAttribute(undeclaredKey, "overwritten")
	_, foundPtr := scopedReq.GetAttribute(undeclaredKey)
	assert.False(t, foundPtr, "a retained scoped-request pointer must not read under the next plugin's declarations")
	retained.PutAttribute(undeclaredKey, "overwritten")
	retained.PutAttribute(producedKey, "stale")
	_, found := retained.GetAttribute(undeclaredKey)
	assert.False(t, found, "a retained request must not read under the next plugin's declarations")
	assert.Empty(t, retained.AttributeKeys(),
		"a retained request must not list keys under the next plugin's declarations")
	assert.NoError(t, staleViolations.Write(), "a stale access must not record a violation")

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			retained.PutAttribute(undeclaredKey, "overwritten")
			retained.PutAttribute(producedKey, "stale")
			_, _ = retained.GetAttribute(undeclaredKey)
			_ = retained.AttributeKeys()
			_ = violations.Write()
		}
	}()
	for range 200 {
		_, _, nextViolations := buf.ScopeInvocation(logger, "Scorer", second, req, []fwksched.Endpoint{endpoint})
		assert.NoError(t, nextViolations.Write(),
			"a retained request must not pollute the next invocation's violations")
	}
	close(stop)
	wg.Wait()

	value, ok := req.GetAttribute(undeclaredKey)
	require.True(t, ok)
	assert.Equal(t, "secret", value, "a retained request must not write under the next plugin's declarations")
	_, found = req.GetAttribute(producedKey)
	assert.False(t, found, "a retained request must fail closed after its invocation")
}

// A copy retained from a sequential invocation must fail closed once the
// buffer moves to a detached invocation: the detached call advances the
// embedded scope's generation as well as the buffer's.
func TestScopeBuffer_RetainedCopyFailsClosedDuringDetached(t *testing.T) {
	first := &producerConsumerPlugin{}
	first.name = "buffer-retained-before-detached"
	first.produces = map[fwkplugin.DataKey]any{producedKey: nil}
	first.consumes = &fwkplugin.DataDependencies{Optional: map[fwkplugin.DataKey]any{consumedKey: nil}}
	second := &producerConsumerPlugin{}
	second.name = "buffer-detached-second"
	second.produces = map[fwkplugin.DataKey]any{undeclaredKey: nil}
	second.consumes = &fwkplugin.DataDependencies{Optional: map[fwkplugin.DataKey]any{undeclaredKey: nil}}
	RegisterScopeSpecs([]fwkplugin.Plugin{first, second})

	endpoint := newEndpoint(t)
	req := &fwksched.InferenceRequest{RequestID: "req"}
	req.PutAttribute(undeclaredKey, "secret")
	var buf ScopeBuffer
	logger := logr.Discard()
	scopedReq, scoped, _ := buf.ScopeInvocation(logger, "Scorer", first, req, []fwksched.Endpoint{endpoint})
	retainedReq := *scopedReq
	retainedWrapper := *scoped[0].(*ScopedEndpoint)

	_, _, detachedViolations := buf.ScopeInvocationDetached(
		logger, "DataProducer", second, req, []fwksched.Endpoint{endpoint})
	retainedReq.PutAttribute(producedKey, "stale")
	retainedReq.PutAttribute(undeclaredKey, "overwritten")
	_, found := retainedReq.GetAttribute(undeclaredKey)
	assert.False(t, found, "a retained request copy must fail closed during a detached invocation")
	retainedWrapper.Put(producedKey, cloneableStr("stale"))
	assert.NoError(t, detachedViolations.Write(),
		"stale accesses during a detached invocation must not record violations")
	value, ok := req.GetAttribute(undeclaredKey)
	require.True(t, ok)
	assert.Equal(t, "secret", value)
	_, found = req.GetAttribute(producedKey)
	assert.False(t, found, "a retained request copy must not write during a detached invocation")
}

// The buffer-owned wrapper and Violations are overwritten in place by the
// next sequential call: a retained pointer to either aliases the next
// invocation instead of failing closed. Only copies (and the fresh scoped
// request) fail closed by generation. This pins the do-not-retain contract
// for the pointer shapes so the distinction cannot silently change.
func TestScopeBuffer_RetainedPointersAliasNextInvocation(t *testing.T) {
	first := &producerConsumerPlugin{}
	first.name = "buffer-retained-ptr-first"
	first.produces = map[fwkplugin.DataKey]any{producedKey: nil}
	first.consumes = &fwkplugin.DataDependencies{Optional: map[fwkplugin.DataKey]any{consumedKey: nil}}
	second := &producerConsumerPlugin{}
	second.name = "buffer-retained-ptr-second"
	second.produces = map[fwkplugin.DataKey]any{undeclaredKey: nil}
	second.consumes = &fwkplugin.DataDependencies{Optional: map[fwkplugin.DataKey]any{undeclaredKey: nil}}
	RegisterScopeSpecs([]fwkplugin.Plugin{first, second})

	endpoint := newEndpoint(t)
	var buf ScopeBuffer
	logger := logr.Discard()
	scoped, violations := buf.Scope(logger, "Scorer", first, []fwksched.Endpoint{endpoint})
	retainedPtr := scoped[0].(*ScopedEndpoint)
	retainedCopy := *retainedPtr

	nextScoped, nextViolations := buf.Scope(logger, "Scorer", second, []fwksched.Endpoint{endpoint})
	assert.Same(t, retainedPtr, nextScoped[0].(*ScopedEndpoint),
		"the buffer reuses the wrapper storage for the next invocation")
	assert.Same(t, violations, nextViolations,
		"the buffer reuses the Violations storage for the next invocation")
	assert.True(t, buf.Owns(retainedPtr),
		"a retained wrapper pointer is restamped as the current invocation")
	assert.False(t, buf.Owns(&retainedCopy),
		"a retained wrapper copy keeps its generation and is not owned")

	// The retained pointer now acts under the second plugin's declarations;
	// the retained copy reaches neither plugin's keys.
	retainedPtr.Put(undeclaredKey, cloneableStr("via-retained-pointer"))
	value, ok := endpoint.Get(undeclaredKey)
	require.True(t, ok)
	assert.Equal(t, cloneableStr("via-retained-pointer"), value,
		"a retained wrapper pointer writes under the next plugin's declarations")
	retainedCopy.Put(producedKey, cloneableStr("stale"))
	_, found := endpoint.Get(producedKey)
	assert.False(t, found, "a retained wrapper copy must fail closed")

	// A violation in the next invocation is visible through the retained
	// Violations pointer, because it is the same storage.
	assert.NoError(t, violations.Write())
	nextScoped[0].Put(producedKey, cloneableStr("nope"))
	assert.Error(t, violations.Write(),
		"a retained Violations pointer reports the next invocation's violation")
}

// A retained wrapper copy cloned after the buffer moves on holds no keys:
// Keys fails closed by generation, so Clone cannot read around the scope
// after the invocation ends.
func TestScopeBuffer_RetainedCopyCloneAfterMoveIsEmpty(t *testing.T) {
	plug := &producerConsumerPlugin{}
	plug.name = "buffer-retained-clone"
	plug.produces = map[fwkplugin.DataKey]any{producedKey: nil}
	plug.consumes = &fwkplugin.DataDependencies{Optional: map[fwkplugin.DataKey]any{consumedKey: nil}}
	RegisterScopeSpecs([]fwkplugin.Plugin{plug})

	endpoint := newEndpoint(t)
	var buf ScopeBuffer
	logger := logr.Discard()
	scoped, _ := buf.Scope(logger, "Scorer", plug, []fwksched.Endpoint{endpoint})
	retained := *scoped[0].(*ScopedEndpoint)
	assert.Equal(t, []fwkplugin.DataKey{consumedKey}, retained.Keys())

	_, _ = buf.Scope(logger, "Scorer", plug, []fwksched.Endpoint{endpoint})
	assert.Empty(t, retained.Keys(), "a retained copy must not list keys after the buffer moves on")
	clone := retained.Clone()
	_, ok := clone.Get(consumedKey)
	assert.False(t, ok,
		"a retained copy cloned after the buffer moves on must hold no keys")
}

// A stale reject (the invocation moved on between the access check and the
// reject lock) must record nothing: the violations belong to the next
// invocation. Direct call, because the public paths return before reject
// once inactive; this pins reject's own generation guard.
func TestScopeBuffer_StaleRejectRecordsNothing(t *testing.T) {
	plug := &producerConsumerPlugin{}
	plug.name = "buffer-stale-reject"
	plug.produces = map[fwkplugin.DataKey]any{producedKey: nil}
	plug.consumes = &fwkplugin.DataDependencies{Optional: map[fwkplugin.DataKey]any{consumedKey: nil}}
	RegisterScopeSpecs([]fwkplugin.Plugin{plug})

	endpoint := newEndpoint(t)
	var buf ScopeBuffer
	logger := logr.Discard()
	_, _ = buf.Scope(logger, "Scorer", plug, []fwksched.Endpoint{endpoint})
	staleGeneration := uint64(buf.generation)
	_, violations := buf.Scope(logger, "Scorer", plug, []fwksched.Endpoint{endpoint})
	buf.scope.reject(metrics.DataScopeAccessWrite, undeclaredKey, staleGeneration,
		"wrote undeclared DataKey %q; add it to Produces()")
	assert.NoError(t, violations.Write(),
		"a stale reject must not pollute the next invocation's violations")
}

// initScope moves the generation before publishing the next spec, so a
// retained copy hammering during setup can never be paired with the next
// plugin's declarations while its generation still looks current. Gosched
// in the setup loop gives the hammer CPU on single-core runners, where the
// spec-before-generation window would otherwise go unobserved.
func TestScopeBuffer_RetainedCopyCannotWriteDuringInitScope(t *testing.T) {
	first := &producerConsumerPlugin{}
	first.name = "buffer-init-order-first"
	first.produces = map[fwkplugin.DataKey]any{producedKey: nil}
	first.consumes = &fwkplugin.DataDependencies{Optional: map[fwkplugin.DataKey]any{consumedKey: nil}}
	second := &producerConsumerPlugin{}
	second.name = "buffer-init-order-second"
	second.produces = map[fwkplugin.DataKey]any{undeclaredKey: nil}
	second.consumes = &fwkplugin.DataDependencies{Optional: map[fwkplugin.DataKey]any{undeclaredKey: nil}}
	RegisterScopeSpecs([]fwkplugin.Plugin{first, second})

	endpoint := newEndpoint(t)
	var buf ScopeBuffer
	logger := logr.Discard()
	scoped, _ := buf.Scope(logger, "Scorer", first, []fwksched.Endpoint{endpoint})
	retained := *scoped[0].(*ScopedEndpoint)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			retained.Put(undeclaredKey, cloneableStr("window"))
		}
	}()
	for i := 0; i < 3000; i++ {
		_, _ = buf.Scope(logger, "Scorer", second, []fwksched.Endpoint{endpoint})
		runtime.Gosched()
		_, _ = buf.Scope(logger, "Scorer", first, []fwksched.Endpoint{endpoint})
		runtime.Gosched()
	}
	close(stop)
	wg.Wait()

	value, ok := endpoint.Get(undeclaredKey)
	require.True(t, ok)
	assert.Equal(t, cloneableStr("secret"), value,
		"a retained copy must not write under the next plugin's declarations during setup")
}

// Declared sets up to smallScopeKeys are checked by scanning the slice
// copy; larger sets keep the map. Both paths must agree with the
// declarations, and an empty declaration is an empty non-nil slice,
// not the large-set nil.
func TestScopeSpec_SmallSetsScanAndLargeSetsUseMap(t *testing.T) {
	for _, count := range []int{0, 1, smallScopeKeys, smallScopeKeys + 1} {
		plug := &producerPlugin{}
		plug.produces = map[fwkplugin.DataKey]any{}
		keys := make([]fwkplugin.DataKey, 0, count)
		for i := 0; i < count; i++ {
			key := fwkplugin.NewDataKey(fmt.Sprintf("key-%d", i), "testPlugin")
			keys = append(keys, key)
			plug.produces[key] = nil
		}
		spec := buildScopeSpec(plug)
		if count <= smallScopeKeys {
			require.NotNil(t, spec.allowedPutKeys, "count %d", count)
			assert.Len(t, spec.allowedPutKeys, count)
			assert.Len(t, spec.allowedGetKeys, count)
		} else {
			assert.Nil(t, spec.allowedPutKeys, "count %d", count)
			assert.Nil(t, spec.allowedGetKeys, "count %d", count)
		}
		scope := &invocationScope{}
		scope.spec.Store(spec)
		for _, key := range keys {
			allowed, active := scope.checkPut(key, 0)
			assert.True(t, active)
			assert.True(t, allowed, "count %d key %v", count, key)
			allowed, _ = scope.checkGet(key, 0)
			assert.True(t, allowed, "count %d key %v", count, key)
		}
		allowed, _ := scope.checkPut(undeclaredKey, 0)
		assert.False(t, allowed, "count %d", count)
		allowed, _ = scope.checkGet(undeclaredKey, 0)
		assert.False(t, allowed, "count %d", count)
	}
}
