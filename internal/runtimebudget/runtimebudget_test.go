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
	"math"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const giB = int64(1) << 30

// applyFile is the test seam: production Apply reads only the fixed
// cgroup path, so tests read their temp file here and pass the
// contents (and any read error) in.
func applyFile(path string) string {
	raw, err := os.ReadFile(path)
	return apply(raw, err)
}

func TestEffectiveLimit(t *testing.T) {
	tests := []struct {
		name      string
		current   int64
		cgroupMax int64
		want      int64
	}{
		{name: "chart_100_percent_clamped", current: 16 * giB, cgroupMax: 16 * giB, want: 15461882265}, // floor(0.9*16GiB), literal oracle
		{name: "512MiB_exact", current: 536870912, cgroupMax: 536870912, want: 483183820},
		{name: "tiny_199", current: 10000, cgroupMax: 199, want: 179},
		{name: "at_cap_unchanged", current: 483183820, cgroupMax: 536870912, want: 0},
		{name: "cap_plus_one_clamped", current: 483183821, cgroupMax: 536870912, want: 483183820},
		{name: "unset_limit_gets_cap", current: math.MaxInt64, cgroupMax: 8 * giB, want: 7730941132},
		{name: "operator_below_cap_unchanged", current: 8 * giB, cgroupMax: 16 * giB, want: 0},
		{name: "no_cgroup_bound", current: 16 * giB, cgroupMax: 0, want: 0},
		{name: "unbounded_cgroup", current: math.MaxInt64, cgroupMax: math.MaxInt64, want: 0},
		{name: "zero_current_never_raised", current: 0, cgroupMax: 536870912, want: 0},
		{name: "negative_current_unchanged", current: -5, cgroupMax: 536870912, want: 0},
		{name: "tiny_cgroup_cap_floors_to_zero", current: 536870912, cgroupMax: 1, want: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := effectiveLimit(tc.current, tc.cgroupMax); got != tc.want {
				t.Fatalf("effectiveLimit(%d, %d) = %d, want %d", tc.current, tc.cgroupMax, got, tc.want)
			}
		})
	}
}

func TestParseCgroupMemoryMax(t *testing.T) {
	tests := []struct {
		contents string
		want     int64
	}{
		{contents: "17179869184\n", want: 16 * giB},
		{contents: "max\n", want: 0},
		{contents: "", want: 0},
		{contents: "garbage", want: 0},
		{contents: "-1", want: 0},
		{contents: "+123", want: 0},
		{contents: "12 3", want: 0},
		{contents: "99999999999999999999999", want: 0}, // overflow: fail open, no bound
	}
	for _, tc := range tests {
		if got := parseCgroupMemoryMax(tc.contents); got != tc.want {
			t.Fatalf("parseCgroupMemoryMax(%q) = %d, want %d", tc.contents, got, tc.want)
		}
	}
}

