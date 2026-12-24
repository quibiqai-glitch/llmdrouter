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

// Package testutils holds stdlib-only helpers shared by package tests.
package testutils

import (
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"
)

const (
	// settleTimeout bounds how long RunMain waits for goroutines spawned
	// by tests to exit after the suite finishes. Goroutines that are
	// merely slow to observe cancellation settle well inside it; a
	// goroutine still alive after it is reported as leaked.
	settleTimeout = 2 * time.Second
	settlePoll    = 10 * time.Millisecond
	// baselineWindow is sampled for the minimum goroutine count so a
	// transient runtime goroutine does not inflate the baseline and
	// mask a real leak of the same size.
	baselineWindow = 100 * time.Millisecond
)

// Baseline returns the settled goroutine count before a test suite runs:
// the minimum observed over a short window after a GC.
func Baseline() int {
	runtime.GC()
	baseline := runtime.NumGoroutine()
	deadline := time.Now().Add(baselineWindow)
	for time.Now().Before(deadline) {
		time.Sleep(settlePoll)
		if n := runtime.NumGoroutine(); n < baseline {
			baseline = n
		}
	}
	return baseline
}

// WaitSettled polls until the goroutine count drops to baseline or the
// timeout expires. It returns the last observed count and whether the
// count settled.
func WaitSettled(baseline int, timeout time.Duration) (int, bool) {
	deadline := time.Now().Add(timeout)
	for {
		runtime.GC()
		if n := runtime.NumGoroutine(); n <= baseline {
			return n, true
		} else if time.Now().After(deadline) {
			return n, false
		}
		time.Sleep(settlePoll)
	}
}

// RunMain runs m and then fails the suite if goroutines spawned by the
// tests are still alive after the settle window. Wire it from a
// package's TestMain:
//
//	func TestMain(m *testing.M) { os.Exit(testutils.RunMain(m)) }
//
// Only wire packages whose tests must not leave background goroutines
// running; packages that start process-lifetime workers (metrics,
// informers) would need those workers stopped before this check.
func RunMain(m *testing.M) int {
	baseline := Baseline()
	if code := m.Run(); code != 0 {
		return code
	}
	if n, settled := WaitSettled(baseline, settleTimeout); !settled {
		fmt.Fprintf(os.Stderr,
			"goroutine leak: %d goroutines alive after %s settle, baseline %d\n",
			n, settleTimeout, baseline)
		buf := make([]byte, 1<<20)
		fmt.Fprintf(os.Stderr, "%s\n", buf[:runtime.Stack(buf, true)])
		return 1
	}
	return 0
}
