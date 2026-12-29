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

// Runtime confinement of a plugin's endpoint attribute access to the DataKeys
// it declares. Typing AttributeMap by DataKey stops a plugin naming a key it
// never declared in source; the scope here stops it reaching a key declared by
// some other plugin, which is what makes Produces() and Consumes() a contract
// rather than documentation. ValidateAndOrderDataDependencies enforces the same
// contract statically, over the declarations alone.
//
// The scope covers endpoint attributes reached through the extension points
// that receive endpoints: Screeners, DataProducers, Admitters, filters,
// scorers, and pickers. Through request_scope.go it also covers the
// per-request store at those points, at RequestHeader, PreRequest,
// ResponseReceived, and ResponseStreaming, and in the profile handler.
//
// Datalayer extractors stay outside it: they write through
// Endpoint.GetAttributes() directly rather than through a scoped endpoint.
// Fairness policies do too: they reach the request through queue items rather
// than a parameter.

package datalayer

import (
	"fmt"
	"maps"
	"sync"
	"sync/atomic"

	"github.com/go-logr/logr"

	"github.com/llm-d/llm-d-router/pkg/common/observability/logging"
	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	fwkplugin "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/plugin"
	fwksched "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/scheduling"
	"github.com/llm-d/llm-d-router/pkg/epp/metrics"
)

// Violations records what a plugin did outside its declarations during one
// extension-point invocation. The scoped request and every endpoint wrapper
// produced by a single call share one instance, so a plugin that reaches for the
// same undeclared key on each of a hundred candidates is reported once rather
// than a hundred times.
//
// The lock is taken only on the rejection path. A conforming plugin never
// touches it, so confinement costs an allowed access nothing beyond the map
// lookup.
type Violations struct {
	mu           sync.Mutex
	write        error
	readReported bool
}

// Write returns the first write rejected during the invocation, or nil when the
// plugin stayed inside its declarations. Extension points that can fail a
// request turn this into an error; those without an error channel ignore it.
func (v *Violations) Write() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.write
}

// ScopedEndpoint wraps a scheduling.Endpoint and confines attribute access to a
// plugin's declared keys. Writes outside Produces() are dropped and recorded;
// reads outside Consumes() (plus the plugin's own Produces(), since a producer
// may read back what it wrote) resolve as absent.
//
// Reads resolve as absent rather than failing because the read paths -- Filter,
// Score -- have no error channel, and every consumer already handles a missing
// optional attribute. Writes have one: a producer's violation is surfaced
// through Violations.Write and turned into an error by the caller that ran it.
//
// Either way the rejection increments a counter, so an extension point that
// cannot fail the request still makes a misdeclared plugin visible in
// production rather than leaving it to log verbosity.
type ScopedEndpoint struct {
	inner fwksched.Endpoint
	scope *invocationScope
	// index and generation pack into the word the index alone used to
	// occupy, so stamping the generation does not grow the wrapper: the
	// buffer rewrites every wrapper on every call, and a wider wrapper
	// measurably slows that rewrite at large candidate counts.
	index int32
	// generation is the ScopeBuffer call that produced this wrapper, or 0
	// for a wrapper from the allocating Scope path. ScopeBuffer reuses one
	// embedded scope across calls, so the scope pointer alone cannot tell a
	// wrapper from the current call from one an earlier call left behind;
	// Owns compares the generation. A buffer is per-request and scopes once
	// per plugin invocation, so 32 bits cannot wrap within a request.
	generation uint32
}

// invocationScope is the confinement state shared by the scoped request and
// every ScopedEndpoint of one plugin invocation. Embedding Violations inline
// avoids separate allocations for endpoint scope, request scope, and violations.
//
// A ScopeBuffer reuses its embedded scope for the next invocation, so every
// field a retained handle could still reach is safe to touch while the buffer
// moves on: spec and generation are atomic, and typedName, extensionPoint,
// logger, and the violation state are guarded by violations.mu, which
// initScope and reject both hold. A wrapper or scoped-request copy whose
// generation no longer matches the scope's fails closed instead of inheriting
// the next plugin's declarations or polluting its violations.
type invocationScope struct {
	spec       atomic.Pointer[scopeSpec]
	generation atomic.Uint64
	// Guarded by violations.mu.
	typedName      fwkplugin.TypedName
	extensionPoint string
	logger         logr.Logger
	violations     Violations
}

