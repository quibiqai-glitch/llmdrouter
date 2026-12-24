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
// Package weightedfairshare implements a fairness policy that shares a priority band between
// flows in proportion to operator-configured weights.
package weightedfairshare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	compbasemetrics "k8s.io/component-base/metrics"

	metricsutil "github.com/llm-d/llm-d-router/pkg/common/observability/metrics"
	reqcommon "github.com/llm-d/llm-d-router/pkg/common/request"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/common/duration"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/interface/flowcontrol"
	fwkplugin "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/plugin"
	fwkrh "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/requesthandling"
	fwksched "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/scheduling"
	eppmetrics "github.com/llm-d/llm-d-router/pkg/epp/metrics"
)

// WeightedFairShareFairnessPolicyType is the registration type for this policy.
const WeightedFairShareFairnessPolicyType = "weighted-fair-share-fairness-policy"

// Config is the JSON parameters block for the policy.
type Config struct {
	IdleTTLSeconds float64 `json:"idleTtlSeconds,omitempty"`
	SweepSeconds   float64 `json:"sweepSeconds,omitempty"`

	// FlowWeights maps fairness ID to weight. Requests carry no weight.
	FlowWeights map[string]float64 `json:"flowWeights,omitempty"`

	// DefaultFlowWeight applies to any fairness ID absent from FlowWeights.
	DefaultFlowWeight float64 `json:"defaultFlowWeight,omitempty"`

	// Cost of a completed request, the quantity whose share follows the weights:
	//
	//	cost = CostPerRequest + CostPerInputToken*promptTokens + CostPerOutputToken*completionTokens
	CostPerRequest     float64 `json:"costPerRequest,omitempty"`
	CostPerInputToken  float64 `json:"costPerInputToken,omitempty"`
	CostPerOutputToken float64 `json:"costPerOutputToken,omitempty"`
}

// DefaultConfig returns the configuration used when no parameters are supplied.
func DefaultConfig() Config {
	return Config{
		IdleTTLSeconds:     3600,
		SweepSeconds:       300,
		DefaultFlowWeight:  1,
		CostPerRequest:     0,
		CostPerInputToken:  1,
		CostPerOutputToken: 2,
	}
}

// pruneDurations returns the idle TTL and sweep interval. A zero TTL turns
// pruning off.
func (c Config) pruneDurations() (idleTTL, sweep time.Duration, err error) {
	return duration.TTLAndSweep("idleTtlSeconds", c.IdleTTLSeconds, "sweepSeconds", c.SweepSeconds)
}

func (c Config) validate() error {
	switch {
	case c.CostPerRequest < 0:
		return fmt.Errorf("costPerRequest must be >= 0, got %v", c.CostPerRequest)
	case c.CostPerInputToken < 0:
		return fmt.Errorf("costPerInputToken must be >= 0, got %v", c.CostPerInputToken)
	case c.CostPerOutputToken < 0:
		return fmt.Errorf("costPerOutputToken must be >= 0, got %v", c.CostPerOutputToken)
	case c.CostPerRequest == 0 && c.CostPerInputToken == 0 && c.CostPerOutputToken == 0:
		return errors.New("cost coefficients cannot all be zero")
	case c.DefaultFlowWeight <= 0:
		return fmt.Errorf("defaultFlowWeight must be > 0, got %v", c.DefaultFlowWeight)
	}
	for id, w := range c.FlowWeights {
		if w <= 0 {
			return fmt.Errorf("flowWeights[%q]: weight must be > 0, got %v", id, w)
		}
	}
	return nil
}

var (
	_ flowcontrol.FairnessPolicy        = &weightedFairShare{}
	_ fwkrh.ResponseBodyProcessor       = &weightedFairShare{}
	_ fwkrh.ResponseBodyEndOfStreamOnly = &weightedFairShare{}
)

