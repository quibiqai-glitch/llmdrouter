#!/usr/bin/env bash
#
# Copyright 2026 The llm-d Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
# Interleaved base/PR benchmark gate.
#
# Usage: hack/bench-gate.sh <base-dir> <pr-dir> <out-dir>
#
# Pre-compiles one test binary per selected package for base and PR, then
# alternates base and PR runs on the same machine so slow drift in the
# host affects both sides, flipping AB/BA order each round so position
# bias cancels too. ROUNDS (default 11) includes WARMUP_ROUNDS
# (default 1) discarded rounds, keeping 10 samples per side; use 20 or
# more kept samples before claiming a speedup. MIN_SAMPLES (default 8)
# is the checker floor per side; lower it only for smoke runs.
# BENCHTIME (default
# 100ms) is passed to each benchmark. In the default A/B mode the
# gate fails only on a median allocs/op increase; claim runs also
# fail on a B/op increase and A/A runs fail on B/op movement in
# either direction (see bench_gate_check.py). ns/op is reported via
# benchstat when available and never fails the gate on a shared runner.
# Writes base.txt, pr.txt, summary.md, heap escape files, and a static
# index.html report (bench_report.py) into the output directory.
#
# TAIL (default 1) adds an open-loop tail-latency pass
# (BenchmarkFlowController_OpenLoopTail, cpu=2, TAIL_ROUNDS default 5
# interleaved rounds per side, benchtime=1x). Tail percentiles are
# report-only: wall-clock tails on a shared runner are not a gate. The
# pass fails only if a run errors or reports errors > 0, meaning
# requests did not dispatch. A base tree without the benchmark (the PR
# that introduces it) reports that instead of failing.
# After the timed rounds, a PROFILE pass (default on, PROFILE=0 to skip)
# re-runs contention benchmarks at cpu=4 with mutex/block profiling and
# appends pprof text diffs to the summary. It is diagnostic only: every
# command is time-bounded and failure-tolerant, and the exit status is
# always the allocation gate status. TRACE=1 also captures execution
# traces in the same pass; it is off by default.
# PROFILE (default 1) adds a report-only CPU/memory profile pass: one
# PROFILE_BENCHTIME (default 1s) run per side and package collecting
# -test.cpuprofile/-test.memprofile, pprof top and diff_base text under
# profiles/, an allocation-site delta table, and test binary sizes.
# Profile failures never change the gate result.

set -euo pipefail

BASE_DIR=${1:?usage: bench-gate.sh <base-dir> <pr-dir> <out-dir>}
PR_DIR=${2:?usage: bench-gate.sh <base-dir> <pr-dir> <out-dir>}
OUT_DIR=${3:?usage: bench-gate.sh <base-dir> <pr-dir> <out-dir>}
ROUNDS=${ROUNDS:-11}
WARMUP_ROUNDS=${WARMUP_ROUNDS:-1}
MIN_SAMPLES=${MIN_SAMPLES:-8}
BENCHTIME=${BENCHTIME:-100ms}
ESCAPE=${ESCAPE:-1}
TAIL=${TAIL:-1}
TAIL_ROUNDS=${TAIL_ROUNDS:-5}
PROFILE=${PROFILE:-1}
TRACE=${TRACE:-0}
PROFILE_BENCHTIME=${PROFILE_BENCHTIME:-1s}
PROFILE_BUDGET_S=${PROFILE_BUDGET_S:-120}
MODE=${MODE:-ab}
CLAIM=${CLAIM:-0}
BASE_REF=${BASE_REF:-unknown}
HEAD_SHA=${HEAD_SHA:-unknown}
BASE_SHA=${BASE_SHA:-unknown}
case "$MODE" in ab|aa) ;; *) echo "bad MODE: $MODE" >&2; exit 2;; esac
case "$CLAIM" in 0|1) ;; *) echo "bad CLAIM: $CLAIM" >&2; exit 2;; esac
for v in ROUNDS WARMUP_ROUNDS MIN_SAMPLES; do
  case "${!v}" in ''|*[!0-9]*) echo "bad $v: ${!v}" >&2; exit 2;; esac