// active reports whether generation is the scope's current invocation. The
// allocating paths leave both at zero; a ScopeBuffer stamps each call.
func (s *invocationScope) active(generation uint64) bool {
	return s.generation.Load() == generation
}

// checkPut and checkGet report whether key is allowed for the invocation
// stamped with generation, and whether that invocation is still current. The
// spec loads before the generation check: initScope moves the generation
// before publishing the next spec, so a spec from a later invocation is
// always paired with a stale generation and the handle fails closed instead
// of inheriting the next plugin's declarations.
func (s *invocationScope) checkPut(key fwkplugin.DataKey, generation uint64) (allowed, active bool) {
	spec := s.spec.Load()
	if !s.active(generation) {
		return false, false
	}
	if spec == nil {
		return false, true
	}
	if keys := spec.allowedPutKeys; keys != nil {
		for _, allowed := range keys {
			if allowed == key {
				return true, true
			}
		}
		return false, true
	}
	_, ok := spec.allowedPut[key]
	return ok, true
}

func (s *invocationScope) checkGet(key fwkplugin.DataKey, generation uint64) (allowed, active bool) {
	spec := s.spec.Load()
	if !s.active(generation) {
		return false, false
	}
	if spec == nil {
		return false, true
	}
	if keys := spec.allowedGetKeys; keys != nil {
		for _, allowed := range keys {
			if allowed == key {
				return true, true
			}
		}
		return false, true
	}
	_, ok := spec.allowedGet[key]
	return ok, true
}

var (
	_ fwksched.Endpoint       = &ScopedEndpoint{}
	_ fwksched.AttributeScope = (*invocationScope)(nil)
)

func (e *ScopedEndpoint) GetMetadata() *fwkdl.EndpointMetadata { return e.inner.GetMetadata() }
func (e *ScopedEndpoint) GetMetrics() *fwkdl.Metrics           { return e.inner.GetMetrics() }
func (e *ScopedEndpoint) String() string                       { return e.inner.String() }

// Index returns the endpoint's position in the slice passed to Scope or
// ScopeInvocation, allowing callers such as the scheduler to accumulate scores
// by index without map lookups.
func (e *ScopedEndpoint) Index() int { return int(e.index) }

// Unwrap returns the underlying endpoint. Callers hand plugin results back to
// the framework unwrapped so endpoint identity -- which the scheduler relies on
// to key score maps -- survives the round trip.
func (e *ScopedEndpoint) Unwrap() fwksched.Endpoint { return e.inner }

func (e *ScopedEndpoint) Put(key fwkplugin.DataKey, value fwkdl.Cloneable) {
	allowed, active := e.scope.checkPut(key, uint64(e.generation))
	if !active {
		return
	}
	if !allowed {
		e.scope.reject(metrics.DataScopeAccessWrite, key, uint64(e.generation),
			"wrote undeclared DataKey %q; add it to Produces()")
		return
	}
	e.inner.Put(key, value)
}

func (e *ScopedEndpoint) Get(key fwkplugin.DataKey) (fwkdl.Cloneable, bool) {
	allowed, active := e.scope.checkGet(key, uint64(e.generation))
	if !active {
		return nil, false
	}
	if !allowed {
		e.scope.reject(metrics.DataScopeAccessRead, key, uint64(e.generation),
			"read undeclared DataKey %q; add it to Consumes()")
		return nil, false
	}
	return e.inner.Get(key)
}