func TestApplyClampsAndRespectsOff(t *testing.T) {
	prev := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })
	t.Setenv("GOMEMLIMIT", "")
	t.Setenv(modeEnv, "") // isolate from runner env (e.g. =off)
	path := filepath.Join(t.TempDir(), "memory.max")
	if err := os.WriteFile(path, []byte("17179869184\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	debug.SetMemoryLimit(16 * giB)
	report := applyFile(path)
	if got, want := debug.SetMemoryLimit(-1), int64(15461882265); got != want {
		t.Fatalf("after Apply limit = %d, want %d (report %q)", got, want, report)
	}
	t.Setenv("GOMEMLIMIT", "off")
	debug.SetMemoryLimit(16 * giB)
	_ = applyFile(path)
	if got := debug.SetMemoryLimit(-1); got != 16*giB {
		t.Fatalf("GOMEMLIMIT=off overridden: limit = %d", got)
	}
	// Read-error branch must run with GOMEMLIMIT not off, else the
	// off check returns first and this branch is untested.
	t.Setenv("GOMEMLIMIT", "")
	t.Setenv(modeEnv, "")
	debug.SetMemoryLimit(16 * giB)
	if report := applyFile(filepath.Join(t.TempDir(), "missing")); !strings.Contains(report, "unreadable") || !strings.Contains(report, "NOT protected") {
		t.Fatalf("missing cgroup file report = %q, want unreadable", report)
	}
	if got := debug.SetMemoryLimit(-1); got != 16*giB {
		t.Fatalf("read error changed limit: %d", got)
	}
	// No bound must not claim protection.
	noBound := filepath.Join(t.TempDir(), "memory.max")
	if err := os.WriteFile(noBound, []byte("max\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if report := applyFile(noBound); !strings.Contains(report, "no cgroup bound") || strings.Contains(report, "at or below") {
		t.Fatalf("no-bound report = %q", report)
	}
	// Operator value above cap: lowered, and the report says so.
	t.Setenv("GOMEMLIMIT", "17179869184")
	debug.SetMemoryLimit(16 * giB)
	if report := applyFile(path); !strings.Contains(report, "GOMEMLIMIT=17179869184 set") {
		t.Fatalf("operator override not reported: %q", report)
	}
	// Tiny cgroup whose cap floors to 0 must not claim protection.
	t.Setenv("GOMEMLIMIT", "")
	t.Setenv(modeEnv, "")
	tiny := filepath.Join(t.TempDir(), "memory.max")
	if err := os.WriteFile(tiny, []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	debug.SetMemoryLimit(536870912)
	if report := applyFile(tiny); !strings.Contains(report, "NOT protected") || strings.Contains(report, "at or below") {
		t.Fatalf("tiny cgroup report = %q", report)
	}
	if got := debug.SetMemoryLimit(-1); got != 536870912 {
		t.Fatalf("tiny cgroup changed limit: %d", got)
	}
	// GOMEMLIMIT=0 is deliberate, never raised to the cap.
	debug.SetMemoryLimit(0)
	_ = applyFile(path)
	if got := debug.SetMemoryLimit(-1); got != 0 {
		t.Fatalf("zero limit raised to %d", got)
	}
	// Idempotent: second Apply at cap changes nothing.
	debug.SetMemoryLimit(15461882265)
	if report := applyFile(path); !strings.Contains(report, "at or below") {
		t.Fatalf("second Apply report = %q", report)
	}
}

func TestEffectiveLimitProperty(t *testing.T) {
	// Never raises, never exceeds cgroup, monotonic in cgroupMax.
	prevCap := int64(-1)
	for _, cgroupMax := range []int64{1, 9, 10, 99, 100, 199, 1000, 1 << 20, 512 << 20, 16 * giB, math.MaxInt64 - 1} {
		for _, current := range []int64{-5, 0, 1, 179, 483183820, 16 * giB, math.MaxInt64} {
			got := effectiveLimit(current, cgroupMax)
			if got < 0 || got > cgroupMax {
				t.Fatalf("effectiveLimit(%d,%d)=%d out of range", current, cgroupMax, got)
			}
			if got != 0 && current < math.MaxInt64 && got >= current {
				t.Fatalf("effectiveLimit(%d,%d)=%d raises limit", current, cgroupMax, got)
			}
		}
		if cap := effectiveLimit(math.MaxInt64, cgroupMax); cap < prevCap {
			t.Fatalf("cap not monotonic at %d: %d < %d", cgroupMax, cap, prevCap)
		} else {
			prevCap = cap
		}
	}
}

func TestEffectiveLimitPropertySweep(t *testing.T) {
	// 20000 deterministic pseudo-random cases (LCG, no seed dependence):
	// never raises (incl. current 0), result 0 or <= cgroupMax and < current.
	state := uint64(0x9e3779b97f4a7c15)
	next := func() uint64 { state = state*6364136223846793005 + 1442695040888963407; return state >> 11 }
	for i := 0; i < 20000; i++ {
		cgroupMax := int64(next() % (64 << 30))
		current := int64(next() % (64 << 30))
		if i%97 == 0 {
			current = 0
		}
		if i%89 == 0 {
			current = math.MaxInt64
		}
		got := effectiveLimit(current, cgroupMax)
		if got < 0 || got > cgroupMax {
			t.Fatalf("effectiveLimit(%d,%d)=%d out of range", current, cgroupMax, got)
		}
		if got != 0 && current != math.MaxInt64 && got >= current {
			t.Fatalf("effectiveLimit(%d,%d)=%d raises limit", current, cgroupMax, got)
		}
	}
}

func TestApplyConcurrent(t *testing.T) {
	prev := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })
	t.Setenv("GOMEMLIMIT", "")
	t.Setenv(modeEnv, "")
	path := filepath.Join(t.TempDir(), "memory.max")
	if err := os.WriteFile(path, []byte("17179869184\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	debug.SetMemoryLimit(16 * giB)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = applyFile(path) }()
	}
	wg.Wait()
	if got, want := debug.SetMemoryLimit(-1), int64(15461882265); got != want {
		t.Fatalf("concurrent Apply limit = %d, want %d", got, want)
	}
}

func TestApplyUnboundedAndZeroReports(t *testing.T) {
	prev := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })
	t.Setenv("GOMEMLIMIT", "")
	t.Setenv(modeEnv, "")
	path := filepath.Join(t.TempDir(), "memory.max")
	// MaxInt64 is effectively unbounded, not "too small".
	if err := os.WriteFile(path, []byte("9223372036854775807\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	debug.SetMemoryLimit(16 * giB)
	if report := applyFile(path); !strings.Contains(report, "effectively unbounded") || strings.Contains(report, "too small") {
		t.Fatalf("unbounded report = %q", report)
	}
	if got := debug.SetMemoryLimit(-1); got != 16*giB {
		t.Fatalf("unbounded cgroup changed limit: %d", got)
	}
	// memory.max=0 is a bound of zero, reported as no usable bound.
	if err := os.WriteFile(path, []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if report := applyFile(path); !strings.Contains(report, "NOT protected") {
		t.Fatalf("zero cgroup report = %q", report)
	}
}

func TestApplyNeverRaisesConcurrentLower(t *testing.T) {
	// A concurrent setter lowering the limit to 1GiB must never be
	// raised back to the cap by Apply, whatever the interleaving:
	// with the prev-check every interleaving ends at 1GiB.
	prev := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })
	t.Setenv("GOMEMLIMIT", "")
	t.Setenv(modeEnv, "")
	path := filepath.Join(t.TempDir(), "memory.max")
	if err := os.WriteFile(path, []byte("17179869184\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2000; i++ {
		debug.SetMemoryLimit(16 * giB)
		done := make(chan struct{})
		go func() { defer close(done); _ = applyFile(path) }()
		runtime.Gosched() // let Apply read current before the lower lands
		debug.SetMemoryLimit(1 * giB)
		<-done
		if got := debug.SetMemoryLimit(-1); got != 1*giB {
			t.Fatalf("iter %d: limit = %d, want %d (concurrent lower raised)", i, got, 1*giB)
		}
	}
}

func TestClampLimitStaleReadNeverRaises(t *testing.T) {
	// Deterministic form of the concurrent-lower race: Apply read
	// 16GiB, a concurrent setter then lowered the limit to 1GiB, and
	// clampLimit runs with the stale cap. It must restore 1GiB, not
	// raise it to the cap. (The goroutine form rarely enters this
	// window and left the restore branch uncovered.)
	prev := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })
	t.Setenv("GOMEMLIMIT", "")
	t.Setenv(modeEnv, "")
	debug.SetMemoryLimit(1 * giB)
	report := clampLimit(16*giB, 15461882265)
	if got := debug.SetMemoryLimit(-1); got != 1*giB {
		t.Fatalf("stale-read clamp raised limit to %d, want %d (report %q)", got, 1*giB, report)
	}
	if !strings.Contains(report, "at or below") {
		t.Fatalf("stale-read report = %q", report)
	}
	// Env note must not claim the env value was overridden when it
	// differs from the limit actually replaced.
	t.Setenv("GOMEMLIMIT", "1073741824")
	debug.SetMemoryLimit(16 * giB)
	report = clampLimit(16*giB, 15461882265)
	if strings.Contains(report, "overridden") || !strings.Contains(report, "GOMEMLIMIT=1073741824 set") {
		t.Fatalf("env-mismatch report = %q", report)
	}
	// An env value outside the runtime syntax must not be echoed:
	// a newline in it would inject a fake startup log line.
	t.Setenv("GOMEMLIMIT", "1\nFAKE")
	debug.SetMemoryLimit(16 * giB)
	report = clampLimit(16*giB, 15461882265)
	if strings.Contains(report, "\n") || strings.Contains(report, "FAKE") || !strings.Contains(report, "GOMEMLIMIT set") {
		t.Fatalf("env-injection report = %q", report)
	}
}

