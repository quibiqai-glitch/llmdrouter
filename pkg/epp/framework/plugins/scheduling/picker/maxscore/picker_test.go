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

package maxscore

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	k8stypes "k8s.io/apimachinery/pkg/types"

	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	fwksched "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/scheduling"
)

func TestEqualScoreDistribution(t *testing.T) {
	// Verifies that concurrent requests with equal scores are distributed
	// across endpoints via round-robin, not concentrated on one winner.
	// This prevents routing imbalance when prefix cache affinity causes
	// all endpoints to receive identical scores.
	numPods := 8
	endpoints := make([]fwksched.Endpoint, numPods)
	for i := 0; i < numPods; i++ {
		endpoints[i] = fwksched.NewEndpoint(&fwkdl.EndpointMetadata{
			ID: k8stypes.NamespacedName{Name: fmt.Sprintf("pod%d", i)},
		}, nil, nil)
	}

	picker := NewMaxScorePicker(1)
	picks := make(map[string]int)

	// Simulate 80 concurrent requests all seeing the same scores
	for i := 0; i < 80; i++ {
		scored := make([]*fwksched.ScoredEndpoint, numPods)
		for j := 0; j < numPods; j++ {
			scored[j] = &fwksched.ScoredEndpoint{Endpoint: endpoints[j], Score: 50} // all equal
		}
		result := picker.Pick(context.Background(), scored)
		winner := result.TargetEndpoints[0].String()
		picks[winner]++
	}

	// Each pod should get exactly 10 requests (80/8)
	for pod, count := range picks {
		if count != 10 {
			t.Errorf("Pod %s got %d requests, expected 10 (even distribution)", pod, count)
		}
	}

	// All 8 pods should have been picked
	if len(picks) != numPods {
		t.Errorf("Only %d of %d pods were picked — routing imbalance", len(picks), numPods)
	}
}

func TestEqualScoreDistribution_WithLowerScoredCandidates(t *testing.T) {
	numPods := 8
	endpoints := make([]fwksched.Endpoint, numPods)
	for i := 0; i < numPods; i++ {
		endpoints[i] = fwksched.NewEndpoint(&fwkdl.EndpointMetadata{
			ID: k8stypes.NamespacedName{Name: fmt.Sprintf("pod%d", i)},
		}, nil, nil)
	}

	picker := NewMaxScorePicker(1)
	picks := make(map[string]int)

	// Simulate 80 requests: pod0 and pod1 both have top score 50 (e.g. prefix cache hit).
	// pod2 through pod7 have score 0 (cache miss).
	for i := 0; i < 80; i++ {
		scored := make([]*fwksched.ScoredEndpoint, numPods)
		scored[0] = &fwksched.ScoredEndpoint{Endpoint: endpoints[0], Score: 50}
		scored[1] = &fwksched.ScoredEndpoint{Endpoint: endpoints[1], Score: 50}
		for j := 2; j < numPods; j++ {
			scored[j] = &fwksched.ScoredEndpoint{Endpoint: endpoints[j], Score: 0}
		}
		result := picker.Pick(context.Background(), scored)
		winner := result.TargetEndpoints[0].GetMetadata().ID.Name
		picks[winner]++
	}

	// Both pod0 and pod1 have identical top scores; they must receive equal traffic (40 each).
	if picks["pod0"] != 40 || picks["pod1"] != 40 {
		t.Errorf("Routing imbalance between equal top-scoring endpoints: got pod0=%d, pod1=%d, want 40 each",
			picks["pod0"], picks["pod1"])
	}
}

func TestEqualScoreDistribution_PoolsSharingPicker(t *testing.T) {
	// Decode and prefill share one picker in P/D; each pool must still alternate.
	newPool := func(prefix string) []fwksched.Endpoint {
		return []fwksched.Endpoint{
			fwksched.NewEndpoint(&fwkdl.EndpointMetadata{ID: k8stypes.NamespacedName{Name: prefix + "-0"}}, nil, nil),
			fwksched.NewEndpoint(&fwkdl.EndpointMetadata{ID: k8stypes.NamespacedName{Name: prefix + "-1"}}, nil, nil),
		}
	}
	decode, prefill := newPool("decode"), newPool("prefill")
	picker := NewMaxScorePicker(1)
	picks := make(map[string]int)

	pick := func(pool []fwksched.Endpoint, reversed bool) {
		scored := []*fwksched.ScoredEndpoint{{Endpoint: pool[0], Score: 50}, {Endpoint: pool[1], Score: 50}}
		if reversed {
			scored[0], scored[1] = scored[1], scored[0]
		}
		picks[picker.Pick(context.Background(), scored).TargetEndpoints[0].GetMetadata().ID.Name]++
	}
	for i := range 100 {
		pick(decode, i%3 == 0)
		pick(prefill, i%5 == 0)
	}

	for _, name := range []string{"decode-0", "decode-1", "prefill-0", "prefill-1"} {
		if picks[name] != 50 {
			t.Errorf("%s got %d of 100 requests, want 50; picks=%v", name, picks[name], picks)
		}
	}
}

