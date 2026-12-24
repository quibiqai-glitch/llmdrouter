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
# 100ms) is passed to each benchmark. The gate fails only on a median
# allocs/op increase (see bench_gate_check.py); ns/op is reported via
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
run_side() {
  local side=$1 dest=$2 entry pkg bench
  local -a benches
  for entry in "${SELECTION[@]}"; do
    pkg=${entry%%|*}
    IFS='|' read -ra benches <<<"${entry#*|}"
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
  # Flip order each round (AB, BA, ...) so first-run position bias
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
    PIN2=(taskset -c 0,1)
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
  echo "Rounds per side: $KEPT_ROUNDS kept ($WARMUP_ROUNDS warmup discarded), benchtime: $BENCHTIME, cpu: 1${PIN:+ (pinned to core 0)}, GOMAXPROCS=1"
  echo
  echo "Go: $(go version 2>/dev/null || echo unknown)"
  cpu_model=$(grep -m1 'model name' /proc/cpuinfo 2>/dev/null | cut -d: -f2- | sed 's/^ *//' || true)
  echo "CPU: ${cpu_model:-unknown} ($(nproc 2>/dev/null || echo '?') cores, $(uname -m))"
  echo
  echo "Runner: CPU \`$CPU_MODEL\`, \`$GO_VERSION\`, GOMAXPROCS=$EFFECTIVE_GOMAXPROCS"
  echo
  if command -v benchstat >/dev/null 2>&1; then
    echo '```text'
    benchstat "$OUT_DIR/base.txt" "$OUT_DIR/pr.txt" || true
    echo '```'
    echo
  fi
  echo "### Allocation gate (median allocs/op must not increase)"
  echo
} >"$OUT_DIR/summary.md"

set +e
python3 "$SCRIPT_DIR/bench_gate_check.py" --min-samples "$MIN_SAMPLES" \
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

cat "$OUT_DIR/summary.md"
if [ "$gate_status" -ne 0 ]; then
  exit "$gate_status"
fi
exit "$tail_status"
