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

package runtimebudget

import (
	"os"
	"sync"
	"testing"
	"time"
)

// TestPressureChurn is the epp-shaped load arm for the hard-limit
// workflow: retained heap plus concurrent body-sized churn under a
// docker memory cap. Env-gated so normal test runs skip it.
func TestPressureChurn(t *testing.T) {
	if os.Getenv("RUNTIMEBUDGET_PRESSURE") != "1" {
		t.Skip("pressure arm only")
	}
	Apply()
	retained := make([][]byte, 0, 64)
	for i := 0; i < 64; i++ { // 256MiB retained, like caches/indexes
		b := make([]byte, 4<<20)
		for j := range b {
			b[j] = byte(i)
		}
		retained = append(retained, b)
	}
	deadline := time.Now().Add(20 * time.Second)
	var wg sync.WaitGroup
	for w := 0; w < 32; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(deadline) {
				b := make([]byte, 6<<20)
				for j := 0; j < len(b); j += 4096 {
					b[j] = 1
				}
				time.Sleep(50 * time.Millisecond)
			}
		}()
	}
	wg.Wait()
	if len(retained) != 64 {
		t.Fatal("retained lost")
	}
}