type weightedFairShare struct {
	name string
	cfg  Config

	idleTTL time.Duration // zero turns pruning off
	sweep   time.Duration

	// Keyed by FlowKey, so a tenant's flows at different priorities are accounted separately.
	state sync.Map // flowcontrol.FlowKey -> *flowState

	// Keyed by band priority and kept here rather than in the band's PolicyState, so the floor
	// lives as long as the flow state it is compared with. A band that is removed and provisioned
	// again gets a new PolicyState, while its flows keep their virtual service until the idle TTL.
	floors sync.Map // int -> *minVirtualService

	// Unix-nano time the last idle sweep started, spawned from Pick.
	lastSweep atomic.Int64

	// True while a background idle sweep is running, so sweeps never overlap.
	pruning atomic.Bool

	// Serializes per-flow gauge publish/delete against state creation and
	// prune-delete, so a sweep cannot delete a returning flow's recreated
	// series and a delayed publish cannot recreate a pruned flow's series.
	// Taken on creation, on a raised Pick, on every completion, and per
	// expired entry in a sweep; never to rank an existing live flow.
	gaugeMu sync.Mutex

	// Per-instance so that several instances can share one registry.
	vserviceGauge *prometheus.GaugeVec
	weightGauge   *prometheus.GaugeVec
}

// WeightedFairShareFairnessPolicyFactory constructs the policy from its parameters block.
func WeightedFairShareFairnessPolicyFactory(
	name string,
	parameters *json.Decoder,
	handle fwkplugin.Handle,
) (fwkplugin.Plugin, error) {
	cfg := DefaultConfig()
	if parameters != nil {
		if err := parameters.Decode(&cfg); err != nil {
			return nil, fmt.Errorf("invalid config for %s plugin %q: %w", WeightedFairShareFairnessPolicyType, name, err)
		}
	}
	idleTTL, sweep, err := cfg.pruneDurations()
	if err != nil {
		return nil, fmt.Errorf("%s plugin %q: %w", WeightedFairShareFairnessPolicyType, name, err)
	}
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("%s plugin %q: %w", WeightedFairShareFairnessPolicyType, name, err)
	}
	if name == "" {
		name = WeightedFairShareFairnessPolicyType
	}

	vservice, weight := newCollectors(name)
	if handle != nil {
		if reg := handle.Metrics(); reg != nil {
			for _, c := range []prometheus.Collector{vservice, weight} {
				if err := reg.Register(c); err != nil {
					return nil, fmt.Errorf("%s plugin %q: registering metrics: %w",
						WeightedFairShareFairnessPolicyType, name, err)
				}
			}
		}
	}
	// A fairness ID the operator gave a weight keeps its own metric label after the label cap fills.
	for id := range cfg.FlowWeights {
		metricsutil.PinFairnessID(id)
	}
	return &weightedFairShare{
		name:          name,
		cfg:           cfg,
		idleTTL:       idleTTL,
		sweep:         sweep,
		vserviceGauge: vservice,
		weightGauge:   weight,
	}, nil
}

func (p *weightedFairShare) TypedName() fwkplugin.TypedName {
	return fwkplugin.TypedName{Type: WeightedFairShareFairnessPolicyType, Name: p.name}
}

// minVirtualService is the virtual service of the flow a band last picked. It never decreases.
type minVirtualService struct {
	mu             sync.Mutex
	virtualService float64
}

// NewState returns nil: the band's minVirtualService is kept by the policy, keyed by priority.
func (p *weightedFairShare) NewState(_ context.Context) any { return nil }

func (p *weightedFairShare) floorFor(priority int) *minVirtualService {
	if v, ok := p.floors.Load(priority); ok {
		if floor, ok := v.(*minVirtualService); ok {
			return floor
		}
	}
	candidate := &minVirtualService{}
	actual, _ := p.floors.LoadOrStore(priority, candidate)
	if floor, ok := actual.(*minVirtualService); ok {
		return floor
	}
	return candidate
}

