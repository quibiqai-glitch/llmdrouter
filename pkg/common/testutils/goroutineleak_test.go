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

package testutils

import (
	"testing"
	"time"
)

func TestWaitSettledDetectsLeakAndSettle(t *testing.T) {
	baseline := Baseline()

	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-release
	}()

	if n, settled := WaitSettled(baseline, 100*time.Millisecond); settled {
		t.Fatalf("WaitSettled settled at %d with a blocked goroutine alive, baseline %d", n, baseline)
	}

	close(release)
	<-done
	if n, settled := WaitSettled(baseline, 2*time.Second); !settled {
		t.Fatalf("WaitSettled did not settle: %d goroutines, baseline %d", n, baseline)
	}
}
