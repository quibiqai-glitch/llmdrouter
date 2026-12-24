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
# P4-10 single-session bench: A/A control then A/B, ABBA-interleaved.
#
# Usage: hack/p410-bench.sh <base-dir> <head-dir> <out-dir>
# Env:   P410_ROUNDS (default 10), P410_MODE (all|aa|ab, default all)
#
# One job, one runner, precompiled test binaries per arm. Each round
# runs one count=1 sample per arm with the README split benchtime
# (stall 10x, Pick100 20000x, Complete1 200000x); arm order alternates
# A/B then B/A per round so host drift hits both arms. The A/A control runs
# base-vs-base first: if identical code "collapses" or drifts, the
# session is invalid and the A/B verdict must not be read (checker
# --aa enforces this). GOMAXPROCS=2 meets the >=2-CPU G4 floor;
# shared-runner noise is bounded by the A/A control, not assumed away.
set -euo pipefail

BASE_DIR=${1:?base dir}
HEAD_DIR=${2:?head dir}
OUT=${3:?out dir}
ROUNDS=${P410_ROUNDS:-10}
MODE=${P410_MODE:-all}
PKG=./pkg/epp/framework/plugins/flowcontrol/fairness/weightedfairshare/
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)

export GOMAXPROCS=2 GOTOOLCHAIN=local GOFLAGS=-p=2

build() { # dir binary
  (cd "$1" && go test -c -o "$2" "$PKG")
}
build "$BASE_DIR" "$OUT/base.test"
build "$HEAD_DIR" "$OUT/head.test"

sample() { # binary outfile : one count=1 sample, split benchtime
  local bin=$1 out=$2
  {
    "$bin" -test.run '^$' -test.bench 'BenchmarkP410(Prune|MaybePrune)' \
      -test.benchtime 10x -test.count 1 -test.benchmem
    "$bin" -test.run '^$' -test.bench 'BenchmarkP410Pick100' \
      -test.benchtime 20000x -test.count 1 -test.benchmem
    "$bin" -test.run '^$' -test.bench 'BenchmarkP410Complete1' \
      -test.benchtime 200000x -test.count 1 -test.benchmem
  } >>"$out"
}

pair() { # binA outA binB outB : ROUNDS ABBA-interleaved samples
  local bin_a=$1 out_a=$2 bin_b=$3 out_b=$4 r
  : >"$out_a"; : >"$out_b"
  for ((r = 1; r <= ROUNDS; r++)); do
    if ((r % 2 == 1)); then
      sample "$bin_a" "$out_a"; sample "$bin_b" "$out_b"
    else
      sample "$bin_b" "$out_b"; sample "$bin_a" "$out_a"
    fi
    echo "round $r/$ROUNDS done ($(date -u +%H:%M:%S) load=$(cut -d' ' -f1 /proc/loadavg 2>/dev/null || echo n/a))"
  done
}

{
  echo "date-utc: $(date -u +%FT%TZ)"
  echo "go: $(go version)"
  echo "nproc: $(nproc 2>/dev/null || echo n/a) GOMAXPROCS=$GOMAXPROCS"
  grep -m1 'model name' /proc/cpuinfo 2>/dev/null || true
  echo "loadavg-start: $(cat /proc/loadavg 2>/dev/null || echo n/a)"
  echo "base-sha: $(git -C "$BASE_DIR" rev-parse HEAD 2>/dev/null || echo unknown)"
  echo "head-sha: $(git -C "$HEAD_DIR" rev-parse HEAD 2>/dev/null || echo unknown)"
  echo "rounds: $ROUNDS mode: $MODE"
} >"$OUT/env.txt"
cat "$OUT/env.txt"

if [[ $MODE == all || $MODE == aa ]]; then
  echo "== A/A control (base vs base) =="
  pair "$OUT/base.test" "$OUT/aa-a.txt" "$OUT/base.test" "$OUT/aa-b.txt"
fi
if [[ $MODE == all || $MODE == ab ]]; then
  echo "== A/B (base vs head) =="
  pair "$OUT/base.test" "$OUT/bench-before.txt" "$OUT/head.test" "$OUT/bench-after.txt"
fi
echo "loadavg-end: $(cat /proc/loadavg 2>/dev/null || echo n/a)" >>"$OUT/env.txt"
grep -c '^BenchmarkP410' "$OUT"/*.txt || true
