#!/usr/bin/env python3
#
# Copyright 2026 The llm-d Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Quotability gate for tail-latency (p99-ms) benchmark claims.

A large raw CV does not by itself kill a claim, and a large median ratio
does not by itself prove one. Example (example): new-arm p99-ms CV
126% from one outlier rep, median ratio 110.98x, worst pair 9.51x, but
no A/A control, so not quotable. This checker makes the decision on
log scale, where multiplicative noise is additive:

  * provenance: AA1/AA2/OLD/NEW are four distinct files (sha256+inode);
    feeding one file as its own A/A control exits 3.
  * A/A: median p99-ms ratio AA1 vs AA2 must be < 1.2 (machine floor).
  * effect: bootstrap 95% CI of the OLD/NEW median ratio; the CI lower
    bound, not the point estimate, must clear --min-speedup (default 5x).
    A 110x median with a CI lower bound of 8x is quotable as ">=5x,
    median 110x"; a 110x median whose CI crosses 5x is not.
  * pairing: when OLD/NEW have equal n (interleaved rounds, same round
    index = same host conditions), also report the paired geometric-mean
    ratio and its log-scale CI; drift shared by a round cancels there.
  * MDE: minimum detectable ratio at 80% power from pooled log-SD, so a
    reader can see what the run could and could not resolve.
  * alloc gate: median allocs/op NEW must not exceed OLD by >0.5 and
    >1% (same rule as bench_gate_check.py); allocs are near-deterministic
    and a tail win bought with allocations is not a win.
  * CV and worst-pair are always printed next to any quote.