// Pick serves the flow with the smallest virtual service (charged cost divided by weight), with
// head wait as the tie-break. Candidates below the band's minVirtualService are first raised to
// it, so a flow that was idle or is new gets no credit for the time it was absent.
func (p *weightedFairShare) Pick(
	_ context.Context,
	band flowcontrol.PriorityBandAccessor,
) (flowcontrol.FlowQueueAccessor, error) {
	if band == nil {
		return nil, nil //nolint:nilnil
	}
	minVS := p.floorFor(band.Priority())
	minVS.mu.Lock()
	defer minVS.mu.Unlock()

	now := time.Now()
	var best flowcontrol.FlowQueueAccessor
	bestVS, bestWait := math.Inf(1), time.Duration(math.MinInt64)

	band.IterateQueues(func(queue flowcontrol.FlowQueueAccessor) bool {
		if queue == nil || queue.Len() == 0 {
			return true
		}
		head := queue.Peek()
		if head == nil {
			return true
		}
		key := queue.FlowKey()
		vs, raised, st := p.catchUpFlow(key, minVS.virtualService, now)
		if raised {
			p.publishVService(key, st, vs)
		}

		wait := now.Sub(head.EnqueueTime())
		if vs < bestVS || (vs == bestVS && wait > bestWait) {
			best, bestVS, bestWait = queue, vs, wait
		}
		return true
	})

	p.maybePrune(now)
	if best != nil {
		minVS.virtualService = max(minVS.virtualService, bestVS)
	}
	return best, nil
}

// ResponseBodyEndOfStreamOnly implements fwkrh.ResponseBodyEndOfStreamOnly.
func (p *weightedFairShare) ResponseBodyEndOfStreamOnly() bool {
	return true
}

// ResponseBody charges the flow for a completed request.
func (p *weightedFairShare) ResponseBody(
	_ context.Context,
	request *fwksched.InferenceRequest,
	response *fwkrh.Response,
	_ *datalayer.EndpointMetadata,
) {
	if request == nil || response == nil || !response.EndOfStream {
		return
	}
	promptTokens, completionTokens := response.ChargedTokens(request.Body, request.RequestSizeBytes)
	cost := p.cfg.CostPerRequest +
		p.cfg.CostPerInputToken*float64(promptTokens) +
		p.cfg.CostPerOutputToken*float64(completionTokens)
	if cost == 0 {
		return
	}
	key := flowcontrol.FlowKey{ID: fairnessIDFor(request), Priority: request.Objectives.Priority}
	vs, st := p.chargeFlow(key, cost/p.weightFor(key), time.Now())
	p.publishVService(key, st, vs)
}

// flowState is one flow's virtual service; lastSeen drives idle pruning.
type flowState struct {
	mu             sync.Mutex
	virtualService float64
	lastSeen       time.Time
	// pruned is set by a sweep, under mu, once the flow is idle past the TTL.
	// From then on charge/catchUp refuse to mutate this state, so a flow
	// returning mid-sweep retries on a fresh state instead of having its
	// update land on a state the sweep is about to delete. Atomic so the
	// stateFor hot path can test it without taking mu a second time;
	// tryCharge/tryCatchUp still re-check it under mu, which is what makes
	// claim-vs-charge atomic.
	pruned atomic.Bool
}

// charge adds delta and returns the new virtual service.
func (s *flowState) charge(delta float64, now time.Time) float64 {
	vs, _ := s.tryCharge(delta, now)
	return vs
}

// tryCharge is charge, reporting false without mutating if a sweep has
// already claimed this state for pruning.
func (s *flowState) tryCharge(delta float64, now time.Time) (float64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pruned.Load() {
		return s.virtualService, false
	}
	s.virtualService += delta
	s.lastSeen = now
	return s.virtualService, true
}

// catchUp raises virtual service to at least minVS and returns it, and whether it was raised.
func (s *flowState) catchUp(minVS float64, now time.Time) (float64, bool) {
	vs, raised, _ := s.tryCatchUp(minVS, now)
	return vs, raised
}

// tryCatchUp is catchUp, reporting ok=false without mutating if a sweep has
// already claimed this state for pruning.
func (s *flowState) tryCatchUp(minVS float64, now time.Time) (vs float64, raised, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pruned.Load() {
		return s.virtualService, false, false
	}
	s.lastSeen = now
	if s.virtualService >= minVS {
		return s.virtualService, false, true
	}
	s.virtualService = minVS
	return minVS, true, true
}