func FuzzParseCgroupMemoryMax(f *testing.F) {
	for _, seed := range []string{"max\n", "17179869184\n", "", "garbage", "+123", "99999999999999999999999"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, contents string) {
		got := parseCgroupMemoryMax(contents)
		if got < 0 {
			t.Fatalf("parseCgroupMemoryMax(%q) = %d < 0", contents, got)
		}
		if got > 0 {
			trimmed := strings.TrimSpace(contents)
			v, err := strconv.ParseInt(trimmed, 10, 64)
			if err != nil || v != got {
				t.Fatalf("parseCgroupMemoryMax(%q) = %d, oracle %d err %v", contents, got, v, err)
			}
		}
	})
}

func TestApplyShadowOffInvalidAndMetric(t *testing.T) {
	prev := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })
	t.Setenv("GOMEMLIMIT", "17179869184")
	path := filepath.Join(t.TempDir(), "memory.max")
	if err := os.WriteFile(path, []byte("17179869184\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Shadow: would-clamp reported with metric, limit untouched.
	t.Setenv(modeEnv, "shadow")
	debug.SetMemoryLimit(16 * giB)
	report := applyFile(path)
	if got := debug.SetMemoryLimit(-1); got != 16*giB {
		t.Fatalf("shadow changed limit to %d (report %q)", got, report)
	}
	for _, want := range []string{"would clamp", "NOT protected", "mode=shadow action=would_clamp",
		"cgroup_max=17179869184", "gomemlimit_before=17179869184", "gomemlimit_after=17179869184",
		"gomemlimit_target=15461882265", "headroom_bytes=0"} {
		if !strings.Contains(report, want) {
			t.Fatalf("shadow report %q missing %q", report, want)
		}
	}
	// Off: opt-out preserves the operator limit (unlike GOMEMLIMIT=off).
	t.Setenv(modeEnv, "off")
	debug.SetMemoryLimit(16 * giB)
	report = applyFile(path)
	if got := debug.SetMemoryLimit(-1); got != 16*giB {
		t.Fatalf("mode=off changed limit to %d (report %q)", got, report)
	}
	if !strings.Contains(report, "action=opted_out") || !strings.Contains(report, "NOT protected") ||
		!strings.Contains(report, "cgroup_max=17179869184") ||
		!strings.Contains(report, "gomemlimit_target=15461882265") {
		t.Fatalf("off report = %q", report)
	}
	// Invalid mode: no override on a typo, value never echoed.
	t.Setenv(modeEnv, "shdaow\nFAKE")
	debug.SetMemoryLimit(16 * giB)
	report = applyFile(path)
	if got := debug.SetMemoryLimit(-1); got != 16*giB {
		t.Fatalf("invalid mode changed limit to %d (report %q)", got, report)
	}
	if strings.Contains(report, "FAKE") || strings.Contains(report, "\n") ||
		!strings.Contains(report, "mode=invalid action=unchanged") ||
		!strings.Contains(report, "cgroup_max=17179869184") ||
		!strings.Contains(report, "gomemlimit_target=15461882265") {
		t.Fatalf("invalid report = %q", report)
	}
	// Enforce metric: exact headroom oracle 17179869184-15461882265.
	t.Setenv(modeEnv, "")
	debug.SetMemoryLimit(16 * giB)
	report = applyFile(path)
	for _, want := range []string{"mode=enforce action=clamped", "gomemlimit_after=15461882265",
		"gomemlimit_target=15461882265", "headroom_bytes=1717986919", "RUNTIMEBUDGET_MODE=off to opt out"} {
		if !strings.Contains(report, want) {
			t.Fatalf("enforce report %q missing %q", report, want)
		}
	}
	// GOMEMLIMIT=off is the most exposed stratum: shadow must count
	// it in the would_clamp numerator (before=MaxInt64), enforce must
	// respect it but still emit the real cgroup/target denominator.
	t.Setenv("GOMEMLIMIT", "off")
	t.Setenv(modeEnv, "shadow")
	debug.SetMemoryLimit(math.MaxInt64)
	report = applyFile(path)
	if got := debug.SetMemoryLimit(-1); got != math.MaxInt64 {
		t.Fatalf("shadow+GOMEMLIMIT=off changed limit to %d (report %q)", got, report)
	}
	for _, want := range []string{"mode=shadow action=would_clamp", "cgroup_max=17179869184",
		"gomemlimit_before=9223372036854775807", "gomemlimit_target=15461882265"} {
		if !strings.Contains(report, want) {
			t.Fatalf("shadow+GOMEMLIMIT=off report %q missing %q", report, want)
		}
	}
	t.Setenv(modeEnv, "")
	debug.SetMemoryLimit(math.MaxInt64)
	report = applyFile(path)
	if got := debug.SetMemoryLimit(-1); got != math.MaxInt64 {
		t.Fatalf("enforce+GOMEMLIMIT=off changed limit to %d (report %q)", got, report)
	}
	for _, want := range []string{"GOMEMLIMIT=off", "NOT protected", "mode=enforce action=unchanged",
		"cgroup_max=17179869184", "gomemlimit_target=15461882265"} {
		if !strings.Contains(report, want) {
			t.Fatalf("enforce+GOMEMLIMIT=off report %q missing %q", report, want)
		}
	}
}

func TestApplyBoundField(t *testing.T) {
	// F25: cgroup_max=0 alone cannot distinguish "no bound exists"
	// from "bound exists but unreadable", so shadow-mode usage was
	// only a lower bound. Every metric line must carry
	// bound=ok|unreadable|none: ok = positive bound read, none =
	// memory.max is max/0 (known no bound), unreadable = read error
	// or unparsable/overflow contents (bound unknown, not absent).
	prev := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })
	t.Setenv("GOMEMLIMIT", "")
	write := func(contents string) string {
		path := filepath.Join(t.TempDir(), "memory.max")
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	missing := filepath.Join(t.TempDir(), "missing")
	cases := []struct {
		name, mode, path, want string
	}{
		{"ok_shadow", "shadow", write("17179869184\n"), "bound=ok cgroup_max=17179869184"},
		{"ok_off", "off", write("17179869184\n"), "bound=ok cgroup_max=17179869184"},
		{"ok_invalid", "shdaow", write("17179869184\n"), "bound=ok cgroup_max=17179869184"},
		{"ok_tiny", "", write("1\n"), "bound=ok cgroup_max=1"},
		{"ok_unbounded", "", write("9223372036854775807\n"), "bound=ok cgroup_max=9223372036854775807"},
		{"unreadable_enforce", "", missing, "bound=unreadable cgroup_max=0"},
		{"unreadable_shadow", "shadow", missing, "bound=unreadable cgroup_max=0"},
		{"unreadable_off", "off", missing, "bound=unreadable cgroup_max=0"},
		{"unreadable_invalid", "shdaow", missing, "bound=unreadable cgroup_max=0"},
		{"unreadable_garbage", "shadow", write("garbage\n"), "bound=unreadable cgroup_max=0"},
		{"unreadable_overflow", "shadow", write("99999999999999999999999\n"), "bound=unreadable cgroup_max=0"},
		{"none_max_shadow", "shadow", write("max\n"), "bound=none cgroup_max=0"},
		{"none_max_off", "off", write("max\n"), "bound=none cgroup_max=0"},
		{"none_max_invalid", "shdaow", write("max\n"), "bound=none cgroup_max=0"},
		{"none_zero", "", write("0\n"), "bound=none cgroup_max=0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(modeEnv, tc.mode)
			debug.SetMemoryLimit(16 * giB)
			report := applyFile(tc.path)
			if !strings.Contains(report, tc.want) || strings.Count(report, "bound=") != 1 {
				t.Fatalf("report = %q, want exactly one %q", report, tc.want)
			}
			if !strings.Contains(report, "NOT protected") {
				t.Fatalf("report = %q, want NOT protected", report)
			}
			if got := debug.SetMemoryLimit(-1); got != 16*giB {
				t.Fatalf("limit changed to %d (report %q)", got, report)
			}
		})
	}
	// Enforce clamp line is bound=ok by construction.
	t.Setenv(modeEnv, "")
	debug.SetMemoryLimit(16 * giB)
	if report := applyFile(write("17179869184\n")); !strings.Contains(report, "action=clamped bound=ok cgroup_max=17179869184") {
		t.Fatalf("clamped report = %q", report)
	}
}
