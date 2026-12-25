/*
Copyright 2025 The Kubernetes Authors.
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

// Package maxscore implements a scheduling picker that selects the endpoint(s) with the highest
// score calculated during the scoring phase.
//
// For detailed behavioral intent and configuration, see the package README.
package maxscore

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"sigs.k8s.io/controller-runtime/pkg/log"

	logutil "github.com/llm-d/llm-d-router/pkg/common/observability/logging"
	fwkplugin "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/plugin"
	fwksched "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/scheduling"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/scheduling/picker"
)

const (
	// MaxScorePickerType is the registered name of the max score picker plugin.
	MaxScorePickerType = "max-score-picker"

	// maxTieCounters caps the per-pool state as pods come and go.
	maxTieCounters = 1024

	// maxArgmaxEndpoints bounds the tier-by-tier selection in pickTopTiers.
	// Each selected tier costs one scan of the candidates, so a large
	// maxNumOfEndpoints is cheaper to serve from a single sort.
	maxArgmaxEndpoints = 8

	// maxCollectedTier bounds the equal-score tier pickTopTiers collects
	// in a stack buffer. A larger tier takes the sort path, which orders
	// the candidates in place instead of allocating a tier slice.
	maxCollectedTier = 64
)

// compile-time type validation
var _ fwksched.Picker = &MaxScorePicker{}

// MaxScorePickerFactory defines the factory function for MaxScorePicker.
func MaxScorePickerFactory(name string, rawParameters *json.Decoder, handle fwkplugin.Handle) (fwkplugin.Plugin, error) {
	parameters := picker.PickerParameters{MaxNumOfEndpoints: picker.DefaultMaxNumOfEndpoints}
	if rawParameters != nil {
		if err := rawParameters.Decode(&parameters); err != nil {
			return nil, fmt.Errorf("failed to parse the parameters of the '%s' picker - %w", MaxScorePickerType, err)
		}
	}

	p := NewMaxScorePicker(parameters.MaxNumOfEndpoints).WithName(name)
	if handle != nil && handle.Metrics() != nil {
		if err := registerMetrics(handle.Metrics(), p); err != nil {
			return nil, err
		}
		// The handle context ends with the configuration that created this
		// picker; stop exporting its counters then.
		if ctx := handle.Context(); ctx != nil {
			go func() {
				<-ctx.Done()
				pickerStatsCollectorInstance.unregister(p)
			}()
		}
	}
	return p, nil
}

// NewMaxScorePicker initializes a new MaxScorePicker and returns its pointer.
func NewMaxScorePicker(maxNumOfEndpoints int) *MaxScorePicker {
	if maxNumOfEndpoints <= 0 {
		maxNumOfEndpoints = picker.DefaultMaxNumOfEndpoints // on invalid configuration value, fallback to default value
	}

	return &MaxScorePicker{
		typedName:         fwkplugin.TypedName{Type: MaxScorePickerType, Name: MaxScorePickerType},
		maxNumOfEndpoints: maxNumOfEndpoints,
	}
}

// MaxScorePicker picks endpoint(s) with the highest score calculated during the scoring phase.
type MaxScorePicker struct {
	typedName         fwkplugin.TypedName
	maxNumOfEndpoints int // maximum number of endpoints to pick

	mu       sync.Mutex
	counters map[uint64]int // round-robin position per candidate pool

	stats pickStats
}

// PickerStats is a snapshot of how picks through one MaxScorePicker were
// served. The counters are fixed-size and label-free: they record which
// selection path each pick took, the candidate pool size, and the size of
// the highest-scoring tier where selection already knows it, so the share
// of picks that are large, tied, or fall back to sorting can be measured
// without per-pool or per-endpoint state. Counters only increase; a new
// picker starts at zero.
type PickerStats struct {
	// Picks served by tier-by-tier selection.
	Argmax uint64
	// Picks served by sorting because every candidate is returned.
	SortReturnAll uint64
	// Picks served by sorting because maxNumOfEndpoints exceeds the
	// tier-selection bound.
	SortMaxNumOfEndpoints uint64
	// Picks served by sorting because a score was NaN.
	SortNaN uint64
	// Picks served by sorting because the highest-scoring tier exceeded
	// the collected-tier bound.
	SortOversizedFirstTier uint64
	// Picks served by sorting because a later tier exceeded the
	// collected-tier bound.
	SortOversizedLaterTier uint64

	// Candidate pool sizes for tier-selected and sorted picks, in buckets
	// 0, 1, 2-8, 9-16, 17-32, 33-64, 65-128, 129-256, 257-512, >512.
	PoolSizeArgmax [10]uint64
	PoolSizeSort   [10]uint64

	// Size of the highest-scoring tier: exactly 1, 2-8, 9-64, or over the
	// collected-tier bound. TopTierUnknown counts sorted picks where tier
	// selection did not establish the size; it is reported rather than
	// estimated so tie shares keep an honest denominator.
	TopTierOne     uint64
	TopTier2To8    uint64
	TopTier9To64   uint64
	TopTierOver64  uint64
	TopTierUnknown uint64

	// Tier-selected picks where the last selected tier was larger than the
	// remaining slots, so rotation decided which tied endpoints were picked.
	TieAtCutoff uint64
}

// Stats returns a snapshot of this picker's counters. Individual counters
// are read atomically; under concurrent picks the snapshot is a close
// approximation rather than a single instant.
func (p *MaxScorePicker) Stats() PickerStats {
	var out PickerStats
	out.Argmax = p.stats.paths[pickPathArgmax].Load()
	out.SortReturnAll = p.stats.paths[pickPathSortReturnAll].Load()
	out.SortMaxNumOfEndpoints = p.stats.paths[pickPathSortMaxNum].Load()
	out.SortNaN = p.stats.paths[pickPathSortNaN].Load()
	out.SortOversizedFirstTier = p.stats.paths[pickPathSortOversizedFirstTier].Load()
	out.SortOversizedLaterTier = p.stats.paths[pickPathSortOversizedLaterTier].Load()
	for i := range out.PoolSizeArgmax {
		out.PoolSizeArgmax[i] = p.stats.pool[0][i].Load()
		out.PoolSizeSort[i] = p.stats.pool[1][i].Load()
	}
	out.TopTierOne = p.stats.topTier[topTierOne].Load()
	out.TopTier2To8 = p.stats.topTier[topTier2To8].Load()
	out.TopTier9To64 = p.stats.topTier[topTier9To64].Load()
	out.TopTierOver64 = p.stats.topTier[topTierOver64].Load()
	out.TopTierUnknown = p.stats.topTier[topTierUnknown].Load()
	out.TieAtCutoff = p.stats.tieAtCutoff.Load()
	return out
}

// pickPath identifies how one pick was served; exactly one is recorded
// per Pick call.
type pickPath int

const (
	pickPathArgmax pickPath = iota
	pickPathSortReturnAll
	pickPathSortMaxNum
	pickPathSortNaN
	pickPathSortOversizedFirstTier
	pickPathSortOversizedLaterTier
	pickPathCount
)

// Top-tier size buckets recorded in pickStats.topTier.
const (
	topTierOne = iota
	topTier2To8
	topTier9To64
	topTierOver64
	topTierUnknown
	topTierBucketCount
)

// pickOutcome describes how pickTopTiers served, or declined, one pick.
// topTierSize is the size of the highest-scoring tier where selection
// established it, maxCollectedTier+1 when that tier exceeded the bound,
// and 0 when it is unknown.
type pickOutcome struct {
	path        pickPath
	topTierSize int
	tieAtCutoff bool
}

// pickStats holds the atomic counters behind PickerStats. Recording takes
// no lock and allocates nothing.
type pickStats struct {
	paths       [pickPathCount]atomic.Uint64
	pool        [2][10]atomic.Uint64 // tier-selected, then sorted
	topTier     [topTierBucketCount]atomic.Uint64
	tieAtCutoff atomic.Uint64
}

func (s *pickStats) record(outcome pickOutcome, poolSize int) {
	s.paths[outcome.path].Add(1)
	side := 1
	if outcome.path == pickPathArgmax {
		side = 0
	}
	s.pool[side][poolSizeBucket(poolSize)].Add(1)
	s.topTier[topTierBucket(outcome.topTierSize)].Add(1)
	if outcome.tieAtCutoff {
		s.tieAtCutoff.Add(1)
	}
}

func poolSizeBucket(size int) int {
	switch {
	case size <= 1:
		return size
	case size <= 8:
		return 2
	case size <= 16:
		return 3
	case size <= 32:
		return 4
	case size <= 64:
		return 5
	case size <= 128:
		return 6
	case size <= 256:
		return 7
	case size <= 512:
		return 8
	default:
		return 9
	}
}

func topTierBucket(size int) int {
	switch {
	case size == 1:
		return topTierOne
	case size >= 2 && size <= 8:
		return topTier2To8
	case size > 8 && size <= maxCollectedTier:
		return topTier9To64
	case size > maxCollectedTier:
		return topTierOver64
	default:
		return topTierUnknown
	}
}

// WithName sets the picker's name
func (p *MaxScorePicker) WithName(name string) *MaxScorePicker {
	p.typedName.Name = name
	return p
}

// TypedName returns the type and name tuple of this plugin instance.
func (p *MaxScorePicker) TypedName() fwkplugin.TypedName {
	return p.typedName
}

// Pick selects the endpoint(s) with the highest score calculated during the scoring phase.
func (p *MaxScorePicker) Pick(ctx context.Context, scoredEndpoints []*fwksched.ScoredEndpoint) *fwksched.ProfileRunResult {
	logger := log.FromContext(ctx)
	if logger.V(logutil.DEBUG).Enabled() {
		logger.V(logutil.DEBUG).Info("Selecting endpoints from candidates by max score", "max-num-of-endpoints", p.maxNumOfEndpoints,
			"num-of-candidates", len(scoredEndpoints), "scored-endpoints", fwksched.EndpointScores(scoredEndpoints))
	}

	// The counter provides deterministic round-robin tie-breaking for
	// equal-score candidates. Rotating within each equal-score tier ensures
	// traffic is distributed evenly without distortion from lower-scoring endpoints.
	counter := p.nextCounter(picker.PoolKey(scoredEndpoints))

	targetEndpoints, outcome := p.pickTopTiers(scoredEndpoints, counter)
	p.stats.record(outcome, len(scoredEndpoints))
	if outcome.path == pickPathArgmax {
		return &fwksched.ProfileRunResult{TargetEndpoints: targetEndpoints}
	}

	slices.SortFunc(scoredEndpoints, func(i, j *fwksched.ScoredEndpoint) int { // highest score first, ties by name
		if i.Score > j.Score {
			return -1
		}
		if i.Score < j.Score {
			return 1
		}
		a, b := i.GetMetadata().GetNamespacedName(), j.GetMetadata().GetNamespacedName()
		return cmp.Or(strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name))
	})
	for start := 0; start < len(scoredEndpoints) && start < p.maxNumOfEndpoints; {
		end := start + 1
		for end < len(scoredEndpoints) && scoredEndpoints[end].Score == scoredEndpoints[start].Score {
			end++
		}
		if end-start > 1 {
			picker.RotateScoredEndpoints(scoredEndpoints[start:end], counter)
		}
		start = end
	}

	// if we have enough endpoints to return keep only the "maxNumOfEndpoints" highest scored endpoints
	if p.maxNumOfEndpoints < len(scoredEndpoints) {
		scoredEndpoints = scoredEndpoints[:p.maxNumOfEndpoints]
	}

	targetEndpoints = make([]fwksched.Endpoint, len(scoredEndpoints))
	for i, scoredEndpoint := range scoredEndpoints {
		targetEndpoints[i] = scoredEndpoint
	}

	return &fwksched.ProfileRunResult{TargetEndpoints: targetEndpoints}
}

// pickTopTiers selects the top maxNumOfEndpoints candidates one equal-score
// tier at a time: each scan finds the highest remaining score and collects
// its tier, the tier is ordered by namespaced name and rotated by counter,
// and selection stops as soon as enough endpoints are picked. The result
// matches sorting every candidate by descending score and name, rotating
// each tier that starts before the cutoff, and truncating, without sorting
// candidates below the cutoff or reordering scoredEndpoints.
//
// The outcome reports the tier-selected path on success. Otherwise it
// reports why sorting is the cheaper or safer route: every candidate is
// returned, maxNumOfEndpoints exceeds maxArgmaxEndpoints, a selected tier
// exceeds maxCollectedTier, or a score is NaN, which has no order against
// other scores.
func (p *MaxScorePicker) pickTopTiers(scoredEndpoints []*fwksched.ScoredEndpoint, counter int) ([]fwksched.Endpoint, pickOutcome) {
	if p.maxNumOfEndpoints >= len(scoredEndpoints) {
		return nil, pickOutcome{path: pickPathSortReturnAll}
	}
	if p.maxNumOfEndpoints > maxArgmaxEndpoints {
		return nil, pickOutcome{path: pickPathSortMaxNum}
	}

	selected := make([]fwksched.Endpoint, 0, p.maxNumOfEndpoints)
	var tierBuffer [maxCollectedTier]*fwksched.ScoredEndpoint
	tier := tierBuffer[:0]
	var ceiling float64 // tiers after the first score strictly below the previous tier
	outcome := pickOutcome{path: pickPathArgmax}
	for len(selected) < p.maxNumOfEndpoints {
		tier = tier[:0]
		var tierScore float64
		for _, candidate := range scoredEndpoints {
			score := candidate.Score
			if math.IsNaN(score) {
				return nil, pickOutcome{path: pickPathSortNaN}
			}
			if len(selected) > 0 && score >= ceiling {
				continue
			}
			switch {
			case len(tier) == 0 || score > tierScore:
				tierScore = score
				tier = append(tier[:0], candidate)
			case score == tierScore:
				if len(tier) == maxCollectedTier {
					if len(selected) == 0 {
						return nil, pickOutcome{path: pickPathSortOversizedFirstTier, topTierSize: maxCollectedTier + 1}
					}
					return nil, pickOutcome{path: pickPathSortOversizedLaterTier, topTierSize: outcome.topTierSize}
				}
				tier = append(tier, candidate)
			}
		}
		if len(tier) == 0 {
			break
		}
		if len(selected) == 0 {
			outcome.topTierSize = len(tier)
		}
		if len(tier) > p.maxNumOfEndpoints-len(selected) {
			outcome.tieAtCutoff = true
		}
		if len(tier) > 1 {
			slices.SortFunc(tier, func(i, j *fwksched.ScoredEndpoint) int {
				a, b := i.GetMetadata().GetNamespacedName(), j.GetMetadata().GetNamespacedName()
				return cmp.Or(strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name))
			})
		}
		// Rotate over the full tier even when only part of it fits, so a
		// tier straddling the cutoff shares the remaining slots evenly.
		shift := counter % len(tier)
		for i := range tier {
			if len(selected) == p.maxNumOfEndpoints {
				break
			}
			selected = append(selected, tier[(shift+i)%len(tier)])
		}
		ceiling = tierScore
	}
	return selected, outcome
}

// nextCounter returns the next round-robin position for the candidate pool poolKey.
// The position belongs to this picker, so another picker instance does not move it.
// Prefill and decode share one picker but rotate independently unless they see the same pods.
func (p *MaxScorePicker) nextCounter(poolKey uint64) int {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.counters == nil || len(p.counters) >= maxTieCounters {
		p.counters = make(map[uint64]int)
	}
	c := p.counters[poolKey]
	p.counters[poolKey] = (c + 1) % math.MaxInt
	return c
}
