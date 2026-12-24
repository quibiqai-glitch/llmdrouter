#!/usr/bin/env bash
# Copyright 2026 The llm-d Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#   http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
# Interleaved A/A + A/B protocol for the Lookup storm benchmark.
#
# Usage: hack/lookup-storm-aa-ab.sh <old-test-binary> <new-test-binary> <out-dir>
# Env: ROUNDS=20 BENCHTIME=200x BENCH=BenchmarkLookupStormLookupDuringAddStorm$
#
# Four arms run once per round in rotating order (aa1, aa2, old, new;
# rotated left by one each round), so slow host drift is shared across
# arms instead of landing on whichever arm ran last. aa1/aa2/old use the
# old binary: aa1 vs aa2 is the A/A machine floor, old vs new is the
# claim, and round index pairs old/new samples taken minutes apart at
# most. One warmup rep per arm is discarded before round 1.
# GOMAXPROCS=2 matches the pre-registered regime (writer + reader +
# ristretto processor on 2 cores); taskset pins to cores 0-1 when present.
set -euo pipefail

OLD_BIN=${1:?old test binary}
NEW_BIN=${2:?new test binary}
OUT=${3:?out dir}
ROUNDS=${ROUNDS:-20}
BENCHTIME=${BENCHTIME:-200x}
BENCH=${BENCH:-BenchmarkLookupStormLookupDuringAddStorm$}
mkdir -p "$OUT"
for arm in aa1 aa2 old new; do : >"$OUT/$arm.txt"; done

PIN=()
if command -v taskset >/dev/null 2>&1; then
  PIN=(taskset -c 0-1)
fi

run_arm() {
  local arm=$1 bin=$2 dest=$3
  GOMAXPROCS=2 "${PIN[@]}" "$bin" -test.run '^$' -test.bench "$BENCH" \
    -test.benchtime "$BENCHTIME" -test.count 1 -test.benchmem \
    -test.timeout 10m >>"$dest" 2>&1
}

bin_for() {
  if [ "$1" = new ]; then echo "$NEW_BIN"; else echo "$OLD_BIN"; fi
}

echo "warmup (discarded)"
for arm in aa1 aa2 old new; do
  run_arm "$arm" "$(bin_for "$arm")" /dev/null
done

ARMS=(aa1 aa2 old new)
for ((round = 0; round < ROUNDS; round++)); do
  echo "round $((round + 1))/$ROUNDS load=$(cut -d' ' -f1-3 /proc/loadavg 2>/dev/null || echo n/a)"
  for ((k = 0; k < 4; k++)); do
    arm=${ARMS[$(((round + k) % 4))]}
    run_arm "$arm" "$(bin_for "$arm")" "$OUT/$arm.txt"
  done
done

sha256sum "$OUT"/aa1.txt "$OUT"/aa2.txt "$OUT"/old.txt "$OUT"/new.txt
python3 "$(dirname "$0")/bench_quotability.py" \
  "$OUT/aa1.txt" "$OUT/aa2.txt" "$OUT/old.txt" "$OUT/new.txt" \
  --min-count "$ROUNDS" | tee "$OUT/quotability.txt"