// Peek returns an uncloned attribute view when key is allowed and the wrapped
// endpoint supports Peek. Callers must not mutate the result. Falls back to
// Get otherwise.
func (e *ScopedEndpoint) Peek(key fwkplugin.DataKey) (fwkdl.Cloneable, bool) {
	allowed, active := e.scope.checkGet(key, uint64(e.generation))
	if !active {
		return nil, false
	}
	if !allowed {
		e.scope.reject(metrics.DataScopeAccessRead, key, uint64(e.generation),
			"read undeclared DataKey %q; add it to Consumes()")
		return nil, false
	}
	type peeker interface {
		Peek(fwkplugin.DataKey) (fwkdl.Cloneable, bool)
	}
	if p, ok := e.inner.(peeker); ok {
		return p.Peek(key)
	}
	return e.inner.Get(key)
}

// reject counts the violation and logs it. The first offence of each kind in an
// invocation is logged at Error, the rest at DEBUG: a plugin that misreaches on
// every candidate endpoint would otherwise emit one error line per endpoint per
// request.
// reject records and logs one rejected access. detail is the message after
// the plugin name, with one %q verb for key. The attribution fields are read
// and the violation recorded under violations.mu, the same lock initScope
// holds while it rewrites them for the next invocation, so a handle retained
// past its invocation cannot race the buffer's next call.
func (s *invocationScope) reject(access string, key fwkplugin.DataKey, generation uint64, detail string) {
	s.violations.mu.Lock()
	if !s.active(generation) {
		// The invocation moved on between the check and this lock; the
		// attribution fields and violations now belong to a later
		// invocation, so record nothing, as for any stale access.
		s.violations.mu.Unlock()
		return
	}
	typedName, extensionPoint, logger := s.typedName, s.extensionPoint, s.logger
	err := fmt.Errorf("plugin %q "+detail, typedName.String(), key)
	first := false
	if access == metrics.DataScopeAccessWrite {
		if s.violations.write == nil {
			s.violations.write = err
			first = true
		}
	} else if !s.violations.readReported {
		s.violations.readReported = true
		first = true
	}
	s.violations.mu.Unlock()

	metrics.RecordPluginDataScopeViolation(extensionPoint, typedName.Type, typedName.Name, access)
	if first {
		logger.Error(err, "Rejected access outside the plugin's declared keys",
			"extensionPoint", extensionPoint, "access", access)
		return
	}
	logger.V(logging.DEBUG).Info("Rejected access outside the plugin's declared keys",
		"extensionPoint", extensionPoint, "access", access, "error", err.Error())
}

// Keys returns only the declared keys that are present, so enumeration cannot
// be used to discover an attribute the plugin may not read.
func (e *ScopedEndpoint) Keys() []fwkplugin.DataKey {
	if !e.scope.active(uint64(e.generation)) {
		return nil
	}
	var keys []fwkplugin.DataKey
	for _, key := range e.inner.Keys() {
		if allowed, _ := e.scope.checkGet(key, uint64(e.generation)); allowed {
			keys = append(keys, key)
		}
	}
	return keys
}

// Clone returns a copy holding only the declared keys, so cloning cannot be
// used to read around the scope.
func (e *ScopedEndpoint) Clone() fwkdl.AttributeMap {
	clone := fwkdl.NewAttributes()
	for _, key := range e.Keys() {
		if value, ok := e.inner.Get(key); ok {
			clone.Put(key, value)
		}
	}
	return clone
}

// scopeSpec holds the allowed-key sets derived from a plugin's declarations.
// The maps are shared read-only by every ScopedEndpoint wrapper across all
// invocations.
type scopeSpec struct {
	allowedPut map[fwkplugin.DataKey]struct{}
	allowedGet map[fwkplugin.DataKey]struct{}
	// allowedPutKeys and allowedGetKeys hold the same sets as slices when
	// they are small, which declarations almost always are: scanning a
	// few DataKeys is cheaper than hashing the two-string key for a map
	// lookup on every candidate endpoint. Nil when the set is large
	// enough that the map wins; an empty non-nil slice is a plugin that
	// declares nothing.
	allowedPutKeys []fwkplugin.DataKey
	allowedGetKeys []fwkplugin.DataKey
}

// smallScopeKeys is the largest declared set checked by linear scan
// instead of map lookup.
const smallScopeKeys = 8