done
# Single claim derivation/validation site (workflow and local runs).
# A claim needs 20 kept rounds and benchtime >= 500ms; anything else
# labelled claim is a broken measurement, not a warn-only run.
if [ "$CLAIM" = 1 ]; then
  [ "$MODE" = ab ] || { echo "claim requires MODE=ab" >&2; exit 2; }
  [ "$((ROUNDS - WARMUP_ROUNDS))" -ge 20 ] || {
    echo "claim requires at least 20 kept rounds (ROUNDS-WARMUP_ROUNDS)" >&2; exit 2; }
  # Go duration syntax: 500ms, 0.5s, 1s, 1.5s, 1m all valid -benchtime.
  bt_ms=$(awk -v d="$BENCHTIME" 'BEGIN {
    if (d ~ /^[0-9]+(\.[0-9]+)?ms$/) { sub(/ms$/, "", d); print d + 0 }
    else if (d ~ /^[0-9]+(\.[0-9]+)?s$/) { sub(/s$/, "", d); print d * 1000 }
    else if (d ~ /^[0-9]+(\.[0-9]+)?m$/) { sub(/m$/, "", d); print d * 60000 }
    else print 0 }')
  bt_ms=${bt_ms%.*}
  [ "$bt_ms" -ge 500 ] || { echo "claim requires BENCHTIME>=500ms" >&2; exit 2; }
fi
if [ "$MODE" = aa ]; then
  case "$HEAD_SHA" in ''|unknown) echo "aa requires HEAD_SHA" >&2; exit 2;; esac
  [ "$HEAD_SHA" = "$BASE_SHA" ] || {
    echo "mode=aa but head $HEAD_SHA != base $BASE_SHA" >&2; exit 2; }
fi
# EXTRA_SELECTION: space-separated pkg|regex entries from the changed-file
# selector; capped at 3 so a wide PR cannot become the nightly suite.
EXTRA_SELECTION=${EXTRA_SELECTION:-}
BENCH_TYPES=${BENCH_TYPES:-perf}
case "$BENCH_TYPES" in perf|correctness|chart|system) ;;
  *) echo "bad BENCH_TYPES: $BENCH_TYPES" >&2; exit 2;; esac

# Hot-path packages with deterministic, service-free benchmarks. Sub-cases
# are named explicitly so the gate stays in single-digit minutes; the
# nightly workflow covers the full benchmark set. Benchmarks whose
# allocs/op depends on iteration count or goroutine scheduling are left
# out (index Add grows the index every iteration; queue HighContention
# races producers against consumers): both moved in A/A runs.
# Format: <package>|<benchmark regex>
SELECTION=(
  "pkg/kvcache/kvblock|BenchmarkInMemoryIndexLookup/keys=3750/pods=8/filtered=false|BenchmarkTokensToKVBlockKeysXXH64"
  "pkg/epp/flowcontrol/queue|BenchmarkQueues/PriorityQueue/AddPeekRemove|BenchmarkQueues/PriorityQueue/AddRemove|BenchmarkQueues/PriorityQueue/BulkAddThenBulkRemove"
  "pkg/common/request|BenchmarkDecodeRequestBody/Chat64KiB|BenchmarkMarshalRequestBody/Chat64KiB_PrefillDecode/MarshalRequestBody"
  "pkg/epp/framework/plugins/requesthandling/dataproducer/approximateprefix|BenchmarkHashLRUContainsHit|BenchmarkProduce/disjoint/pods=96|BenchmarkProduce/hotspot/pods=96"
  "pkg/epp/framework/plugins/datalayer/cross_plugin/p2p|BenchmarkApplyUnchangedRefresh|BenchmarkSetBatchUnchanged/endpoints=32|BenchmarkSendHeartbeat|BenchmarkExpireNoop/peers=8|BenchmarkRefreshAggregate/peers=8"
  "pkg/epp/framework/plugins/datalayer/discovery/endpointslice|BenchmarkSliceChurn/unchanged_refresh/endpoints=1000|BenchmarkSliceChurn/one_endpoint_flip/endpoints=1000"
)