func TestEqualScoreDistribution_PickersSharingPool(t *testing.T) {
	// Two picker instances that see the same pods each keep their own rotation, so neither
	// moves the other's: a picker's tie-break state lives in the picker, not in the process.
	endpoints := []fwksched.Endpoint{
		fwksched.NewEndpoint(&fwkdl.EndpointMetadata{ID: k8stypes.NamespacedName{Name: "pod0"}}, nil, nil),
		fwksched.NewEndpoint(&fwkdl.EndpointMetadata{ID: k8stypes.NamespacedName{Name: "pod1"}}, nil, nil),
	}
	pickers := []*MaxScorePicker{NewMaxScorePicker(1), NewMaxScorePicker(1)}
	picks := []map[string]int{{}, {}}

	for range 50 {
		for i, picker := range pickers {
			scored := []*fwksched.ScoredEndpoint{{Endpoint: endpoints[0], Score: 50}, {Endpoint: endpoints[1], Score: 50}}
			picks[i][picker.Pick(context.Background(), scored).TargetEndpoints[0].GetMetadata().ID.Name]++
		}
	}

	for i := range pickers {
		if picks[i]["pod0"] != 25 || picks[i]["pod1"] != 25 {
			t.Errorf("picker %d: got pod0=%d, pod1=%d, want 25 each", i, picks[i]["pod0"], picks[i]["pod1"])
		}
	}
}

func TestEqualScoreDistribution_MultiEndpointsTieStraddlingCutoff(t *testing.T) {
	// Verifies that when maxNumOfEndpoints > 1 and a tie group straddles the cutoff boundary,
	// the tied candidates are rotated evenly across requests to fill the remaining slots.
	numPods := 5
	endpoints := make([]fwksched.Endpoint, numPods)
	for i := range numPods {
		endpoints[i] = fwksched.NewEndpoint(&fwkdl.EndpointMetadata{
			ID: k8stypes.NamespacedName{Name: fmt.Sprintf("pod%d", i)},
		}, nil, nil)
	}

	picker := NewMaxScorePicker(2)
	picks := make(map[string]int)

	// pod0 has top score 50 (always selected).
	// pod1, pod2, pod3 tie with score 30, straddling the cutoff boundary for maxNumOfEndpoints=2.
	// pod4 has score 10 (never selected).
	const numRequests = 90
	for range numRequests {
		scored := make([]*fwksched.ScoredEndpoint, numPods)
		scored[0] = &fwksched.ScoredEndpoint{Endpoint: endpoints[0], Score: 50}
		scored[1] = &fwksched.ScoredEndpoint{Endpoint: endpoints[1], Score: 30}
		scored[2] = &fwksched.ScoredEndpoint{Endpoint: endpoints[2], Score: 30}
		scored[3] = &fwksched.ScoredEndpoint{Endpoint: endpoints[3], Score: 30}
		scored[4] = &fwksched.ScoredEndpoint{Endpoint: endpoints[4], Score: 10}

		result := picker.Pick(context.Background(), scored)
		if len(result.TargetEndpoints) != 2 {
			t.Fatalf("Expected 2 endpoints, got %d", len(result.TargetEndpoints))
		}
		for _, ep := range result.TargetEndpoints {
			picks[ep.GetMetadata().ID.Name]++
		}
	}

	// pod0 must be chosen on every request
	if picks["pod0"] != numRequests {
		t.Errorf("pod0 got %d requests, expected %d", picks["pod0"], numRequests)
	}

	// pod1, pod2, pod3 straddle the cutoff and must evenly share the second slot (30 each)
	expectedTiedPicks := numRequests / 3
	for _, podName := range []string{"pod1", "pod2", "pod3"} {
		if picks[podName] != expectedTiedPicks {
			t.Errorf("%s got %d requests, expected %d", podName, picks[podName], expectedTiedPicks)
		}
	}

	// pod4 has lower score and must not be chosen
	if picks["pod4"] != 0 {
		t.Errorf("pod4 got %d requests, expected 0", picks["pod4"])
	}
}