func scopeKeys(set map[fwkplugin.DataKey]struct{}) []fwkplugin.DataKey {
	if len(set) > smallScopeKeys {
		return nil
	}
	keys := make([]fwkplugin.DataKey, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	return keys
}

// scopeSpecs maps a plugin's TypedName to the spec derived from its
// declarations. RegisterScopeSpecs publishes a copy-on-write snapshot at
// startup so hot-path lookups read lock-free without allocating a name string.
var (
	scopeSpecsWriteMu sync.Mutex
	scopeSpecs        atomic.Pointer[map[fwkplugin.TypedName]*scopeSpec]

	// unregisteredReported dedups the error log for plugins missing from
	// scopeSpecs, which Scope would otherwise emit on every invocation.
	unregisteredReported sync.Map // fwkplugin.TypedName -> struct{}
)

// RegisterScopeSpecs derives the allowed-key sets from each plugin's
// Produces() and Consumes() declarations and stores them for Scope to look up.
// Declarations are fixed at plugin construction, so the sets are derived once
// here rather than on every Scope invocation. Call it after all plugins are
// instantiated; registering a typed name again replaces its spec.
func RegisterScopeSpecs(plugins []fwkplugin.Plugin) {
	if len(plugins) == 0 {
		return
	}
	scopeSpecsWriteMu.Lock()
	defer scopeSpecsWriteMu.Unlock()

	var next map[fwkplugin.TypedName]*scopeSpec
	if cur := scopeSpecs.Load(); cur != nil {
		next = make(map[fwkplugin.TypedName]*scopeSpec, len(*cur)+len(plugins))
		maps.Copy(next, *cur)
	} else {
		next = make(map[fwkplugin.TypedName]*scopeSpec, len(plugins))
	}
	for _, p := range plugins {
		next[p.TypedName()] = buildScopeSpec(p)
	}
	scopeSpecs.Store(&next)
}

func buildScopeSpec(plugin fwkplugin.Plugin) *scopeSpec {
	produces := map[fwkplugin.DataKey]any{}
	if producer, ok := plugin.(fwkplugin.ProducerPlugin); ok {
		produces = producer.Produces()
	}
	spec := &scopeSpec{
		allowedPut: make(map[fwkplugin.DataKey]struct{}, len(produces)),
		allowedGet: make(map[fwkplugin.DataKey]struct{}, len(produces)),
	}
	for key := range produces {
		spec.allowedPut[key] = struct{}{}
		// A producer may read back its own output.
		spec.allowedGet[key] = struct{}{}
	}
	if consumer, ok := plugin.(fwkplugin.ConsumerPlugin); ok {
		deps := consumer.Consumes()
		for key := range deps.Required {
			spec.allowedGet[key] = struct{}{}
		}
		for key := range deps.Optional {
			spec.allowedGet[key] = struct{}{}
		}
	}
	spec.allowedPutKeys = scopeKeys(spec.allowedPut)
	spec.allowedGetKeys = scopeKeys(spec.allowedGet)
	return spec
}

// scopeSpecFor returns the registered spec for a plugin, deriving and caching
// one from its own declarations when startup registration missed it. The
// declarations are fixed at construction, so a derived spec is the one
// RegisterScopeSpecs would have stored; the miss is a wiring bug worth an error
// log, reported once per typed name, but not a reason to cut a plugin off from
// the data it declared.
func scopeSpecFor(logger logr.Logger, p fwkplugin.Plugin, typedName fwkplugin.TypedName) *scopeSpec {
	if cur := scopeSpecs.Load(); cur != nil {
		if spec, ok := (*cur)[typedName]; ok {
			return spec
		}
	}

	spec := buildScopeSpec(p)
	scopeSpecsWriteMu.Lock()
	cur := scopeSpecs.Load()
	var next map[fwkplugin.TypedName]*scopeSpec
	if cur != nil {
		if existing, ok := (*cur)[typedName]; ok {
			scopeSpecsWriteMu.Unlock()
			return existing
		}
		next = make(map[fwkplugin.TypedName]*scopeSpec, len(*cur)+1)
		maps.Copy(next, *cur)
	} else {
		next = make(map[fwkplugin.TypedName]*scopeSpec, 1)
	}
	next[typedName] = spec
	scopeSpecs.Store(&next)
	scopeSpecsWriteMu.Unlock()

	if _, reported := unregisteredReported.LoadOrStore(typedName, struct{}{}); !reported {
		logger.Error(fmt.Errorf("plugin %q has no registered scope spec; pass it to RegisterScopeSpecs", typedName.String()),
			"Deriving a plugin's scope from its declarations")
	}
	return spec
}

func newInvocationScope(logger logr.Logger, extensionPoint string, p fwkplugin.Plugin) *invocationScope {
	typedName := p.TypedName()
	scope := &invocationScope{
		typedName:      typedName,
		extensionPoint: extensionPoint,
		logger:         logger,
	}
	scope.spec.Store(scopeSpecFor(logger, p, typedName))
	return scope
}

// ScopeBuffer reuses ScopedEndpoint wrappers and endpoint slices across
// sequential plugin invocations within one request. Do not use a buffer
// concurrently.
//
// The next Scope or ScopeInvocation call on the buffer overwrites the returned
// slice, every ScopedEndpoint wrapper in it, and the Violations in place: the
// scope lives inside the buffer, so a warmed buffer scopes endpoints without
// allocating it. The scoped request is a fresh copy per ScopeInvocation, so
// retaining its pointer cannot alias a later invocation; attribute access
// through a retained copy fails closed once the buffer moves on.
// Framework callers and plugins must not retain a scoped endpoint, the
// returned slice, or the Violations past the current invocation. The next
// Unscope call reuses the slice that Unscope returns, so callers must not
// retain it past that call.
//
// A caller that may abandon the goroutine running the plugin, as the
// data-producer timeout path does, must use ScopeInvocationDetached instead:
// resetting or reusing the buffer would otherwise overwrite the scope under
// the abandoned producer, widening or clearing its confinement and merging
// its violations into the next invocation. Reset a buffer with Reset, not by
// assigning a zero ScopeBuffer: assignment zeroes the generation counter, so
// a copy retained from an earlier call would match the generation again once
// the reused buffer counts back up to it and would inherit that call's
// declarations instead of failing closed.
type ScopeBuffer struct {
	wrappers  []ScopedEndpoint
	scoped    []fwksched.Endpoint
	unscoped  []fwksched.Endpoint
	lastScope *invocationScope
	// scope backs the sequential Scope and ScopeInvocation calls. generation
	// counts buffer calls so Owns can reject a wrapper an earlier call left
	// pointing at the same embedded scope.
	scope      invocationScope
	generation uint32
}

// initScope points the buffer's embedded scope at the plugin's declarations
// and clears the previous invocation's violations. The generation moves first
// so a wrapper retained from the previous call fails closed from this point
// on; the attribution fields and violation state are then rewritten under
// violations.mu, which reject and Violations.Write also hold, and the spec is
// published atomically. Fields are assigned one by one rather than by struct
// assignment so the Violations mutex is never copied.
func (b *ScopeBuffer) initScope(logger logr.Logger, extensionPoint string, p fwkplugin.Plugin) *invocationScope {
	typedName := p.TypedName()
	spec := scopeSpecFor(logger, p, typedName)
	b.generation++
	b.scope.generation.Store(uint64(b.generation))
	b.scope.violations.mu.Lock()
	b.scope.typedName = typedName
	b.scope.extensionPoint = extensionPoint
	b.scope.logger = logger
	b.scope.violations.write = nil
	b.scope.violations.readReported = false
	b.scope.spec.Store(spec)
	b.scope.violations.mu.Unlock()
	return &b.scope
}

func (b *ScopeBuffer) scopeEndpoints(scope *invocationScope, endpoints []fwksched.Endpoint) []fwksched.Endpoint {
	b.lastScope = scope
	n := len(endpoints)
	if cap(b.wrappers) < n {
		b.wrappers = make([]ScopedEndpoint, n)
		b.scoped = make([]fwksched.Endpoint, n)
	} else {
		b.wrappers = b.wrappers[:n]
		b.scoped = b.scoped[:n]
	}
	for i, endpoint := range endpoints {
		b.wrappers[i] = ScopedEndpoint{inner: endpoint, scope: scope, index: int32(i), generation: b.generation}
		b.scoped[i] = &b.wrappers[i]
	}
	return b.scoped
}

// Scope confines endpoints to the plugin's declarations and reuses the
// buffer's backing slices and embedded scope.
func (b *ScopeBuffer) Scope(logger logr.Logger, extensionPoint string, p fwkplugin.Plugin, endpoints []fwksched.Endpoint) ([]fwksched.Endpoint, *Violations) {
	scope := b.initScope(logger, extensionPoint, p)
	return b.scopeEndpoints(scope, endpoints), &scope.violations
}

// ScopeInvocation confines request and endpoint attributes under one
// Violations and reuses the buffer's backing slices and embedded scope. The
// scoped request is a fresh copy, so a retained pointer keeps its own
// generation and fails closed after the next call instead of aliasing it.
// The plugin must finish before the buffer's next call; use
// ScopeInvocationDetached when it may not.
func (b *ScopeBuffer) ScopeInvocation(logger logr.Logger, extensionPoint string, p fwkplugin.Plugin,
	request *fwksched.InferenceRequest, endpoints []fwksched.Endpoint,
) (*fwksched.InferenceRequest, []fwksched.Endpoint, *Violations) {
	scope := b.initScope(logger, extensionPoint, p)
	var scopedReq *fwksched.InferenceRequest
	if request != nil {
		scopedReq = request.WithAttributeScope(scope, uint64(b.generation))
	}
	return scopedReq, b.scopeEndpoints(scope, endpoints), &scope.violations
}

// ScopeInvocationDetached is ScopeInvocation for a caller that may abandon
// the goroutine running the plugin and then reset or drop the buffer, as the
// data-producer timeout path does. The scope and scoped request are heap
// allocated for this invocation, so resetting the buffer cannot overwrite
// them under the abandoned producer. The endpoint wrappers still come from
// the buffer's slices, so the caller must reset or drop the buffer before
// any further use rather than scope another invocation into it while the
// abandoned producer may still read its wrappers.
func (b *ScopeBuffer) ScopeInvocationDetached(logger logr.Logger, extensionPoint string, p fwkplugin.Plugin,
	request *fwksched.InferenceRequest, endpoints []fwksched.Endpoint,
) (*fwksched.InferenceRequest, []fwksched.Endpoint, *Violations) {
	scope := newInvocationScope(logger, extensionPoint, p)
	b.generation++
	scope.generation.Store(uint64(b.generation))
	// The embedded scope's generation moves too, so a request or wrapper
	// copy retained from the previous sequential invocation fails closed
	// during the detached call instead of staying active under it.
	b.scope.generation.Store(uint64(b.generation))
	var scopedReq *fwksched.InferenceRequest
	if request != nil {
		scopedReq = request.WithAttributeScope(scope, uint64(b.generation))
	}
	return scopedReq, b.scopeEndpoints(scope, endpoints), &scope.violations
}

// Reset drops the buffer's slices and clears its embedded scope so the
// buffer can be reused after an invocation whose goroutine may have been
// abandoned. The generation counter keeps increasing rather than returning
// to zero, so a wrapper or scoped-request copy retained from an earlier
// call stays fail-closed after reuse. A detached invocation's heap scope is
// not touched, so an abandoned producer keeps its confinement; dropping the
// wrapper slice means reuse allocates fresh wrappers instead of overwriting
// the ones the abandoned producer may still hold.
func (b *ScopeBuffer) Reset() {
	b.wrappers = nil
	b.scoped = nil
	b.unscoped = nil
	b.lastScope = nil
	b.generation++
	b.scope.generation.Store(uint64(b.generation))
	b.scope.violations.mu.Lock()
	b.scope.typedName = fwkplugin.TypedName{}
	b.scope.extensionPoint = ""
	b.scope.logger = logr.Discard()
	b.scope.violations.write = nil
	b.scope.violations.readReported = false
	b.scope.spec.Store(nil)
	b.scope.violations.mu.Unlock()
}

// Unscope restores the underlying endpoints into the buffer's reusable
// unscoped slice. The next Unscope call on the buffer overwrites the returned
// slice, so callers must not retain it past that call. The unscoped slice uses
// a separate backing array from scoped, so the input slice may alias the last
// scoped slice.
func (b *ScopeBuffer) Unscope(endpoints []fwksched.Endpoint) []fwksched.Endpoint {
	n := len(endpoints)
	if cap(b.unscoped) < n {
		b.unscoped = make([]fwksched.Endpoint, n)
	} else {
		b.unscoped = b.unscoped[:n]
	}
	for i, endpoint := range endpoints {
		b.unscoped[i] = UnscopeEndpoint(endpoint)
	}
	return b.unscoped
}

// Owns reports whether se belongs to the most recent Scope, ScopeInvocation,
// or ScopeInvocationDetached call on this buffer.
func (b *ScopeBuffer) Owns(se *ScopedEndpoint) bool {
	return se != nil && b.lastScope != nil && se.scope == b.lastScope && se.generation == b.generation
}

// Scope confines endpoints to what plugin declares. extensionPoint labels the
// violation counter, so a misdeclared plugin is attributable to the point that
// ran it. The returned Violations accumulates what the plugin did outside its
// declarations, for callers whose extension point can report it.
//
// A plugin that declares nothing reaches nothing: an absent declaration is a
// statement that the plugin exchanges no data, not a request to be exempt.
//
// The allowed-key sets come from the registry populated by RegisterScopeSpecs
// at startup, treating Produces() and Consumes() as immutable after
// construction. A plugin missing from the registry has its spec derived from
// its own declarations on first use.
func Scope(logger logr.Logger, extensionPoint string, plugin fwkplugin.Plugin, endpoints []fwksched.Endpoint) ([]fwksched.Endpoint, *Violations) {
	scope := newInvocationScope(logger, extensionPoint, plugin)
	return wrapEndpoints(scope, endpoints), &scope.violations
}

func wrapEndpoints(scope *invocationScope, endpoints []fwksched.Endpoint) []fwksched.Endpoint {
	// One backing array rather than an allocation per endpoint: this runs for
	// every filter and scorer on every request, over the whole candidate set.
	wrappers := make([]ScopedEndpoint, len(endpoints))
	scoped := make([]fwksched.Endpoint, len(endpoints))
	for i, endpoint := range endpoints {
		wrappers[i] = ScopedEndpoint{inner: endpoint, scope: scope, index: int32(i)}
		scoped[i] = &wrappers[i]
	}
	return scoped
}

// Unscope restores the underlying endpoints of a plugin's result.
func Unscope(endpoints []fwksched.Endpoint) []fwksched.Endpoint {
	unscoped := make([]fwksched.Endpoint, len(endpoints))
	for i, endpoint := range endpoints {
		unscoped[i] = UnscopeEndpoint(endpoint)
	}
	return unscoped
}

// UnscopeEndpoint returns the underlying endpoint of one key of a scorer's
// result. The scheduler sums scores across scorers in a map keyed by endpoint,
// so a wrapper left in a key would split one endpoint's score into several
// entries. Unwrapping each key as it is summed avoids building a rekeyed copy of
// every scorer's result.
func UnscopeEndpoint(endpoint fwksched.Endpoint) fwksched.Endpoint {
	switch e := endpoint.(type) {
	case *ScopedEndpoint:
		return e.inner
	case *fwksched.ScoredEndpoint:
		// A picker can return a copy of a candidate it was given.
		if scoped, ok := e.Endpoint.(*ScopedEndpoint); ok {
			return &fwksched.ScoredEndpoint{Endpoint: scoped.inner, Score: e.Score}
		}
	}
	return endpoint
}
