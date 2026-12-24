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

// Package runtimebudget keeps the Go soft memory limit below the cgroup
// hard limit. The chart wires GOMEMLIMIT to 100% of limits.memory for the
// EPP and sets nothing for the coordinator and pd-sidecar. The Go memory
// limit counts the heap and all other runtime-managed memory (including
// goroutine stacks), but not binary mappings, cgo/non-Go memory, kernel
// memory held for the process, mmap, or page cache charged to the cgroup,
// so a soft limit equal to the hard limit leaves zero bytes for that
// external memory before an OOMKill.
package runtimebudget

import (
	"fmt"
	"math"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
)

// retainedPercent is the share of the cgroup memory limit the Go soft
// limit may use. The remaining 10% is reserved for off-heap memory.
const retainedPercent = 90

// defaultCgroupMemoryMaxPath is the cgroup v2 hard memory limit file.
const defaultCgroupMemoryMaxPath = "/sys/fs/cgroup/memory.max"

// modeEnv selects enforce (default), shadow (report the would-be
// clamp, change nothing: the canary/harm-denominator instrument), or
// off (operator opt-out that preserves an operator-set GOMEMLIMIT,
// unlike GOMEMLIMIT=off which removes the limit entirely).
const modeEnv = "RUNTIMEBUDGET_MODE"

// metric is the fixed-schema, log-scrapeable suffix on every report:
// one startup line per process is the denominator, action=would_clamp
// in shadow mode is the numerator for clamp prevalence. bound is ok
// (positive bound read), none (memory.max is max/0: known no bound),
// or unreadable (read error or unparsable/overflow contents: bound
// unknown, not absent). Without it cgroup_max=0 conflates none with
// unreadable and prevalence over all rows is only a lower bound:
// report would_clamp over bound=ok rows, with the unreadable share
// stated separately. gomemlimit_target is the cap the
// clamp would enforce (the retained cap when the current limit is
// above it, else the current limit): without it a shadow line's
// before==after and headroom_bytes=0 carry no severity, and an
// opted-out line cannot be stratified by would-be clamp at all.
// headroom_bytes is max(0, cgroup_max-gomemlimit_after); it is 0 when
// unbounded or when the soft limit sits at/above the hard limit.
func metric(mode, action, bound string, cgroupMax, before, after, target int64) string {
	headroom := int64(0)
	if cgroupMax > 0 && cgroupMax != math.MaxInt64 && after < cgroupMax {
		headroom = cgroupMax - after
	}
	return fmt.Sprintf(" mode=%s action=%s bound=%s cgroup_max=%d gomemlimit_before=%d gomemlimit_after=%d gomemlimit_target=%d headroom_bytes=%d",
		mode, action, bound, cgroupMax, before, after, target, headroom)
}

// targetLimit is the metric's gomemlimit_target: the cap enforce
// would set, or current when no clamp would fire. It never implies
// a raise: below-cap limits report target == current.
func targetLimit(current, cgroupMax int64) int64 {
	if effective := effectiveLimit(current, cgroupMax); effective > 0 {
		return effective
	}
	return current
}

// retainedCap is exact floor(retainedPercent% of cgroupMax),
// overflow-safe: cgroupMax/100*90 truncates to 45% at cgroupMax=199.
// It is 0 when cgroupMax sets no usable bound (non-positive, unbounded,
// or so small the retained share floors to 0).
func retainedCap(cgroupMax int64) int64 {
	if cgroupMax <= 0 || cgroupMax == math.MaxInt64 {
		return 0
	}
	return cgroupMax/100*retainedPercent + (cgroupMax%100)*retainedPercent/100
}

// effectiveLimit returns the soft limit to apply, or 0 when the caller
// must change nothing: no usable cgroup bound, or the current limit is
// already at or below the retained cap. Current 0 is a deliberate
// aggressive limit (GOMEMLIMIT=0), not "unset" (unset is math.MaxInt64),
// so it is never raised. An operator-set GOMEMLIMIT below the cap is
// likewise never raised or lowered.
func effectiveLimit(current, cgroupMax int64) int64 {
	capBytes := retainedCap(cgroupMax)
	if capBytes <= 0 || current <= capBytes {
		return 0
	}
	return capBytes
}