func TestEqualScoreDistribution_MultipleTieTiers(t *testing.T) {
	// Verifies that when a single pick call contains multiple tie groups of size > 1,
	// each group rotates independently across requests without locking the shared counter.
	numPods := 5
	endpoints := make([]fwksched.Endpoint, numPods)
	for i := range numPods {
		endpoints[i] = fwksched.NewEndpoint(&fwkdl.EndpointMetadata{
			ID: k8stypes.NamespacedName{Name: fmt.Sprintf("pod%d", i)},
		}, nil, nil)
	}

	picker := NewMaxScorePicker(3)
	picks := make(map[string]int)

	// pod0, pod1 tie with top score 50 (tier 1, size 2; fills 2 slots).
	// pod2, pod3, pod4 tie with score 30 (tier 2, size 3; straddles cutoff to fill remaining 1 slot).
	const numRequests = 60
	for range numRequests {
		scored := make([]*fwksched.ScoredEndpoint, numPods)
		scored[0] = &fwksched.ScoredEndpoint{Endpoint: endpoints[0], Score: 50}
		scored[1] = &fwksched.ScoredEndpoint{Endpoint: endpoints[1], Score: 50}
		scored[2] = &fwksched.ScoredEndpoint{Endpoint: endpoints[2], Score: 30}
		scored[3] = &fwksched.ScoredEndpoint{Endpoint: endpoints[3], Score: 30}
		scored[4] = &fwksched.ScoredEndpoint{Endpoint: endpoints[4], Score: 30}

		result := picker.Pick(context.Background(), scored)
		if len(result.TargetEndpoints) != 3 {
			t.Fatalf("Expected 3 endpoints, got %d", len(result.TargetEndpoints))
		}
		for _, ep := range result.TargetEndpoints {
			picks[ep.GetMetadata().ID.Name]++
		}
	}

	// pod0 and pod1 must be chosen on every request
	for _, podName := range []string{"pod0", "pod1"} {
		if picks[podName] != numRequests {
			t.Errorf("%s got %d requests, expected %d", podName, picks[podName], numRequests)
		}
	}

	// pod2, pod3, pod4 must evenly share the remaining third slot (20 each)
	expectedTier2Picks := numRequests / 3
	for _, podName := range []string{"pod2", "pod3", "pod4"} {
		if picks[podName] != expectedTier2Picks {
			t.Errorf("%s got %d requests, expected %d", podName, picks[podName], expectedTier2Picks)
		}
	}
}

