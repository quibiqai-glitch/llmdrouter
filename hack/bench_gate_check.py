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
increase beyond noise tolerance is a real regression and fails. The
tolerance is max(0.5 allocs/op, 3x pooled MAD, 0.25% of the base
median): the absolute floor catches a new allocation on a zero-alloc
benchmark, the MAD term absorbs measured run-to-run spread, and the
relative term absorbs small movement on large benchmarks. B/op
increases warn only, and only beyond max(64 B, 1% of base), since byte
counts can move with map growth and size-class effects.

Each side needs at least --min-samples samples per benchmark (default
8) and every benchmark must appear on both sides; a short or
one-sided result is a broken measurement, not a pass. Intentionally
added or removed benchmarks are exempted with --allow-missing REGEX
(repeatable, matched against "<pkg> <benchmark>").
"""

import argparse
import os
import re
import statistics
import sys
from collections import defaultdict

BENCH_LINE_RE = re.compile(r"^(Benchmark\S+?)(?:-\d+)?\s+\d+\s+(.+)$")
METRIC_RE = re.compile(r"([\d.]+)\s+(ns/op|B/op|allocs/op)\b")
DEFAULT_MIN_SAMPLES = 8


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


def _mad(values, median):
    return statistics.median([abs(v - median) for v in values])


def _pooled_mad(base_vals, base_med, pr_vals, pr_med):
    deviations = [abs(v - base_med) for v in base_vals]
    deviations += [abs(v - pr_med) for v in pr_vals]
    return statistics.median(deviations)


def compare(base_text, pr_text, min_samples=DEFAULT_MIN_SAMPLES, allow_missing=()):
    """Return (failures, warnings, rows, missing) comparing allocs/op and B/op.

    rows entries: (pkg, name, metric, base_med, pr_med, base_n, pr_n,
    base_mad, pr_mad, base_min, base_max, pr_min, pr_max).
    missing lists one-sided benchmarks that were allowlisted; one-sided
    benchmarks without an allowlist match are failures.
    """
    base = parse_bench(base_text)
    pr = parse_bench(pr_text)
    allow_res = [re.compile(pat) for pat in allow_missing]
    failures, warnings, rows, missing = [], [], [], []

    def allowlisted(key):
        return any(r.search(f"{key[0]} {key[1]}") for r in allow_res)

    for key in sorted(set(base) ^ set(pr)):
        side = "base" if key in base else "pr"
        msg = f"{key[0]} {key[1]}: present on {side} side only"
        if allowlisted(key):
            missing.append(key)
            warnings.append(f"allowlisted one-sided benchmark: {msg}")
        else:
            failures.append(f"one-sided benchmark: {msg}")

    for key in sorted(set(base) & set(pr)):
        pkg, name = key
        for metric in ("allocs/op", "B/op"):
            base_vals = base[key].get(metric, [])
            pr_vals = pr[key].get(metric, [])
            if not base_vals or not pr_vals:
                if metric == "allocs/op" and not allowlisted(key):
                    failures.append(
                        f"one-sided benchmark: {pkg} {name}: {metric} missing on "
                        f"{'base' if not base_vals else 'pr'} side"
                    )
                continue
            base_med = statistics.median(base_vals)
            pr_med = statistics.median(pr_vals)
            rows.append((
                pkg, name, metric, base_med, pr_med,
                len(base_vals), len(pr_vals),
                _mad(base_vals, base_med), _mad(pr_vals, pr_med),
                min(base_vals), max(base_vals), min(pr_vals), max(pr_vals),
            ))
            if len(base_vals) < min_samples or len(pr_vals) < min_samples:
                if metric == "allocs/op":
                    failures.append(
                        f"{pkg} {name}: insufficient samples "
                        f"n={len(base_vals)}/{len(pr_vals)} < {min_samples} per side"
                    )
                continue
            increase = pr_med - base_med
            detail = (
                f"{pkg} {name}: median {metric} {base_med:g} -> {pr_med:g} "
                f"(n={len(base_vals)}/{len(pr_vals)}, "
                f"MAD={rows[-1][7]:g}/{rows[-1][8]:g}, "
                f"range={min(base_vals):g}-{max(base_vals):g}/"
                f"{min(pr_vals):g}-{max(pr_vals):g})"
            )
            if metric == "allocs/op":
                pooled = _pooled_mad(base_vals, base_med, pr_vals, pr_med)
                threshold = max(0.5, 3 * pooled, 0.0025 * base_med)
                if increase > threshold:
                    failures.append(f"{detail} increase {increase:g} > threshold {threshold:g}")
            elif increase > max(64, 0.01 * base_med):
                warnings.append(detail)
    return failures, warnings, rows, missing


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("base", help="base benchmark output file")
    parser.add_argument("pr", help="PR benchmark output file")
    parser.add_argument(
        "--min-samples", type=int,
        default=int(os.environ.get("BENCH_GATE_MIN_SAMPLES", DEFAULT_MIN_SAMPLES)),
        help="minimum samples per side per benchmark (default %(default)s; "
             "lower only for smoke runs)",
    )
    parser.add_argument(
        "--allow-missing", action="append", default=[],
        metavar="REGEX",
        help="allow one-sided benchmarks matching REGEX (repeatable)",
    )
    args = parser.parse_args()
    env_allow = os.environ.get("BENCH_GATE_ALLOW_MISSING", "")
    allow_missing = args.allow_missing + [p for p in env_allow.split(",") if p]

    with open(args.base, encoding="utf-8", errors="replace") as f:
        base_text = f.read()
    with open(args.pr, encoding="utf-8", errors="replace") as f:
        pr_text = f.read()

    failures, warnings, rows, _ = compare(
        base_text, pr_text, min_samples=args.min_samples, allow_missing=allow_missing
    )
    if not rows and not failures:
        print("bench-gate: no comparable benchmarks found", file=sys.stderr)
        return 2
    for (pkg, name, metric, base_med, pr_med, base_n, pr_n,
         base_mad, pr_mad, base_min, base_max, pr_min, pr_max) in rows:
        print(
            f"{pkg} {name} {metric}: base={base_med:g} pr={pr_med:g} "
            f"(n={base_n}/{pr_n}, MAD={base_mad:g}/{pr_mad:g}, "
            f"range={base_min:g}-{base_max:g}/{pr_min:g}-{pr_max:g})"
        )
    for warning in warnings:
        print(f"warning: {warning}")
    if failures:
        for failure in failures:
            print(f"FAIL: {failure}", file=sys.stderr)
        return 1
    print("bench-gate: no allocs/op regression")
    return 0


if __name__ == "__main__":
    sys.exit(main())