// parseCgroupMemoryMax parses cgroup v2 memory.max contents. The literal
// "max" and unparsable contents report no bound.
func parseCgroupMemoryMax(contents string) int64 {
	contents = strings.TrimSpace(contents)
	if contents == "" || contents == "max" {
		return 0
	}
	for _, r := range contents {
		if r < '0' || r > '9' {
			return 0
		}
	}
	v, err := strconv.ParseInt(contents, 10, 64)
	if err != nil || v <= 0 {
		return 0
	}
	return v
}

// boundState classifies the cgroup read for the metric's bound field.
// Only a literal max or a zero value is known no bound (none);
// unparsable or overflowing contents mean a bound may exist but is
// unknown (unreadable), so they must not be counted as none.
func boundState(contents string, readErr error) string {
	if readErr != nil {
		return "unreadable"
	}
	if parseCgroupMemoryMax(contents) > 0 {
		return "ok"
	}
	trimmed := strings.TrimSpace(contents)
	if trimmed == "max" || (trimmed != "" && strings.Trim(trimmed, "0") == "") {
		return "none"
	}
	return "unreadable"
}

// Apply clamps the Go soft memory limit to the cgroup v2 hard limit
// at defaultCgroupMemoryMaxPath and returns a one-line report for
// startup logging. It is the package's only exported symbol: callers
// cannot pass a wrong path, and the decision helpers stay unexported.
func Apply() string { return apply(defaultCgroupMemoryMaxPath) }

// apply reads the cgroup limit at path and lowers the Go soft memory
// limit to effectiveLimit when that is below the current limit. An
// explicit GOMEMLIMIT=off is respected and never overridden. Any read
// failure reports no bound and changes nothing: local runs without a
// cgroup limit keep the runtime default.
func apply(path string) string {
	mode := os.Getenv(modeEnv)
	if mode == "" {
		mode = "enforce"
	}
	current := debug.SetMemoryLimit(-1)
	// Read the cgroup bound before the mode/opt-out branches: every
	// startup line is a harm-denominator row, so an opted-out or
	// invalid-mode line must still carry the real cgroup_max and
	// would-be target instead of cgroup_max=0, or prevalence among
	// exactly the unprotected population is unmeasurable.
	raw, readErr := os.ReadFile(path)
	cgroupMax := int64(0)
	if readErr == nil {
		cgroupMax = parseCgroupMemoryMax(string(raw))
	}
	bound := boundState(string(raw), readErr)
	target := targetLimit(current, cgroupMax)
	switch mode {
	case "enforce", "shadow":
	case "off":
		return "runtimebudget: " + modeEnv + "=off, soft limit unchanged, NOT protected by clamp" +
			metric(mode, "opted_out", bound, cgroupMax, current, current, target)
	default:
		// An explicit but invalid mode is a config error: do not
		// override the operator on a typo, and never echo the
		// value (log injection, as with GOMEMLIMIT below).
		return "runtimebudget: " + modeEnv + " invalid (want enforce, shadow, or off), soft limit unchanged, NOT protected by clamp" +
			metric("invalid", "unchanged", bound, cgroupMax, current, current, target)
	}
	if readErr != nil {
		return fmt.Sprintf("runtimebudget: cgroup limit unreadable (%v), soft limit unchanged, NOT protected by clamp", readErr) +
			metric(mode, "unchanged", bound, 0, current, current, current)
	}
	if cgroupMax == 0 {
		if bound == "unreadable" {
			return fmt.Sprintf("runtimebudget: cgroup limit unparsable, gomemlimit=%d soft limit unchanged, NOT protected by clamp", current) +
				metric(mode, "unchanged", bound, cgroupMax, current, current, current)
		}
		return fmt.Sprintf("runtimebudget: no cgroup bound (memory.max=max or 0), gomemlimit=%d soft limit unchanged, NOT protected by clamp", current) +
			metric(mode, "unchanged", bound, cgroupMax, current, current, current)
	}
	if cgroupMax == math.MaxInt64 {
		return fmt.Sprintf("runtimebudget: cgroupMax=%d effectively unbounded, gomemlimit=%d soft limit unchanged, NOT protected by clamp", cgroupMax, current) +
			metric(mode, "unchanged", bound, cgroupMax, current, current, current)
	}
	if retainedCap(cgroupMax) <= 0 {
		return fmt.Sprintf("runtimebudget: cgroupMax=%d too small for %d%% cap, gomemlimit=%d soft limit unchanged, NOT protected by clamp", cgroupMax, retainedPercent, current) +
			metric(mode, "unchanged", bound, cgroupMax, current, current, current)
	}
	effective := effectiveLimit(current, cgroupMax)
	if effective == 0 {
		return fmt.Sprintf("runtimebudget: cgroupMax=%d gomemlimit=%d at or below %d%% cap, soft limit unchanged", cgroupMax, current, retainedPercent) +
			metric(mode, "unchanged", bound, cgroupMax, current, current, current)
	}
	if mode == "shadow" {
		// Shadow counts GOMEMLIMIT=off too: it changes nothing, and
		// the off population (before=MaxInt64) is the most exposed
		// stratum of the harm numerator, not a row to hide.
		return fmt.Sprintf("runtimebudget: shadow, would clamp cgroupMax=%d gomemlimit %d -> %d (%d%% of cgroup limit), soft limit unchanged, NOT protected by clamp", cgroupMax, current, effective, retainedPercent) +
			metric(mode, "would_clamp", bound, cgroupMax, current, current, effective)
	}
	if os.Getenv("GOMEMLIMIT") == "off" {
		return "runtimebudget: GOMEMLIMIT=off, soft limit unchanged, NOT protected by clamp" +
			metric(mode, "unchanged", bound, cgroupMax, current, current, effective)
	}
	return clampLimit(cgroupMax, effective)
}