func TestPickMaxScorePicker(t *testing.T) {
	endpoint1 := fwksched.NewEndpoint(&fwkdl.EndpointMetadata{ID: k8stypes.NamespacedName{Name: "pod1"}}, nil, nil)
	endpoint2 := fwksched.NewEndpoint(&fwkdl.EndpointMetadata{ID: k8stypes.NamespacedName{Name: "pod2"}}, nil, nil)
	endpoint3 := fwksched.NewEndpoint(&fwkdl.EndpointMetadata{ID: k8stypes.NamespacedName{Name: "pod3"}}, nil, nil)

	tests := []struct {
		name               string
		picker             fwksched.Picker
		input              []*fwksched.ScoredEndpoint
		output             []fwksched.Endpoint
		tieBreakCandidates int // tie break is random, specify how many candidate with max score
	}{
		{
			name:   "Single max score",
			picker: NewMaxScorePicker(1),
			input: []*fwksched.ScoredEndpoint{
				{Endpoint: endpoint1, Score: 10},
				{Endpoint: endpoint2, Score: 25},
				{Endpoint: endpoint3, Score: 15},
			},
			output: []fwksched.Endpoint{
				&fwksched.ScoredEndpoint{Endpoint: endpoint2, Score: 25},
			},
		},
		{
			name:   "Multiple max scores, all are equally scored",
			picker: NewMaxScorePicker(2),
			input: []*fwksched.ScoredEndpoint{
				{Endpoint: endpoint1, Score: 50},
				{Endpoint: endpoint2, Score: 50},
				{Endpoint: endpoint3, Score: 30},
			},
			output: []fwksched.Endpoint{
				&fwksched.ScoredEndpoint{Endpoint: endpoint1, Score: 50},
				&fwksched.ScoredEndpoint{Endpoint: endpoint2, Score: 50},
			},
			tieBreakCandidates: 2,
		},
		{
			name:   "Multiple results sorted by highest score, more pods than needed",
			picker: NewMaxScorePicker(2),
			input: []*fwksched.ScoredEndpoint{
				{Endpoint: endpoint1, Score: 20},
				{Endpoint: endpoint2, Score: 25},
				{Endpoint: endpoint3, Score: 30},
			},
			output: []fwksched.Endpoint{
				&fwksched.ScoredEndpoint{Endpoint: endpoint3, Score: 30},
				&fwksched.ScoredEndpoint{Endpoint: endpoint2, Score: 25},
			},
		},
		{
			name:   "Multiple results sorted by highest score, less pods than needed",
			picker: NewMaxScorePicker(4), // picker is required to return 4 pods at most, but we have only 3.
			input: []*fwksched.ScoredEndpoint{
				{Endpoint: endpoint1, Score: 20},
				{Endpoint: endpoint2, Score: 25},
				{Endpoint: endpoint3, Score: 30},
			},
			output: []fwksched.Endpoint{
				&fwksched.ScoredEndpoint{Endpoint: endpoint3, Score: 30},
				&fwksched.ScoredEndpoint{Endpoint: endpoint2, Score: 25},
				&fwksched.ScoredEndpoint{Endpoint: endpoint1, Score: 20},
			},
		},
		{
			name:   "Multiple results sorted by highest score, num of pods exactly needed",
			picker: NewMaxScorePicker(3), // picker is required to return 3 pods at most, we have only 3.
			input: []*fwksched.ScoredEndpoint{
				{Endpoint: endpoint1, Score: 30},
				{Endpoint: endpoint2, Score: 25},
				{Endpoint: endpoint3, Score: 30},
			},
			output: []fwksched.Endpoint{
				&fwksched.ScoredEndpoint{Endpoint: endpoint1, Score: 30},
				&fwksched.ScoredEndpoint{Endpoint: endpoint3, Score: 30},
				&fwksched.ScoredEndpoint{Endpoint: endpoint2, Score: 25},
			},
			tieBreakCandidates: 2,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := test.picker.Pick(context.Background(), test.input)
			got := result.TargetEndpoints

			if test.tieBreakCandidates > 0 {
				testMaxScoredEndpoints := test.output[:test.tieBreakCandidates]
				gotMaxScoredEndpoints := got[:test.tieBreakCandidates]
				diff := cmp.Diff(testMaxScoredEndpoints, gotMaxScoredEndpoints, cmpopts.SortSlices(func(a, b fwksched.Endpoint) bool {
					return a.String() < b.String() // predictable order within the endpoints with equal scores
				}), cmp.Comparer(fwksched.ScoredEndpointComparer))
				if diff != "" {
					t.Errorf("Unexpected output (-want +got): %v", diff)
				}
				test.output = test.output[test.tieBreakCandidates:]
				got = got[test.tieBreakCandidates:]
			}

			if diff := cmp.Diff(test.output, got, cmp.Comparer(fwksched.ScoredEndpointComparer)); diff != "" {
				t.Errorf("Unexpected output (-want +got): %v", diff)
			}
		})
	}
}

func BenchmarkMaxScorePicker_Pick(b *testing.B) {
	numPods := 8
	endpoints := make([]fwksched.Endpoint, numPods)
	for i := 0; i < numPods; i++ {
		endpoints[i] = fwksched.NewEndpoint(&fwkdl.EndpointMetadata{
			ID: k8stypes.NamespacedName{Name: fmt.Sprintf("pod%d", i)},
		}, nil, nil)
	}

	picker := NewMaxScorePicker(1)
	ctx := context.Background()

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		scored := make([]*fwksched.ScoredEndpoint, numPods)
		for j := 0; j < numPods; j++ {
			scored[j] = &fwksched.ScoredEndpoint{Endpoint: endpoints[j], Score: float64(j * 10)}
		}
		_ = picker.Pick(ctx, scored)
	}
}

