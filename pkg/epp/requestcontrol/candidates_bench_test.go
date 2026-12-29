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

package requestcontrol

import (
	"context"
	"fmt"
	"testing"

	"k8s.io/apimachinery/pkg/types"

	"github.com/llm-d/llm-d-router/pkg/epp/datalayer"
	"github.com/llm-d/llm-d-router/pkg/epp/datastore"
	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
)

// BenchmarkLocateAll measures the all-endpoints Locate path against a real
// datastore. The copy-control rows call PodList(AllPodsPredicate), the
// previous Locate implementation, in the same binary so the allocation
// delta is falsifiable without a second checkout: locate must report
// exactly one fewer alloc/op and 16 fewer B/op per endpoint than
// copy-control at every size. The subset row is the unchanged filtered
// path as a control.
func BenchmarkLocateAll(b *testing.B) {
	for _, endpoints := range []int{10, 100, 500, 1000} {
		ctx := context.Background()
		ds := datastore.NewDatastore(ctx, &datalayer.FakeEndpointFactory{})
		for i := range endpoints {
			name := fmt.Sprintf("ep-%d", i)
			ds.EndpointUpsert(ctx, &fwkdl.EndpointMetadata{
				ID:      types.NamespacedName{Name: name, Namespace: "default"},
				Name:    name,
				Address: fmt.Sprintf("10.0.%d.%d", i/256, i%256),
				Port:    "8000",
			})
		}
		if got := len(ds.PodListAll()); got != endpoints {
			b.Fatalf("seeded %d endpoints, PodListAll returned %d", endpoints, got)
		}
		candidates := NewDatastoreEndpointCandidates(ds)

		b.Run(fmt.Sprintf("endpoints=%d/locate", endpoints), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if got := candidates.Locate(ctx, nil); len(got) != endpoints {
					b.Fatalf("Locate returned %d endpoints, want %d", len(got), endpoints)
				}
			}
		})
		b.Run(fmt.Sprintf("endpoints=%d/copy-control", endpoints), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if got := ds.PodList(datastore.AllPodsPredicate); len(got) != endpoints {
					b.Fatalf("PodList returned %d endpoints, want %d", len(got), endpoints)
				}
			}
		})
		if endpoints == 100 {
			subset := makeMetadataWithSubset([]any{"10.0.0.1:8000"})
			b.Run("endpoints=100/subset-control", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if got := candidates.Locate(ctx, subset); len(got) != 1 {
						b.Fatalf("subset Locate returned %d endpoints, want 1", len(got))
					}
				}
			})
		}
	}
}