func (s *flowState) isPruned() bool { return s.pruned.Load() }

// claimIfIdle atomically marks the state pruned if it has been untouched for
// longer than ttl at now, reporting whether the caller now owns its deletion.
// A zero timestamp is a freshly created entry Pick has not read yet.
func (s *flowState) claimIfIdle(now time.Time, ttl time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pruned.Load() || s.lastSeen.IsZero() || now.Sub(s.lastSeen) <= ttl {
		return false
	}
	s.pruned.Store(true)
	return true
}

// chargeFlow charges key's flow, retrying on a fresh state if a background
// sweep claimed the previous one between lookup and charge. The returned
// state identifies the generation charged, for publishVService.
func (p *weightedFairShare) chargeFlow(key flowcontrol.FlowKey, delta float64, now time.Time) (float64, *flowState) {
	for {
		st, ok := p.lookupState(key)
		if !ok {
			st = p.stateFor(key)
		}
		if vs, ok := st.tryCharge(delta, now); ok {
			return vs, st
		}
		// Claimed between lookup and charge; help it out and retry fresh.
		p.state.CompareAndDelete(key, st)
	}
}

// catchUpFlow is chargeFlow for catchUp.
func (p *weightedFairShare) catchUpFlow(key flowcontrol.FlowKey, minVS float64, now time.Time) (float64, bool, *flowState) {
	for {
		st, ok := p.lookupState(key)
		if !ok {
			st = p.stateFor(key)
		}
		if vs, raised, ok := st.tryCatchUp(minVS, now); ok {
			return vs, raised, st
		}
		p.state.CompareAndDelete(key, st)
	}
}

// lookupState returns key's current state without creating one.
func (p *weightedFairShare) lookupState(key flowcontrol.FlowKey) (*flowState, bool) {
	v, ok := p.state.Load(key)
	if !ok {
		return nil, false
	}
	st, ok := v.(*flowState)
	return st, ok
}

// publishVService sets key's virtual-service gauge only if st is unclaimed.
// A caller delayed past the TTL between charge and publish would otherwise
// recreate a deleted series or overwrite a fresh generation's value. The
// pruned check is sufficient identity: a state leaves the map only after a
// claim (deleteClaimed and the stateFor help-delete both follow claimIfIdle),
// so an unclaimed st is still current. gaugeMu makes the check atomic
// against prune-delete and creation publish.
func (p *weightedFairShare) publishVService(key flowcontrol.FlowKey, st *flowState, vs float64) {
	p.gaugeMu.Lock()
	defer p.gaugeMu.Unlock()
	if !st.isPruned() {
		setFlowGauge(p.vserviceGauge, key, vs)
	}
}

func (p *weightedFairShare) stateFor(key flowcontrol.FlowKey) *flowState {
	for {
		if v, ok := p.state.Load(key); ok {
			if st, ok := v.(*flowState); ok {
				if !st.isPruned() {
					return st
				}
				// Claimed by a sweep; help it out of the map and retry so
				// the caller gets a live state. The sweep deletes the
				// gauges only if it wins this same compare-and-delete
				// under gaugeMu, so it cannot delete the series the
				// fresh state below is about to publish.
				p.state.CompareAndDelete(key, st)
				continue
			}
		}
		candidate := &flowState{}
		p.gaugeMu.Lock()
		actual, loaded := p.state.LoadOrStore(key, candidate)
		st, ok := actual.(*flowState)
		if ok && !loaded {
			// The weight is fixed for the policy's lifetime, so it is published once per flow.
			setFlowGauge(p.weightGauge, key, p.weightFor(key))
			setFlowGauge(p.vserviceGauge, key, 0)
		}
		p.gaugeMu.Unlock()
		if !ok {
			return candidate
		}
		if !st.isPruned() {
			return st
		}
		p.state.CompareAndDelete(key, st)
	}
}

// weightFor looks up the weight by fairness ID only, so it is the same at every priority.
func (p *weightedFairShare) weightFor(key flowcontrol.FlowKey) float64 {
	if w, ok := p.cfg.FlowWeights[key.ID]; ok && w > 0 {
		return w
	}
	return p.cfg.DefaultFlowWeight
}

