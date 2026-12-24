#!/usr/bin/env python3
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

"""Deterministic allocation gate for interleaved Go benchmark output.

Timing (ns/op) on shared CI runners is reported by benchstat but never
fails this gate: it measures the host as much as the code. Allocations
are near-deterministic for a fixed benchmark, so a median allocs/op
increase beyond noise tolerance (more than 0.5 allocs/op and more than
1% of the base median) is a real regression and fails. The tolerance
exists because large benchmarks show small run-to-run allocs/op movement
in A/A runs. B/op increases are
reported as warnings only, since byte counts can move with map growth
and other size-class effects without an extra allocation.
"""

import argparse
import re
import statistics
import sys
from collections import defaultdict

BENCH_LINE_RE = re.compile(r"^(Benchmark\S+?)(?:-\d+)?\s+\d+\s+(.+)$")
METRIC_RE = re.compile(r"([\d.]+)\s+(ns/op|B/op|allocs/op)\b")


def parse_bench(text):
    """Return {(pkg, benchmark): {metric: [values]}} from go test -benchmem output."""
    results = defaultdict(lambda: defaultdict(list))
    pkg = ""
    for line in text.splitlines():
        line = line.strip()
        if line.startswith("pkg:"):
            pkg = line[len("pkg:"):].strip()
            continue
        match = BENCH_LINE_RE.match(line)
        if not match:
            continue
        name, rest = match.groups()
        for value, metric in METRIC_RE.findall(rest):
            results[(pkg, name)][metric].append(float(value))
    return results


def compare(base_text, pr_text):
    """Return (failures, warnings, rows) comparing median allocs/op and B/op."""
    base = parse_bench(base_text)
    pr = parse_bench(pr_text)
    failures, warnings, rows = [], [], []
    for key in sorted(set(base) & set(pr)):
        pkg, name = key
        for metric, sink in (("allocs/op", failures), ("B/op", warnings)):
            base_vals = base[key].get(metric, [])
            pr_vals = pr[key].get(metric, [])
            if not base_vals or not pr_vals:
                continue
            base_med = statistics.median(base_vals)
            pr_med = statistics.median(pr_vals)
            rows.append((pkg, name, metric, base_med, pr_med, len(base_vals), len(pr_vals)))
            increase = pr_med - base_med
            if metric == "allocs/op":
                regressed = increase > 0.5 and increase > 0.01 * base_med
            else:
                regressed = increase > 0
            if regressed:
                sink.append(
                    f"{pkg} {name}: median {metric} {base_med:g} -> {pr_med:g} "
                    f"(n={len(base_vals)}/{len(pr_vals)})"
                )
    missing = sorted(set(base) ^ set(pr))
    return failures, warnings, rows, missing


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("base", help="base benchmark output file")
    parser.add_argument("pr", help="PR benchmark output file")
    args = parser.parse_args()

    with open(args.base, encoding="utf-8", errors="replace") as f:
        base_text = f.read()
    with open(args.pr, encoding="utf-8", errors="replace") as f:
        pr_text = f.read()

    failures, warnings, rows, missing = compare(base_text, pr_text)
    if not rows:
        print("bench-gate: no comparable benchmarks found", file=sys.stderr)
        return 2
    for pkg, name, metric, base_med, pr_med, base_n, pr_n in rows:
        print(f"{pkg} {name} {metric}: base={base_med:g} pr={pr_med:g} (n={base_n}/{pr_n})")
    for pkg, name in missing:
        print(f"warning: benchmark present on one side only: {pkg} {name}")
    for warning in warnings:
        print(f"warning: B/op increase: {warning}")
    if failures:
        for failure in failures:
            print(f"FAIL: allocs/op regression: {failure}", file=sys.stderr)
        return 1
    print("bench-gate: no allocs/op regression")
    return 0


if __name__ == "__main__":
    sys.exit(main())
