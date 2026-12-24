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
# host affects both sides. ROUNDS (default 10) is the sample count per
# side; use 20 or more before claiming a speedup. BENCHTIME (default
# 100ms) is passed to each benchmark. The gate fails only on a median
# allocs/op increase (see bench_gate_check.py); ns/op is reported via
# benchstat when available and never fails the gate on a shared runner.

set -euo pipefail

BASE_DIR=${1:?usage: bench-gate.sh <base-dir> <pr-dir> <out-dir>}
PR_DIR=${2:?usage: bench-gate.sh <base-dir> <pr-dir> <out-dir>}
OUT_DIR=${3:?usage: bench-gate.sh <base-dir> <pr-dir> <out-dir>}
ROUNDS=${ROUNDS:-10}
BENCHTIME=${BENCHTIME:-100ms}
ESCAPE=${ESCAPE:-1}

# Hot-path packages with deterministic, service-free benchmarks. Sub-cases
# are named explicitly so the gate stays in single-digit minutes; the
# nightly workflow covers the full benchmark set. Benchmarks whose
# allocs/op depends on iteration count or goroutine scheduling are left
# out (index Add grows the index every iteration; queue HighContention
# races producers against consumers): both moved in A/A runs.
# Format: <package>|<benchmark regex>
SELECTION=(
  "pkg/kvcache/kvblock|BenchmarkInMemoryIndexLookup/keys=3750/pods=8/filtered=false$|BenchmarkTokensToKVBlockKeysXXH64$"
  "pkg/epp/flowcontrol/queue|BenchmarkQueues/PriorityQueue/AddPeekRemove$|BenchmarkQueues/PriorityQueue/AddRemove$|BenchmarkQueues/PriorityQueue/BulkAddThenBulkRemove$"
  "pkg/common/request|BenchmarkDecodeRequestBody/Chat64KiB$|BenchmarkMarshalRequestBody/Chat64KiB_PrefillDecode/MarshalRequestBody$"
  "pkg/epp/framework/plugins/requesthandling/dataproducer/approximateprefix|BenchmarkHashLRUContainsHit$|BenchmarkProduce/disjoint/pods=96$|BenchmarkProduce/hotspot/pods=96$"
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

for entry in "${SELECTION[@]}"; do
  pkg=${entry%%|*}
  for side in base pr; do
    dir=$BASE_DIR
    [ "$side" = pr ] && dir=$PR_DIR
    echo "compiling $side $pkg"
    (cd "$dir" && go test -c -o "$OUT_DIR/$side-$(slug "$pkg").test" "./$pkg/")
  done
done

: >"$OUT_DIR/base.txt"
: >"$OUT_DIR/pr.txt"
for round in $(seq 1 "$ROUNDS"); do
  for side in base pr; do
    for entry in "${SELECTION[@]}"; do
      pkg=${entry%%|*}
      regex=${entry#*|}
      {
        echo "pkg: github.com/llm-d/llm-d-router/$pkg"
        "${PIN[@]}" "$OUT_DIR/$side-$(slug "$pkg").test" \
          -test.run='^$' -test.bench="$regex" -test.benchmem \
          -test.benchtime="$BENCHTIME" -test.cpu=1
      } >>"$OUT_DIR/$side.txt"
    done
  done
  echo "round $round/$ROUNDS done"
done

{
  echo "## Interleaved benchmark gate"
  echo
  echo "Rounds per side: $ROUNDS, benchtime: $BENCHTIME, cpu: 1${PIN:+ (pinned to core 0)}"
  echo
  if command -v benchstat >/dev/null 2>&1; then
    echo '```text'
    benchstat "$OUT_DIR/base.txt" "$OUT_DIR/pr.txt" || true
    echo '```'
    echo
  fi
  echo "### Allocation gate (median allocs/op must not increase)"
  echo
  echo '```text'
} >"$OUT_DIR/summary.md"

set +e
python3 "$SCRIPT_DIR/bench_gate_check.py" "$OUT_DIR/base.txt" "$OUT_DIR/pr.txt" \
  | tee -a "$OUT_DIR/summary.md"
gate_status=${PIPESTATUS[0]}
set -e
echo '```' >>"$OUT_DIR/summary.md"

if [ "$ESCAPE" = 1 ]; then
  pkgs=()
  for entry in "${SELECTION[@]}"; do pkgs+=("./${entry%%|*}/"); done
  for side in base pr; do
    dir=$BASE_DIR
    [ "$side" = pr ] && dir=$PR_DIR
    (cd "$dir" && go build -gcflags='-m' "${pkgs[@]}" 2>&1 \
      | grep 'escapes to heap' | sed "s|$dir/||g" | sort -u \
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
fi

cat "$OUT_DIR/summary.md"
exit "$gate_status"
