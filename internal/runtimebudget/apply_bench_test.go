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
	"path/filepath"
	"runtime/debug"
	"testing"
)

// Startup-only path: the bench pins that apply stays cheap and does not
// grow allocations. The memory proof is the docker hard-limit A/B in
// hack/memory_limit_hardlimit.py, not this number.
func BenchmarkApplyClamp(b *testing.B) {
	path := filepath.Join(b.TempDir(), "memory.max")
	if err := os.WriteFile(path, []byte("536870912\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	b.Setenv("GOMEMLIMIT", "536870912")
	prev := debug.SetMemoryLimit(-1)
	defer debug.SetMemoryLimit(prev)
	b.ReportAllocs()
	for b.Loop() {
		_ = applyFile(path)
	}
}