Exit 0 = quotable, 2 = not quotable, 3 = unparseable/provenance fail.
Options may only tighten the pre-registered bars.
"""

import argparse
import hashlib
import math
import os
import random
import re
import statistics
import sys

LINE = re.compile(r"^(Benchmark\S+?)(?:-\d+)?\s+\d+\s+(.+)$")
METRIC = re.compile(r"([\d.eE+-]+)\s+(p99-ms|allocs/op|B/op)\b")


def parse(path):
    out = {}
    with open(path, encoding="utf-8", errors="replace") as fh:
        for raw in fh:
            m = LINE.match(raw.strip())
            if not m:
                continue
            for value, metric in METRIC.findall(m.group(2)):
                out.setdefault(m.group(1), {}).setdefault(metric, []).append(float(value))
    return out


def cv(vals):
    if len(vals) < 2 or statistics.mean(vals) == 0:
        return 0.0
    return statistics.stdev(vals) / statistics.mean(vals)


def log_sd(vals):
    logs = [math.log(v) for v in vals if v > 0]
    return statistics.stdev(logs) if len(logs) > 1 else 0.0


def bootstrap_median_ratio_ci(old, new, seed=42, reps=10000):
    rng = random.Random(seed)
    ratios = []
    for _ in range(reps):
        mo = statistics.median(rng.choices(old, k=len(old)))
        mn = statistics.median(rng.choices(new, k=len(new)))
        if mn > 0:
            ratios.append(mo / mn)
    ratios.sort()
    return ratios[int(0.025 * len(ratios))], ratios[int(0.975 * len(ratios)) - 1]


def paired_ratio_ci(old, new):
    """Geometric-mean paired ratio + normal-approx 95% CI on log diffs."""
    diffs = [math.log(o) - math.log(n) for o, n in zip(old, new) if o > 0 and n > 0]
    if len(diffs) < 3:
        return None
    mean = statistics.mean(diffs)
    half = 1.96 * statistics.stdev(diffs) / math.sqrt(len(diffs))
    return math.exp(mean), math.exp(mean - half), math.exp(mean + half)


def mde_ratio(old, new):
    """Min ratio detectable at 80% power, alpha=0.05 two-sided, log scale."""
    pooled = math.sqrt((log_sd(old) ** 2 + log_sd(new) ** 2) / 2)
    return math.exp(2.8 * pooled * math.sqrt(1 / len(old) + 1 / len(new)))


class _Parser(argparse.ArgumentParser):
    def error(self, message):
        self.print_usage(sys.stderr)
        print(f"UNPARSABLE {message}", file=sys.stderr)
        raise SystemExit(3)


def main(argv):
    p = _Parser(description="p99-ms quotability gate (see module docstring)")
    for name in ("aa1", "aa2", "old", "new"):
        p.add_argument(name)
    p.add_argument("--min-count", type=int, default=20)
    p.add_argument("--aa-max-ratio", type=float, default=1.2)
    p.add_argument("--min-speedup", type=float, default=5.0)
    ns = p.parse_args(argv[1:])
    if (ns.min_count < 10 or not math.isfinite(ns.aa_max_ratio)
            or not 1.0 < ns.aa_max_ratio <= 1.2
            or not math.isfinite(ns.min_speedup) or ns.min_speedup < 5.0):
        print("UNPARSABLE options may only tighten bars: --min-count>=10, "
              "1<--aa-max-ratio<=1.2, --min-speedup>=5")
        return 3
    paths = [ns.aa1, ns.aa2, ns.old, ns.new]
    labels = ["AA1", "AA2", "OLD", "NEW"]
    try:
        digests, inodes = [], []
        for path in paths:
            with open(path, "rb") as fh:
                digests.append(hashlib.sha256(fh.read()).hexdigest())
            st = os.stat(path)
            inodes.append((st.st_dev, st.st_ino))
        data = [parse(path) for path in paths]
    except OSError as exc:
        print(f"UNPARSABLE {exc}")
        return 3
    for i in range(4):
        for j in range(i + 1, 4):
            if digests[i] == digests[j] or inodes[i] == inodes[j]:
                print(f"PROVENANCE-FAIL {labels[i]} and {labels[j]} are the same "
                      "file; self-A/A is not a control")
                return 3
    benches = sorted(set(data[2]) | set(data[3]))
    if not benches:
        print("NOT-QUOTABLE no benchmark lines in OLD/NEW")
        return 3
    ok = True
    for b in benches:
        arms = [d.get(b, {}).get("p99-ms", []) for d in data]
        if any(len(a) < ns.min_count for a in arms):
            print(f"NOT-QUOTABLE {b} n={[len(a) for a in arms]} < {ns.min_count}")
            ok = False
            continue
        _aa1, _aa2, old, new = arms
        med = [statistics.median(a) for a in arms]
        if min(med) <= 0:
            print(f"NOT-QUOTABLE {b} non-positive median")
            ok = False
            continue
        aa_ratio = max(med[0], med[1]) / min(med[0], med[1])
        speedup = med[2] / med[3]
        ci_lo, ci_hi = bootstrap_median_ratio_ci(old, new)
        worst = min(old) / max(new)
        alloc_old = data[2].get(b, {}).get("allocs/op", [])
        alloc_new = data[3].get(b, {}).get("allocs/op", [])
        alloc_ok, alloc_msg = False, "allocs missing (required)"
        if alloc_old and alloc_new:
            ao, an = statistics.median(alloc_old), statistics.median(alloc_new)
            alloc_ok = not (an - ao > 0.5 and an - ao > 0.01 * ao)
            alloc_msg = f"allocs/op {ao:g}->{an:g} ({an / ao:.3f}x)" if ao else "allocs/op 0 base"
        quotable = aa_ratio < ns.aa_max_ratio and ci_lo >= ns.min_speedup and alloc_ok
        ok = ok and quotable
        paired = paired_ratio_ci(old, new) if len(old) == len(new) else None
        paired_msg = (f" paired_geo={paired[0]:.2f}x CI[{paired[1]:.2f},{paired[2]:.2f}]"
                      if paired else " paired=n/a")
        print(f"{'QUOTABLE' if quotable else 'NOT-QUOTABLE'} {b} "
              f"n={len(old)}/{len(new)} aa_ratio={aa_ratio:.3f}(bar<{ns.aa_max_ratio}) "
              f"speedup_median={speedup:.2f}x CI95[{ci_lo:.2f},{ci_hi:.2f}]"
              f"(bar lo>={ns.min_speedup}) worst_pair={worst:.2f}x{paired_msg} "
              f"cv_old={cv(old):.1%} cv_new={cv(new):.1%} "
              f"logsd_old={log_sd(old):.3f} logsd_new={log_sd(new):.3f} "
              f"mde80={mde_ratio(old, new):.2f}x {alloc_msg} "
              f"medians_ms aa={med[0]:.4f}/{med[1]:.4f} old={med[2]:.4f} new={med[3]:.4f}")
    print("RESULT " + ("QUOTABLE" if ok else "NOT-QUOTABLE"))
    return 0 if ok else 2


if __name__ == "__main__":
    sys.exit(main(sys.argv))
