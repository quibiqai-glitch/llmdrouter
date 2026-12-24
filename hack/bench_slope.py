#!/usr/bin/env python3
# Copyright 2026 The llm-d Authors.
# Licensed under the Apache License, Version 2.0.
"""Scaling-slope check for size-matrix benchmarks (CountVarints).

Parses `go test -bench` output lines like
  BenchmarkCountVarints/size=8192/width=3-2  1000000  522.8 ns/op  0 B/op  0 allocs/op
groups medians by (benchmark, width), fits log(ns/op) vs log(size) slope k
(cost ~ size^k), and reports ns/byte at the largest size. A linear scan must
have k ~= 1 on both arms; the A/B win is the intercept (ns/byte) ratio, not k.
Exit 1 if any allocs/op > 0, or primary-matrix slope outside [0.80, 1.20]
(band to be A/A-calibrated in CI; extra regimes are report-only).
Usage: bench_slope.py bench.txt [bench2.txt ...]  (labels = file names)
"""
import math
import re
import statistics
import sys
from collections import defaultdict

LINE = re.compile(
    r"^(Benchmark\w+)/size=(\d+)/width=(\d+)(?:/off=\d+)?(?:-\d+)?\s+\d+\s+"
    r"([\d.]+) ns/op\s+(?:[\d.]+ MB/s\s+)?(\d+) B/op\s+(\d+) allocs/op"
)


def parse(path):
    data = defaultdict(list)
    alloc_bad = []
    with open(path) as fh:
        for line in fh:
            m = LINE.match(line.strip())
            if not m:
                continue
            bench, size, width, ns, _b, allocs = m.groups()
            if int(allocs) > 0:
                alloc_bad.append(line.strip())
            if int(size) >= 512:  # slope fit: exclude loop-entry-dominated sizes
                data[(bench, int(width))].append((int(size), float(ns)))
    return data, alloc_bad


def slope(points):
    by_size = defaultdict(list)
    for size, ns in points:
        by_size[size].append(ns)
    pts = sorted((s, statistics.median(v)) for s, v in by_size.items())
    if len(pts) < 3:
        return None, pts
    xs = [math.log(s) for s, _ in pts]
    ys = [math.log(ns) for _, ns in pts]
    mx, my = statistics.mean(xs), statistics.mean(ys)
    k = sum((x - mx) * (y - my) for x, y in zip(xs, ys)) / sum((x - mx) ** 2 for x in xs)
    return k, pts


def main(argv):
    if len(argv) < 2:
        print("FAIL no input files")
        return 1
    rc = 0
    for path in argv[1:]:
        data, alloc_bad = parse(path)
        if not data:
            rc = 1
            print(f"FAIL no benchmark lines parsed in {path}")
            continue
        print(f"== {path} ==")
        if alloc_bad:
            rc = 1
            print(f"FAIL allocs>0: {alloc_bad[0]} (+{len(alloc_bad) - 1} more)")
        for (bench, width), points in sorted(data.items()):
            k, pts = slope(points)
            if k is None:
                print(f"{bench} width={width}: <3 sizes, no slope")
                continue
            big_size, big_ns = pts[-1]
            flag = "" if (bench != "BenchmarkCountVarints" or 0.80 <= k <= 1.20) else "  FAIL slope"
            if flag:
                rc = 1
            print(
                f"{bench} width={width}: slope k={k:.3f} "
                f"ns/byte@{big_size}={big_ns / big_size:.4f} "
                f"({big_ns:.1f} ns/op){flag}"
            )
    return rc


if __name__ == "__main__":
    sys.exit(main(sys.argv))