# Contention benchmarks for the profile pass. These are excluded from the
# timed gate because their allocs/op is scheduling-dependent, which is
# exactly what makes them useful for mutex/block profiles. One named
# sub-case each keeps the pass bounded. Same format as SELECTION; every
# package here must also appear in SELECTION so its test binary exists.
PROFILE_SELECTION=(
  "pkg/epp/flowcontrol/queue|BenchmarkQueues/PriorityQueue/HighContention$|BenchmarkQueues/PriorityQueue/AddRemove$"
  "pkg/kvcache/kvblock|BenchmarkInMemoryIndexGetRequestKeyContention/writers=4$|BenchmarkInMemoryIndexConcurrentRead/lookup/writers=4/readers=4$"
  "pkg/epp/framework/plugins/requesthandling/dataproducer/approximateprefix|BenchmarkParallel/cycle/hotspot/pods=96$"
)

if [ -n "$EXTRA_SELECTION" ]; then
  extra_count=0
  extra_added=0
  for entry in $EXTRA_SELECTION; do
    case "$entry" in *"|"*) ;; *) echo "bad EXTRA_SELECTION entry: $entry" >&2; exit 2;; esac
    extra_count=$((extra_count + 1))
    if [ "$extra_count" -le 3 ]; then
      dup_idx=-1
      for i in "${!SELECTION[@]}"; do
        [ "${SELECTION[$i]%%|*}" = "${entry%%|*}" ] && dup_idx=$i
      done
      if [ "$dup_idx" -ge 0 ]; then
        # Core package: merge the requested regexes into the core
        # entry so they actually run; dropping them would let the
        # checker pass on the core benches alone.
        SELECTION[$dup_idx]="${SELECTION[$dup_idx]}|${entry#*|}"
      else
        SELECTION+=("$entry")
      fi
      extra_added=$((extra_added + 1))
    fi
  done
  # Dropped entries (cap 3, core-duplicate package) are not silent:
  # every requested entry goes to the checker, which fails unless
  # each regex matched a bench that ran on both sides.
  echo "extra selection: $extra_count requested, $extra_added added (cap 3, core packages merged); checker verifies every requested regex matched"
fi

mkdir -p "$OUT_DIR"
OUT_DIR=$(cd "$OUT_DIR" && pwd)
BASE_DIR=$(cd "$BASE_DIR" && pwd)
PR_DIR=$(cd "$PR_DIR" && pwd)
SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)

PIN=()
if command -v taskset >/dev/null 2>&1; then
  PIN=(taskset -c 0)
fi

slug() { echo "$1" | tr '/' '_'; }

# Validate requested regexes before compiling or running anything:
# an invalid regex must fail here with a clear message, not exit
# mid-benchmark before the checker can report it.
if [ -n "$EXTRA_SELECTION" ]; then
  python3 - "$SCRIPT_DIR" $EXTRA_SELECTION <<'PYEOF' || exit 2
import sys
sys.path.insert(0, sys.argv[1])
import bench_gate_check as check
bad = []
for entry in sys.argv[2:]:
    try:
        check.selection_matches(entry, {})
    except Exception as exc:  # re.error and friends
        bad.append(f"{entry}: bad regex: {exc}")
if bad:
    print("\n".join(bad), file=sys.stderr)
    sys.exit(1)
PYEOF
fi

phase_start=$SECONDS
phase() {
  echo "phase $1: $((SECONDS - phase_start))s elapsed"
  phase_start=$SECONDS
}

for entry in "${SELECTION[@]}"; do
  pkg=${entry%%|*}
  for side in base pr; do
    dir=$BASE_DIR
    [ "$side" = pr ] && dir=$PR_DIR
    echo "compiling $side $pkg"
    (cd "$dir" && go test -c -o "$OUT_DIR/$side-$(slug "$pkg").test" "./$pkg/")
  done