// referencePick is the sort-based selection pickTopTiers must match: sort by
// descending score with ties by namespaced name, rotate each equal-score
// tier that starts before the cutoff by counter, then truncate.
func referencePick(scored []*fwksched.ScoredEndpoint, maxNumOfEndpoints, counter int) []string {
	sorted := slices.Clone(scored)
	slices.SortFunc(sorted, func(i, j *fwksched.ScoredEndpoint) int {
		if i.Score > j.Score {
			return -1
		}
		if i.Score < j.Score {
			return 1
		}
		a, b := i.GetMetadata().GetNamespacedName(), j.GetMetadata().GetNamespacedName()
		if c := strings.Compare(a.Namespace, b.Namespace); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	for start := 0; start < len(sorted) && start < maxNumOfEndpoints; {
		end := start + 1
		for end < len(sorted) && sorted[end].Score == sorted[start].Score {
			end++
		}
		if end-start > 1 {
			shift := counter % (end - start)
			tier := slices.Clone(sorted[start:end])
			for i := range tier {
				sorted[start+i] = tier[(shift+i)%len(tier)]
			}
		}
		start = end
	}
	names := make([]string, 0, min(maxNumOfEndpoints, len(sorted)))
	for _, ep := range sorted[:min(maxNumOfEndpoints, len(sorted))] {
		names = append(names, ep.GetMetadata().ID.String())
	}
	return names
}

func TestPickMatchesSortReference(t *testing.T) {
	scoreSets := map[string][]float64{
		"distinct":      {10, 90, 30, 70, 50, 20, 80, 40, 60, 0},
		"tie_tiers":     {30, 50, 30, 50, 10, 30, 50, 10, 30, 50},
		"all_equal":     {42, 42, 42, 42, 42, 42, 42, 42, 42, 42},
		"negative":      {-5, -1, -9, 0, -1, -5, 3, 3, -9, 0},
		"infinities":    {math.Inf(1), 1, math.Inf(1), math.Inf(-1), 1, 0, math.Inf(-1), 2, 2, 1},
		"single_winner": {0, 0, 0, 0, 99, 0, 0, 0, 0, 0},
		"straddle_last": {90, 80, 70, 60, 50, 40, 30, 30, 30, 30},
	}
	for name, scores := range scoreSets {
		t.Run(name, func(t *testing.T) {
			// Names run opposite to input order across two namespaces, so
			// tie ordering by namespace and name is exercised.
			scored := make([]*fwksched.ScoredEndpoint, len(scores))
			for i, score := range scores {
				namespace := "ns-b"
				if i%2 == 0 {
					namespace = "ns-a"
				}
				endpoint := fwksched.NewEndpoint(&fwkdl.EndpointMetadata{
					ID: k8stypes.NamespacedName{Namespace: namespace, Name: fmt.Sprintf("pod%d", len(scores)-1-i)},
				}, nil, nil)
				scored[i] = &fwksched.ScoredEndpoint{Endpoint: endpoint, Score: score}
			}
			for maxNumOfEndpoints := 1; maxNumOfEndpoints <= len(scores)+1; maxNumOfEndpoints++ {
				picker := NewMaxScorePicker(maxNumOfEndpoints)
				// A fresh picker rotates the pool from counter 0, one step
				// per pick, so the sequence must match the reference at
				// every counter, including tiers straddling the cutoff.
				for counter := range 12 {
					input := slices.Clone(scored)
					result := picker.Pick(context.Background(), input)
					got := make([]string, len(result.TargetEndpoints))
					for i, ep := range result.TargetEndpoints {
						got[i] = ep.GetMetadata().ID.String()
					}
					want := referencePick(scored, maxNumOfEndpoints, counter)
					if !slices.Equal(got, want) {
						t.Fatalf("maxNumOfEndpoints=%d counter=%d: got %v, want %v",
							maxNumOfEndpoints, counter, got, want)
					}
					if maxNumOfEndpoints < len(scored) && maxNumOfEndpoints <= maxArgmaxEndpoints {
						for i := range input {
							if input[i] != scored[i] {
								t.Fatalf("maxNumOfEndpoints=%d: pick reordered its input", maxNumOfEndpoints)
							}
						}
					}
				}
			}
		})
	}
}

func TestPickTopTiersRejectsNaN(t *testing.T) {
	endpoint := fwksched.NewEndpoint(&fwkdl.EndpointMetadata{ID: k8stypes.NamespacedName{Name: "pod0"}}, nil, nil)
	scored := []*fwksched.ScoredEndpoint{
		{Endpoint: endpoint, Score: math.NaN()},
		{Endpoint: endpoint, Score: 1},
		{Endpoint: endpoint, Score: 2},
	}
	if _, outcome := NewMaxScorePicker(1).pickTopTiers(scored, 0); outcome.path == pickPathArgmax {
		t.Fatal("pickTopTiers accepted a NaN score; NaN has no order and must take the sort path")
	}
}

func TestPickTopTiersRejectsOversizedTier(t *testing.T) {
	scored := make([]*fwksched.ScoredEndpoint, maxCollectedTier+1)
	for i := range scored {
		endpoint := fwksched.NewEndpoint(&fwkdl.EndpointMetadata{
			ID: k8stypes.NamespacedName{Namespace: "default", Name: fmt.Sprintf("pod-%d", i)},
		}, nil, nil)
		scored[i] = &fwksched.ScoredEndpoint{Endpoint: endpoint, Score: 50}
	}
	if _, outcome := NewMaxScorePicker(1).pickTopTiers(scored, 0); outcome.path == pickPathArgmax {
		t.Fatal("pickTopTiers collected a tier larger than maxCollectedTier; it must take the sort path")
	}
	// The sort path still returns the rotated head of the tier.
	picker := NewMaxScorePicker(1)
	for counter := range 3 {
		got := picker.Pick(context.Background(), slices.Clone(scored)).TargetEndpoints[0].GetMetadata().ID.String()
		if want := referencePick(scored, 1, counter)[0]; got != want {
			t.Fatalf("counter=%d: got %s, want %s", counter, got, want)
		}
	}
}

func TestPickTopTiersRejectsOversizedSecondTier(t *testing.T) {
	// A single-endpoint top tier is selected first, so selection reaches
	// the oversized equal-score tier below it before the cutoff is met.
	scored := make([]*fwksched.ScoredEndpoint, 0, maxCollectedTier+2)
	top := fwksched.NewEndpoint(&fwkdl.EndpointMetadata{
		ID: k8stypes.NamespacedName{Namespace: "default", Name: "pod-top"},
	}, nil, nil)
	scored = append(scored, &fwksched.ScoredEndpoint{Endpoint: top, Score: 100})
	for i := range maxCollectedTier + 1 {
		endpoint := fwksched.NewEndpoint(&fwkdl.EndpointMetadata{
			ID: k8stypes.NamespacedName{Namespace: "default", Name: fmt.Sprintf("pod-%02d", i)},
		}, nil, nil)
		scored = append(scored, &fwksched.ScoredEndpoint{Endpoint: endpoint, Score: 50})
	}
	if _, outcome := NewMaxScorePicker(2).pickTopTiers(scored, 0); outcome.path != pickPathSortOversizedLaterTier {
		t.Fatal("pickTopTiers collected a second tier larger than maxCollectedTier; it must take the sort path")
	}
	// The sort path still returns the top endpoint and the rotated head
	// of the oversized tier.
	picker := NewMaxScorePicker(2)
	for counter := range 3 {
		result := picker.Pick(context.Background(), slices.Clone(scored))
		got := make([]string, len(result.TargetEndpoints))
		for i, ep := range result.TargetEndpoints {
			got[i] = ep.GetMetadata().ID.String()
		}
		if want := referencePick(scored, 2, counter); !slices.Equal(got, want) {
			t.Fatalf("counter=%d: got %v, want %v", counter, got, want)
		}
	}
	// A second tier of exactly maxCollectedTier is collected, rotated by
	// the counter, rather than rejected.
	exact := scored[:maxCollectedTier+1]
	selected, outcome := NewMaxScorePicker(2).pickTopTiers(exact, 1)
	if outcome.path != pickPathArgmax {
		t.Fatal("pickTopTiers rejected a second tier of exactly maxCollectedTier")
	}
	got := make([]string, len(selected))
	for i, ep := range selected {
		got[i] = ep.GetMetadata().ID.String()
	}
	if want := []string{"default/pod-top", "default/pod-01"}; !slices.Equal(got, want) {
		t.Fatalf("exact second tier: got %v, want %v", got, want)
	}
}

var pickResultSink *fwksched.ProfileRunResult

func BenchmarkMaxScorePicker_PickSizes(b *testing.B) {
	for _, numPods := range []int{8, 64, 512} {
		for _, tied := range []bool{false, true} {
			name := fmt.Sprintf("candidates_%d/distinct", numPods)
			if tied {
				name = fmt.Sprintf("candidates_%d/tied", numPods)
			}
			b.Run(name, func(b *testing.B) {
				scored := make([]*fwksched.ScoredEndpoint, numPods)
				for i := range scored {
					endpoint := fwksched.NewEndpoint(&fwkdl.EndpointMetadata{
						ID: k8stypes.NamespacedName{Namespace: "default", Name: fmt.Sprintf("pod-%d", i)},
					}, nil, nil)
					score := float64((i * 37) % numPods)
					if tied {
						score = 50
					}
					scored[i] = &fwksched.ScoredEndpoint{Endpoint: endpoint, Score: score}
				}
				picker := NewMaxScorePicker(1)
				ctx := context.Background()
				b.ReportAllocs()
				for b.Loop() {
					pickResultSink = picker.Pick(ctx, scored)
				}
			})
		}
	}
}

func scoredWithScores(scores ...float64) []*fwksched.ScoredEndpoint {
	scored := make([]*fwksched.ScoredEndpoint, len(scores))
	for i, score := range scores {
		endpoint := fwksched.NewEndpoint(&fwkdl.EndpointMetadata{
			ID: k8stypes.NamespacedName{Namespace: "default", Name: fmt.Sprintf("pod-%d", i)},
		}, nil, nil)
		scored[i] = &fwksched.ScoredEndpoint{Endpoint: endpoint, Score: score}
	}
	return scored
}

func distinctScores(n int) []float64 {
	scores := make([]float64, n)
	for i := range scores {
		scores[i] = float64(n - i)
	}
	return scores
}

func tiedScores(n int, score float64) []float64 {
	scores := make([]float64, n)
	for i := range scores {
		scores[i] = score
	}
	return scores
}

// pathCounts flattens the six path counters in declaration order.
func pathCounts(stats PickerStats) [6]uint64 {
	return [6]uint64{stats.Argmax, stats.SortReturnAll, stats.SortMaxNumOfEndpoints,
		stats.SortNaN, stats.SortOversizedFirstTier, stats.SortOversizedLaterTier}
}

func TestPickerStatsPaths(t *testing.T) {
	laterOversized := append([]float64{100}, tiedScores(maxCollectedTier+1, 50)...)
	tests := []struct {
		name        string
		maxNum      int
		scores      []float64
		wantPaths   [6]uint64
		wantPoolIdx int
		wantArgmax  bool
		wantTopTier func(PickerStats) uint64
	}{
		{"argmax", 1, distinctScores(10), [6]uint64{1}, 3, true,
			func(s PickerStats) uint64 { return s.TopTierOne }},
		{"return_all", 3, distinctScores(3), [6]uint64{0, 1}, 2, false,
			func(s PickerStats) uint64 { return s.TopTierUnknown }},
		{"maxnum_over_bound", 9, distinctScores(20), [6]uint64{0, 0, 1}, 4, false,
			func(s PickerStats) uint64 { return s.TopTierUnknown }},
		{"nan", 1, []float64{math.NaN(), 1, 2}, [6]uint64{0, 0, 0, 1}, 2, false,
			func(s PickerStats) uint64 { return s.TopTierUnknown }},
		{"oversized_first_tier", 1, tiedScores(maxCollectedTier+1, 50), [6]uint64{0, 0, 0, 0, 1}, 6, false,
			func(s PickerStats) uint64 { return s.TopTierOver64 }},
		{"oversized_later_tier", 2, laterOversized, [6]uint64{0, 0, 0, 0, 0, 1}, 6, false,
			func(s PickerStats) uint64 { return s.TopTierOne }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			picker := NewMaxScorePicker(tc.maxNum)
			picker.Pick(context.Background(), scoredWithScores(tc.scores...))
			stats := picker.Stats()
			if got := pathCounts(stats); got != tc.wantPaths {
				t.Errorf("path counters = %v, want exactly %v", got, tc.wantPaths)
			}
			pool := stats.PoolSizeSort
			if tc.wantArgmax {
				pool = stats.PoolSizeArgmax
			}
			var poolTotal uint64
			for _, count := range pool {
				poolTotal += count
			}
			if poolTotal != 1 || pool[tc.wantPoolIdx] != 1 {
				t.Errorf("pool buckets = %v, want one pick in bucket %d", pool, tc.wantPoolIdx)
			}
			other := stats.PoolSizeArgmax
			if tc.wantArgmax {
				other = stats.PoolSizeSort
			}
			for i, count := range other {
				if count != 0 {
					t.Errorf("opposite pool bucket %d = %d, want 0", i, count)
				}
			}
			if got := tc.wantTopTier(stats); got != 1 {
				t.Errorf("top-tier bucket = %d, want 1 (stats %+v)", got, stats)
			}
			topTotal := stats.TopTierOne + stats.TopTier2To8 + stats.TopTier9To64 +
				stats.TopTierOver64 + stats.TopTierUnknown
			if topTotal != 1 {
				t.Errorf("top-tier total = %d, want exactly 1", topTotal)
			}
		})
	}
}

func TestPickerStatsPoolSizeBuckets(t *testing.T) {
	picker := NewMaxScorePicker(1)
	// Bucket boundaries at 0/1/2, 8/9, 64/65, and 512/513. Pools of 0 and
	// 1 return every candidate and sort; the rest have distinct scores and
	// take tier selection.
	for _, size := range []int{0, 1, 2, 8, 9, 64, 65, 512, 513} {
		picker.Pick(context.Background(), scoredWithScores(distinctScores(size)...))
	}
	stats := picker.Stats()
	wantArgmax := [10]uint64{2: 2, 3: 1, 5: 1, 6: 1, 8: 1, 9: 1}
	wantSort := [10]uint64{0: 1, 1: 1}
	if stats.PoolSizeArgmax != wantArgmax {
		t.Errorf("PoolSizeArgmax = %v, want %v", stats.PoolSizeArgmax, wantArgmax)
	}
	if stats.PoolSizeSort != wantSort {
		t.Errorf("PoolSizeSort = %v, want %v", stats.PoolSizeSort, wantSort)
	}
	if stats.Argmax != 7 || stats.SortReturnAll != 2 {
		t.Errorf("paths argmax=%d returnAll=%d, want 7 and 2", stats.Argmax, stats.SortReturnAll)
	}
}

func TestPickerStatsTopTierAndTieAtCutoff(t *testing.T) {
	picker := NewMaxScorePicker(2)
	// Top tier of 1 fills one slot; the 3-way tie straddles the cutoff.
	picker.Pick(context.Background(), scoredWithScores(90, 30, 30, 30, 10))
	// A 2-way top tier fills both slots exactly: rotation cannot change
	// who is picked, so no tie at the cutoff.
	picker.Pick(context.Background(), scoredWithScores(50, 50, 10, 0))
	stats := picker.Stats()
	if stats.TopTierOne != 1 || stats.TopTier2To8 != 1 {
		t.Errorf("top tiers one=%d 2to8=%d, want 1 and 1", stats.TopTierOne, stats.TopTier2To8)
	}
	if stats.TieAtCutoff != 1 {
		t.Errorf("TieAtCutoff = %d, want 1", stats.TieAtCutoff)
	}
	// Counters belong to the picker instance.
	if got := NewMaxScorePicker(2).Stats(); got != (PickerStats{}) {
		t.Errorf("fresh picker stats = %+v, want zero", got)
	}
}

func TestPickerStatsConcurrentPicks(t *testing.T) {
	picker := NewMaxScorePicker(1)
	const goroutines, picksEach = 8, 50
	var wg sync.WaitGroup
	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range picksEach {
				picker.Pick(context.Background(), scoredWithScores(tiedScores(8, 50)...))
			}
		}()
	}
	wg.Wait()
	stats := picker.Stats()
	if stats.Argmax != goroutines*picksEach {
		t.Errorf("Argmax = %d, want %d", stats.Argmax, goroutines*picksEach)
	}
	if stats.PoolSizeArgmax[2] != goroutines*picksEach || stats.TopTier2To8 != goroutines*picksEach {
		t.Errorf("pool/top-tier = %d/%d, want %d each",
			stats.PoolSizeArgmax[2], stats.TopTier2To8, goroutines*picksEach)
	}
	if stats.TieAtCutoff != goroutines*picksEach {
		t.Errorf("TieAtCutoff = %d, want %d (8-way tie, 1 slot)",
			stats.TieAtCutoff, goroutines*picksEach)
	}
}