// clampLimit sets the soft limit to effective unless the limit in
// force at set time is already at or below it. SetMemoryLimit returns
// the previous limit: if that is at or below the cap, a concurrent
// setter lowered the limit after Apply read it, so restore it and
// never raise a limit Apply did not observe. The restore itself can
// still race a third setter (the runtime API has no
// compare-and-swap), so this narrows the window to the restore, it
// does not eliminate it.
func clampLimit(cgroupMax, effective int64) string {
	prev := debug.SetMemoryLimit(effective)
	if prev <= effective {
		debug.SetMemoryLimit(prev)
		return fmt.Sprintf("runtimebudget: cgroupMax=%d gomemlimit=%d at or below %d%% cap, soft limit unchanged", cgroupMax, prev, retainedPercent) +
			metric("enforce", "unchanged", "ok", cgroupMax, prev, prev, prev)
	}
	note := ""
	if env := os.Getenv("GOMEMLIMIT"); env != "" {
		// The env value need not equal prev (a setter may have
		// changed the limit after startup), so report it as set,
		// not as the value that was overridden. Only echo values
		// in the runtime's own syntax (digits plus a size suffix):
		// anything else could inject extra startup log lines.
		safe := true
		for _, r := range env {
			if (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') {
				safe = false
				break
			}
		}
		if safe {
			note = fmt.Sprintf(" (GOMEMLIMIT=%s set; set %s=off to opt out)", env, modeEnv)
		} else {
			note = " (GOMEMLIMIT set; set " + modeEnv + "=off to opt out)"
		}
	}
	return fmt.Sprintf("runtimebudget: cgroupMax=%d gomemlimit %d -> %d (%d%% of cgroup limit)%s", cgroupMax, prev, effective, retainedPercent, note) +
		metric("enforce", "clamped", "ok", cgroupMax, prev, effective, effective)
}