done
phase compile

: >"$OUT_DIR/base.txt"
: >"$OUT_DIR/pr.txt"
split_entry_regexes() {
  # One regex per line; pipes inside groups/classes/escapes are
  # regex alternation, not separators (bench_gate_check owns the
  # grammar so shell and checker can never disagree).
  python3 - "$SCRIPT_DIR" "$1" <<'PYEOF'
import sys
sys.path.insert(0, sys.argv[1])
import bench_gate_check as check
_, regexes = check.split_selection_entry(sys.argv[2])
print("\n".join(regexes))
PYEOF
}

run_side() {
  local side=$1 dest=$2 entry pkg bench
  local -a benches
  for entry in "${SELECTION[@]}"; do
    pkg=${entry%%|*}
    mapfile -t benches < <(split_entry_regexes "$entry")
    for bench in "${benches[@]}"; do
      {
        echo "pkg: github.com/llm-d/llm-d-router/$pkg"
        # Anchored per benchmark: an unanchored alternation would also
        # match longer sub-benchmark names sharing the prefix.
        GOMAXPROCS=1 "${PIN[@]}" "$OUT_DIR/$side-$(slug "$pkg").test" \
          -test.run='^$' -test.bench="^${bench}$" -test.benchmem \
          -test.benchtime="$BENCHTIME" -test.cpu=1
      } >>"$dest"
    done
  done
}

for round in $(seq 1 "$ROUNDS"); do
  # Flip order each round (A/B, B/A, ...) so first-run position bias
  # cancels across the kept samples.
  if [ $((round % 2)) -eq 1 ]; then sides=(base pr); else sides=(pr base); fi
  for side in "${sides[@]}"; do
    if [ "$round" -le "$WARMUP_ROUNDS" ]; then
      run_side "$side" /dev/null
    else
      run_side "$side" "$OUT_DIR/$side.txt"
    fi
  done
  echo "round $round/$ROUNDS done"
done
KEPT_ROUNDS=$((ROUNDS - WARMUP_ROUNDS))

CPU_MODEL=$(sed -n 's/^model name[[:space:]]*:[[:space:]]*//p' /proc/cpuinfo 2>/dev/null | head -n 1)
[ -n "$CPU_MODEL" ] || CPU_MODEL=$(uname -m)
GO_VERSION=$(go version 2>/dev/null || echo unknown)
EFFECTIVE_GOMAXPROCS=${GOMAXPROCS:-$(nproc 2>/dev/null || echo unknown)}
phase rounds

tail_status=0
if [ "$TAIL" = 1 ]; then
  TAIL_PKG="pkg/epp/flowcontrol/benchmark"
  PIN2=()
  if command -v taskset >/dev/null 2>&1; then
    PIN2=(taskset -c "0,1")
  fi
  for side in base pr; do
    dir=$BASE_DIR
    [ "$side" = pr ] && dir=$PR_DIR
    echo "compiling $side $TAIL_PKG (tail)"
    (cd "$dir" && go test -c -o "$OUT_DIR/$side-tail.test" "./$TAIL_PKG/")
    : >"$OUT_DIR/tail-$side.txt"
  done
  for round in $(seq 1 "$TAIL_ROUNDS"); do
    for side in base pr; do
      {
        echo "pkg: github.com/llm-d/llm-d-router/$TAIL_PKG"
        "${PIN2[@]}" "$OUT_DIR/$side-tail.test" \
          -test.run='^$' -test.bench='BenchmarkFlowController_OpenLoopTail$' \
          -test.benchtime=1x -test.cpu=2
      } >>"$OUT_DIR/tail-$side.txt" || tail_status=1
    done
    echo "tail round $round/$TAIL_ROUNDS done"
  done
  # errors is a ReportMetric count of requests that did not dispatch; any
  # nonzero value on either side fails the pass. Percentiles never fail it.
  for side in base pr; do
    if awk '{for (i = 2; i <= NF; i++) if ($i == "errors" && $(i-1) + 0 > 0) bad = 1}
            END {exit bad ? 0 : 1}' "$OUT_DIR/tail-$side.txt"; then
      echo "tail pass: $side reported errors > 0" >&2
      tail_status=1
    fi
  done
