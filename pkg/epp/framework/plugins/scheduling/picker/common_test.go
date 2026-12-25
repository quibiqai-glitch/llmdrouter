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

package picker

import (
	"slices"
	"testing"

	fwksched "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/scheduling"
)

func TestRotateScoredEndpoints(t *testing.T) {
	for _, n := range []int{0, 1, 2, 3, 8, 65} {
		base := make([]*fwksched.ScoredEndpoint, n)
		for i := range base {
			base[i] = &fwksched.ScoredEndpoint{Score: float64(i)}
		}
		for counter := range 2*n + 1 {
			got := slices.Clone(base)
			RotateScoredEndpoints(got, counter)
			for i := range got {
				if want := base[(counter+i)%max(n, 1)]; n > 0 && got[i] != want {
					t.Fatalf("n=%d counter=%d index=%d: got score %v, want %v",
						n, counter, i, got[i].Score, want.Score)
				}
			}
		}
	}

	// A tied tier can span the whole pool; rotating it must not allocate.
	tied := make([]*fwksched.ScoredEndpoint, 512)
	for i := range tied {
		tied[i] = &fwksched.ScoredEndpoint{Score: 50}
	}
	counter := 0
	if allocs := testing.AllocsPerRun(100, func() {
		counter++
		RotateScoredEndpoints(tied, counter)
	}); allocs != 0 {
		t.Errorf("RotateScoredEndpoints allocated %v times per run, want 0", allocs)
	}
}