// maybePrune spawns an idle sweep in the background at most once per
// sweepSeconds (spawn decisions, not sweep starts: a delayed goroutine
// still blocks overlap via pruning), so a sweep never stalls Pick.
func (p *weightedFairShare) maybePrune(now time.Time) {
	if p.idleTTL <= 0 {
		return
	}
	last := p.lastSweep.Load()
	if last != 0 && now.UnixNano()-last < int64(p.sweep) {
		return
	}
	// Claim the sweep slot before the interval: if a sweep is still running,
	// this interval is not consumed, so the next Pick after it finishes
	// retries at once instead of waiting a further sweepSeconds.
	if !p.pruning.CompareAndSwap(false, true) {
		return
	}
	if !p.lastSweep.CompareAndSwap(last, now.UnixNano()) {
		p.pruning.Store(false)
		return // another caller owns this interval
	}
	go func() {
		defer p.pruning.Store(false)
		// Expiry is judged when the sweep actually runs, not when Pick
		// spawned it: under load the goroutine may start late, and a
		// stale now would keep just-expired flows for another interval.
		p.prune(time.Now())
	}()
}

// prune drops flows untouched for longer than the idle TTL, with their metric series.
func (p *weightedFairShare) prune(now time.Time) {
	p.state.Range(func(key, value any) bool {
		st, ok := value.(*flowState)
		if !ok {
			p.state.Delete(key)
			return true
		}
		if !st.claimIfIdle(now, p.idleTTL) {
			return true
		}
		p.deleteClaimed(key, st)
		return true
	})
}

// deleteClaimed removes a claimed state and its gauge series, but only on
// winning the compare-and-delete under gaugeMu: if a returning flow already
// swapped in a fresh state and republished its series, neither the fresh
// state nor its series is the sweep's to delete.
func (p *weightedFairShare) deleteClaimed(key any, st *flowState) {
	p.gaugeMu.Lock()
	defer p.gaugeMu.Unlock()
	if !p.state.CompareAndDelete(key, st) {
		return
	}
	if fk, ok := key.(flowcontrol.FlowKey); ok {
		priority := strconv.Itoa(fk.Priority)
		p.vserviceGauge.DeleteLabelValues(fk.ID, priority)
		p.weightGauge.DeleteLabelValues(fk.ID, priority)
	}
}

// setFlowGauge sets a per-flow gauge under the shared fairness-ID label cap. Flows past the cap
// are skipped: one overflow series would only hold whichever flow wrote last.
func setFlowGauge(vec *prometheus.GaugeVec, key flowcontrol.FlowKey, v float64) {
	if label, overflow := metricsutil.BoundFairnessIDWithOverflow(key.ID); !overflow {
		vec.WithLabelValues(label, strconv.Itoa(key.Priority)).Set(v)
	}
}

func fairnessIDFor(req *fwksched.InferenceRequest) string {
	if req == nil || req.FairnessID == "" {
		return reqcommon.DefaultFairnessID
	}
	return req.FairnessID
}

func newCollectors(name string) (vservice, weight *prometheus.GaugeVec) {
	labels := prometheus.Labels{"policy": name}
	vservice = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Subsystem:   eppmetrics.LLMDRouterEndpointPickerSubsystem,
		Name:        "weighted_fair_share_virtual_service",
		Help:        metricsutil.HelpMsgWithStability("Virtual service per fairness flow: charged cost divided by weight.", compbasemetrics.ALPHA),
		ConstLabels: labels,
	}, []string{"flow_id", "priority"})
	weight = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Subsystem:   eppmetrics.LLMDRouterEndpointPickerSubsystem,
		Name:        "weighted_fair_share_flow_weight",
		Help:        metricsutil.HelpMsgWithStability("Weight resolved for a fairness flow.", compbasemetrics.ALPHA),
		ConstLabels: labels,
	}, []string{"flow_id", "priority"})
	return vservice, weight
}