fi

{
  echo "## Interleaved benchmark gate"
  echo
  echo "Mode: $MODE, claim: $CLAIM, base_ref: $BASE_REF, profile: $PROFILE"
  echo "Extra selection (requested): ${EXTRA_SELECTION:-none (core benches only)}"
  echo "Matched benches per requested regex are listed by the checker below; an unmatched regex fails the gate."
  echo
  echo "Head SHA: \`$HEAD_SHA\`, base SHA: \`$BASE_SHA\`"
  echo
  echo "Rounds per side: $KEPT_ROUNDS kept ($WARMUP_ROUNDS warmup discarded), benchtime: $BENCHTIME, cpu: 1${PIN:+ (pinned to core 0)}, GOMAXPROCS=1"
  echo
  echo "Runner: CPU \`$CPU_MODEL\` ($(nproc 2>/dev/null || echo '?') cores, $(uname -m)), \`$GO_VERSION\`, GOMAXPROCS=$EFFECTIVE_GOMAXPROCS"
  echo
  if command -v benchstat >/dev/null 2>&1; then
    echo '```text'
    benchstat "$OUT_DIR/base.txt" "$OUT_DIR/pr.txt" || true
    echo '```'
    echo
  fi
  echo "### Bench-type matrix (class: $BENCH_TYPES)"
  echo
  echo "| # | Type | This gate | Elsewhere |"
  echo "|---|---|---|---|"
  echo "| 1 | Unit alloc ceiling (AllocsPerRun in-test) | summary only | unit-tests job |"
  echo "| 2 | Benchstat A/A+A/B -benchmem interleaved | RUN (core+extra) | - |"
  echo "| 3 | Exact-count falsifier (alloc/RTT/GET/heap) | allocs+B/op rows | PR tests |"
  echo "| 4 | Race + concurrency hammer | concurrency job | unit-tests -race |"
  echo "| 5 | Fuzz/oracle parity | concurrency fuzz steps | unit-tests |"
  echo "| 6 | Heap/pprof profile share | profile pass (dispatch) | bench-multimodal |"
  echo "| 7 | System count/RTT scenario | tail pass report-only | hermetic integration |"
  echo "| 8 | Helm render matrix | - | verify-helm-charts (chart PRs) |"
  echo "| 9 | Kind e2e smoke (simulator) | - | e2e jobs, select one |"
  echo "| 10 | Nightly trend / GKE perf | never per-PR | nightly-go-benchmarks, nightly-router-perf |"
  echo
  echo "Makefile: bench-smoke (rot-catch), bench-multimodal (payload), bench-tokenizer (kind/nightly), verify-helm-charts (chart). Types 1-8 per-PR CI, 9 one selected e2e, 10 nightly only."
  echo
  echo "### Allocation gate (allocs/op; B/op also gates in claim and A/A modes)"
  echo
} >"$OUT_DIR/summary.md"

checker_args=(--min-samples "$MIN_SAMPLES" --mode "$MODE")
if [ "$CLAIM" = 1 ] || [ "$MODE" = aa ]; then checker_args+=(--fail-bop); fi
for entry in $EXTRA_SELECTION; do
  checker_args+=(--require-selection "$entry")
done
# Core selections must produce rows on at least one side: a core
# bench renamed away on both sides is a zero-row run, never a PASS.
for entry in "${SELECTION[@]}"; do
  checker_args+=(--require-any-selection "$entry")
done
set +e
python3 "$SCRIPT_DIR/bench_gate_check.py" "${checker_args[@]}" \
  "$OUT_DIR/base.txt" "$OUT_DIR/pr.txt" \
  | tee -a "$OUT_DIR/summary.md"
gate_status=${PIPESTATUS[0]}
set -e
phase gate

if [ "$ESCAPE" = 1 ]; then
  pkgs=()
  for entry in "${SELECTION[@]}"; do pkgs+=("./${entry%%|*}/"); done
  for side in base pr; do
    dir=$BASE_DIR
    [ "$side" = pr ] && dir=$PR_DIR
    # Strip line:col so unrelated line shifts do not churn the diff;
    # keep occurrence counts so a new escape site still shows.
    (cd "$dir" && go build -gcflags='-m' "${pkgs[@]}" 2>&1 \
      | grep 'escapes to heap' | sed "s|$dir/||g" \
      | sed -E 's/:[0-9]+:[0-9]+:/:/' | sort | uniq -c | sort -k2 \
      >"$OUT_DIR/${side}_escape.txt") || true
  done
  {
    echo
    echo "### Heap escape diff (base -> PR, first 40 lines)"
    echo
    echo '```diff'
    diff -u "$OUT_DIR/base_escape.txt" "$OUT_DIR/pr_escape.txt" | head -n 40 || true
    echo '```'
  } >>"$OUT_DIR/summary.md"
  phase escape
fi

profile_start=$SECONDS
if [ "$PROFILE" = 1 ]; then
  profile_pass() {
    local prof_dir="$OUT_DIR/profiles"
    mkdir -p "$prof_dir"
    local entry pkg regex side base_prof pr_prof kind
    for entry in "${PROFILE_SELECTION[@]}"; do
      pkg=${entry%%|*}
      regex=${entry#*|}
      for side in base pr; do
        echo "profiling $side $pkg"
        local trace_args=()
        if [ "$TRACE" = 1 ]; then
          trace_args=(-test.trace="$prof_dir/$side-$(slug "$pkg").trace")
        fi
        GOMAXPROCS=4 timeout 180s "$OUT_DIR/$side-$(slug "$pkg").test" \
          -test.run='^$' -test.bench="$regex" \
          -test.benchtime=1s -test.cpu=4 \
          -test.mutexprofile="$prof_dir/$side-$(slug "$pkg")-mutex.prof" \
          -test.mutexprofilefraction=1 \
          -test.blockprofile="$prof_dir/$side-$(slug "$pkg")-block.prof" \
          -test.blockprofilerate=10000 \
          "${trace_args[@]}" \
          >"$prof_dir/$side-$(slug "$pkg").log" 2>&1 || true
      done
    done
    {
      echo
      echo "### Mutex/block profile diffs (base -> PR, diagnostic only)"
      echo
      echo "Contention benchmarks at cpu=4, benchtime 1s, mutexprofilefraction=1, blockprofilerate=10000. Profiles never fail the gate."
      for entry in "${PROFILE_SELECTION[@]}"; do
        pkg=${entry%%|*}
        for kind in mutex block; do
          base_prof="$prof_dir/base-$(slug "$pkg")-$kind.prof"
          pr_prof="$prof_dir/pr-$(slug "$pkg")-$kind.prof"
          echo
          echo "#### $pkg $kind"
          echo
          echo '```text'
          if [ -s "$base_prof" ] && [ -s "$pr_prof" ]; then
            timeout 60s go tool pprof -top -nodecount=15 \
              -diff_base="$base_prof" "$pr_prof" 2>&1 | head -n 30 || true
          else
            echo "profile missing or empty (base: $base_prof, pr: $pr_prof)"
          fi
          echo '```'
        done
      done
    } >>"$OUT_DIR/summary.md"
  }
  profile_pass || true
fi
if [ "$TAIL" = 1 ]; then
  {
    echo
    echo "### Open-loop tail latency (report-only, cpu: 2, $TAIL_ROUNDS rounds/side)"
    echo
    echo "Intended-arrival to dispatch latency, seeded Poisson+burst arrivals."
    echo "Percentiles do not gate; the pass fails only on errors > 0."
    echo
    echo '```text'
    if grep -q 'BenchmarkFlowController_OpenLoopTail' "$OUT_DIR/tail-base.txt" &&
      command -v benchstat >/dev/null 2>&1; then
      benchstat "$OUT_DIR/tail-base.txt" "$OUT_DIR/tail-pr.txt" || true
    else
      if ! grep -q 'BenchmarkFlowController_OpenLoopTail' "$OUT_DIR/tail-base.txt"; then
        echo "base has no BenchmarkFlowController_OpenLoopTail (introduced by this PR); PR side only:"
      fi
      grep 'BenchmarkFlowController_OpenLoopTail' "$OUT_DIR/tail-pr.txt" || true
    fi
    echo '```'
  } >>"$OUT_DIR/summary.md"
fi
# The report is review tooling: a failure here must not mask the gate
# verdict, so warn and keep the gate exit status.
python3 "$SCRIPT_DIR/bench_report.py" "$OUT_DIR" --gate-status "$gate_status" \
  || echo "warning: bench_report.py failed; index.html not generated" >&2
phase report
# Report-only CPU/memory profiles. Every step is guarded so a profile
# failure cannot change the gate result. Naming uses cpu/mem to stay
# distinct from the mutex/block profile artifacts.
cpu_mem_profile_pass() {
  local prof_dir="$OUT_DIR/profiles"
  mkdir -p "$prof_dir" || return 0
  local entry pkg regex side bin prof_base
  for entry in "${SELECTION[@]}"; do
    pkg=${entry%%|*}
    regex=${entry#*|}
    for side in base pr; do
      bin="$OUT_DIR/$side-$(slug "$pkg").test"
      prof_base="$prof_dir/$side-$(slug "$pkg")"
      "${PIN[@]}" "$bin" -test.run='^$' -test.bench="$regex" -test.benchmem \
        -test.benchtime="$PROFILE_BENCHTIME" -test.cpu=1 \
        -test.cpuprofile="$prof_base-cpu.prof" \
        -test.memprofile="$prof_base-mem.prof" \
        >"$prof_base.txt" 2>&1 || true
      go tool pprof -top -cum -nodecount=20 "$bin" "$prof_base-cpu.prof" \
        >"$prof_base-cpu-top.txt" 2>&1 || true
      go tool pprof -top -cum -nodecount=20 -sample_index=alloc_space \
        "$bin" "$prof_base-mem.prof" >"$prof_base-mem-top.txt" 2>&1 || true
    done
    bin="$OUT_DIR/pr-$(slug "$pkg").test"
    go tool pprof -top -cum -nodecount=20 \
      -diff_base="$prof_dir/base-$(slug "$pkg")-cpu.prof" \
      "$bin" "$prof_dir/pr-$(slug "$pkg")-cpu.prof" \
      >"$prof_dir/$(slug "$pkg")-cpu-diff.txt" 2>&1 || true
    go tool pprof -top -cum -nodecount=20 -sample_index=alloc_space \
      -diff_base="$prof_dir/base-$(slug "$pkg")-mem.prof" \
      "$bin" "$prof_dir/pr-$(slug "$pkg")-mem.prof" \
      >"$prof_dir/$(slug "$pkg")-mem-diff.txt" 2>&1 || true
    if command -v dot >/dev/null 2>&1; then
      go tool pprof -svg \
        -diff_base="$prof_dir/base-$(slug "$pkg")-cpu.prof" \
        "$bin" "$prof_dir/pr-$(slug "$pkg")-cpu.prof" \
        >"$prof_dir/$(slug "$pkg")-cpu-diff.svg" 2>/dev/null || true
      go tool pprof -svg -sample_index=alloc_space \
        -diff_base="$prof_dir/base-$(slug "$pkg")-mem.prof" \
        "$bin" "$prof_dir/pr-$(slug "$pkg")-mem.prof" \
        >"$prof_dir/$(slug "$pkg")-mem-diff.svg" 2>/dev/null || true
    fi
  done

  {
    echo
    echo "### CPU/memory profile diffs (report-only, never gates)"
    echo
    echo "One $PROFILE_BENCHTIME run per side and package, cpu: 1. Full"
    echo "profiles, pprof top, and diff_base text are in the profiles/"
    echo "artifact directory (SVG diffs only when graphviz dot exists)."
    echo "Allocation shares shift with benchmark mix and host load;"
    echo "the allocs/op gate above carries the verdict."
    echo
    python3 - "$OUT_DIR" "${SELECTION[@]}" <<'PY' || true
import os
import re
import sys

out_dir = sys.argv[1]
entries = sys.argv[2:]
row = re.compile(
    r"^\s*(-?[\d.]+)(B|kB|MB|GB|TB)\s+(-?[\d.]+)%\s+[\d.]+%\s+"
    r"(-?[\d.]+)(B|kB|MB|GB|TB)\s+[\d.]+%\s+(\S.*)$"
)


def slug(pkg):
    return pkg.replace("/", "_")


def flat_alloc(path):
    sites = {}
    try:
        with open(path) as fh:
            for line in fh:
                m = row.match(line)
                if m:
                    # Share of total alloc_space: absolute bytes scale
                    # with iteration count, which differs per side.
                    sites[m.group(6).strip()] = float(m.group(3))
    except OSError:
        pass
    return sites


base_size = pr_size = 0
for entry in entries:
    pkg = entry.split("|")[0]
    for side in ("base", "pr"):
        try:
            size = os.path.getsize(os.path.join(out_dir, f"{side}-{slug(pkg)}.test"))
        except OSError:
            size = 0
        if side == "base":
            base_size += size
        else:
            pr_size += size
delta = pr_size - base_size
pct = (100.0 * delta / base_size) if base_size else 0.0
print(f"Test binary size (selected packages): base {base_size} bytes, "
      f"PR {pr_size} bytes, delta {delta:+d} bytes ({pct:+.2f}%).")
print()
print("Allocation-site delta (flat alloc_space share, top 10 by absolute delta):")
print()
print("| Package | Site | Base % | PR % | Delta pp |")
print("|---|---|---:|---:|---:|")
for entry in entries:
    pkg = entry.split("|")[0]
    base = flat_alloc(os.path.join(out_dir, "profiles", f"base-{slug(pkg)}-mem-top.txt"))
    pr = flat_alloc(os.path.join(out_dir, "profiles", f"pr-{slug(pkg)}-mem-top.txt"))
    deltas = sorted(
        ((abs(pr.get(s, 0) - base.get(s, 0)), s) for s in set(base) | set(pr)),
        reverse=True,
    )[:10]
    for _, site in deltas:
        b, p = base.get(site, 0), pr.get(site, 0)
        print(f"| {pkg} | {site} | {b:.2f} | {p:.2f} | {p - b:+.2f} |")
PY
  } >>"$OUT_DIR/summary.md" || true
  return 0
}

profile_elapsed=$((SECONDS - profile_start))
if [ "$PROFILE" = 1 ] && [ "$profile_elapsed" -le "$PROFILE_BUDGET_S" ]; then
  cpu_mem_profile_pass || true
  profile_elapsed=$((SECONDS - profile_start))
elif [ "$PROFILE" = 1 ]; then
  echo "profile rent guard: mutex/block pass took ${profile_elapsed}s > budget ${PROFILE_BUDGET_S}s; skipping cpu/mem pass" >&2
fi
if [ "$PROFILE" = 1 ]; then
  echo "profile rent: ${profile_elapsed}s of ${PROFILE_BUDGET_S}s budget" >>"$OUT_DIR/summary.md"
  [ "$profile_elapsed" -gt "$PROFILE_BUDGET_S" ] && echo "warning: profile passes exceeded rent budget; demote to dispatch if repeated" >&2
fi

cat "$OUT_DIR/summary.md"
if [ "$gate_status" -ne 0 ]; then
  exit "$gate_status"
fi
exit "$tail_status"
