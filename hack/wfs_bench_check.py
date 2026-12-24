#!/usr/bin/env python3
"""Weighted fair share benchmark arithmetic checker (no measurement).

Usage: wfs_bench_check.py bench-before.txt bench-after.txt
Parses `go test -bench` result lines, requires exactly the 10 WFS
leaves x count=10 in each arm with the README split benchtime
(stall leaves 10 iters, Pick100 20000, Complete1 200000), and prints
median delta + exact two-sided Mann-Whitney p per leaf.

This checks ARITHMETIC ONLY. It cannot verify the quiet >=2-CPU host
precondition, same host/session, or patch sha: the verifier records
those (VERIFIER-PACKET.md). A PASS here on a loaded/1-CPU host is
still result UNKNOWN. Exit 1 on any structural mismatch (missing/extra
leaf, wrong count/iterations, malformed/non-positive ns/op, mixed or
mismatched GOMAXPROCS suffix between arms) so a partial or cross-host
bench cannot pass silently. Prune leaves (sweep itself, unchanged by
design) regressing >+5% at p<0.05 are tagged PRUNE-REGRESSION and
counted in the summary: background CPU cost must be reported, not
hidden behind the return collapse (wave7; wave2 CCI 1k-stale cell
+13.58% p~0.043 is exactly this). Wave14: the same p<0.05 bar
applies to the return collapse and the tax tag — a median collapse
at p~0.31 (bimodal arms) previously printed RETURN-COLLAPSE/YES
rc=0, and TAX<=+5% at p~0.74; both now read NSIG/INCONCLUSIVE and
a non-significant collapse exits 1. Wave15: a -1 GOMAXPROCS suffix
(1-CPU arm, below the >=2-CPU benchmark floor) and FAIL/panic/DATA RACE
lines in either arm previously passed rc=0 YES; both now exit 1.
Wave16: (1) median+p collapse laundered a tail stall — 2/10 after
MaybePrune samples at 20ms (worse than before) still printed YES
p~0.023; collapse now also requires after max < before median/5
(real wave2b after max is 0.02-0.15x that bar). (2) pkg:/cpu:/
goos:/goarch: headers were ignored, so cross-package/cross-CPU arms
passed rc=0; a header present in either arm must now be present and
equal in both (headerless split extracts stay arithmetic-only).
Wave17: (1) `fatal error:`/`exit status`/`signal:` lines in an arm
passed rc=0 YES (crashed run laundered as clean bench); now exit 1
like FAIL/panic/DATA RACE. (2) median+p tax/prune tags laundered a
cost tail — top-2 after Pick100/Complete1/Prune1kStale samples at
10x left medians, p and tags byte-identical rc=0; a TAX/PRUNE leaf
whose after max exceeds 2x the before median now tags
TAIL>2x-before-median and exits 1 (rerun; cost is not median-only).
Real wave2b after-max/before-median is 0.83-1.57x on those leaves.
Wave18: (1) B/op+allocs/op were parsed away — after arm at 100x
allocs passed rc=0 YES; alloc fields now required on all lines if
present in either arm, and median allocs +>=3 or B/op >2x (+>512B)
on any leaf tags ALLOC-REGRESSION rc=1 (real max +2 allocs spawn,
B ratio <=1.09). (2) best after sample duplicated x10 per leaf
passed rc=0; >3 identical ns/op in one leaf arm now exits 1
(real max multiplicity 2, Complete1 integer ns). (3) before-arm
contamination laundered tax: top-5 before Pick100/Complete1 at 3x
flipped +5.03/+22.62% TAX to -46/-40% INCONCLUSIVE rc=0 (a
before-max/median bar failed this repro: median inflates with the
contamination). TAX leaves run 20000/200000 iters and are tight
(real max/min <=1.14 both arms); either tax arm max/min >1.5 now
tags TAX-SPREAD rc=1 INCONCLUSIVE rerun (contaminated ~3.4x;
PRUNE/RETURN excluded, real spread to 2.69/4.05x at 10 iters).
Wave19: (1) fake collapse — before MaybePrune x10 with after
MaybePrune replaced by after Prune values (no async benefit at
all) printed YES rc=0; pre-patch MaybePrune pays the same sweep
as the same-mix Prune leaf, so a before return/prune median
ratio >3 now tags RETURN-CONTROL rc=1 (real 1.16-1.94).
(2) alloc median laundered a tail — top-4 after Pick100 samples
at 100x B/op+allocs/op left the median untouched rc=0; after
max allocs >= before median+5, or after max B/op >3x before
median (+>1024B), now tags ALLOC-TAIL rc=1 (real max +2 allocs,
B max 660 vs median >=423). (3) foreign Benchmark lines,
`Found N data race(s)` and `--- SKIP` appended to a valid arm
passed rc=0 YES; any Benchmark line not matching a WFS leaf
and those markers now exit 1.
Wave20: (1) alloc fields stripped from BOTH arms passed rc=0
YES, hiding a 100x alloc regression — README split commands all
mandate -benchmem, so B/op+allocs/op are now required 100/100
in each arm. (2) partial-inline return — before MaybePrune x1.5
with after MaybePrune := 0.3x after Prune (still paying 30% of
the sweep inline) printed YES rc=0; after return/prune median
>=1/5 now tags RETURN-CONTROL rc=1 (real 0.004-0.043).
(3) tax median +12.45% at p~0.089 printed TAX-INCONCLUSIVE yet
rc=0 YES (unreported possible tax laundered as pass); TAX delta
>+5% with p>=0.05 now exits 1 inconclusive-rerun (delta<=+5%
nsig stays rc=0, bounded by median/spread/tail; real tax p<0.05).
(4) trailing junk after ns/op/allocs (`--- FAIL garbage` on the
bench line) passed rc=0; the leaf pattern is now end-anchored.
Wave21: (1) arm-scale laundering — after arm uniformly x0.5 ns
(faster host / contaminated before) flipped tax to -47/-39% and
printed YES rc=0; prune leaves are unchanged-by-design controls
and the patch cannot halve the sweep, so a median prune-leaf
delta < -20% now tags PRUNE-CONTROL rc=1 (arms incomparable;
real median +3.19%, leaves -29.36..+13.58). (2) extreme cost
under the tail bar — Pick100 +47.05%, Complete1 +53.28%, prune
to +41.97% (all p<0.05, after max <2x) printed report-as-cost
rc=0 YES; TAX/PRUNE delta >+40% at p<0.05 now tags
EXTREME-COST rc=1 (real max +22.62%; >+5%..+40% stays
report-as-cost for the maintainer). (3) before-alloc inflation
— before B/op+allocs x100 hid an after x10 alloc regression
rc=0; this harness (ResetTimer after setup, spawn-only allocs)
medians <=7 allocs / <=461 B/op per leaf-arm in wave2b, so a
leaf-arm median >20 allocs or >4096 B/op now tags
ALLOC-CONTROL rc=1.
Wave22 systematic sweep (both-arm/label/alloc-zero classes):
(1) both-arm ns scale x0.01/x0.1 and Pick100<->Complete1 label
swap (both arms) passed rc=0 YES — every relative gate is
scale/permutation invariant, but the absolutes are physically
impossible for this harness (Pick100 68-679ns = <7ns/candidate,
Complete1 2ns, Prune10kStale 50us = 5ns/entry delete+gauge;
swapped Pick100 median 219ns). Per-leaf median floors 7-31x
below wave2b medians now tag SCALE-CONTROL rc=1 (units/label/
fabrication error, not a faster host). No ceiling: a uniformly
slow/contaminated host preserves relative tax/collapse and the
quiet-host record is the verifier's, per the arithmetic-only
disclaimer. (2) alloc fields zeroed both arms, B/op=0 with
allocs>0 (and mirror), or flattened to 1 alloc/8B both arms
passed rc=0 YES, hiding any alloc regression — wave21 bounded
alloc medians only above. Go -benchmem cannot print B/op=0
with allocs>0 or vice versa (now exit 1 in parse), and every
leaf except Complete1 (real 0/0 both arms, completion on an
existing flow) medians 3-7 allocs / 117-461 B/op in wave2b, so
a non-Complete1 leaf-arm median <2 allocs or <64 B/op now tags
ALLOC-CONTROL rc=1. Sweep boundaries declared, not holes:
cpu999/fake-equal headers/garbage lines and both-arm x10/x100
ns stay rc=0 arithmetic-only (host identity/quiet is the
verifier record, this checker cannot authenticate it);
alloc +2 and tax +39% stay rc=0 by the wave18/21 thresholds
(report-as-cost for the maintainer, not laundered).
"""
import re
import statistics as st
import sys
from collections import Counter, defaultdict
from math import comb, isfinite

LEAVES = {  # leaf -> required iterations per run (README split)
    "BenchmarkWFSPrune1kFresh": 10, "BenchmarkWFSPrune1kStale": 10,
    "BenchmarkWFSPrune10kFresh": 10, "BenchmarkWFSPrune10kMix1pct": 10,
    "BenchmarkWFSPrune10kStale": 10, "BenchmarkWFSMaybePrune10kFresh": 10,
    "BenchmarkWFSMaybePrune10kMix1pct": 10,
    "BenchmarkWFSMaybePrune10kStale": 10,
    "BenchmarkWFSPick100": 20000, "BenchmarkWFSComplete1": 200000,
}
RETURN = [k for k in LEAVES if "MaybePrune" in k]
TAX = ["BenchmarkWFSPick100", "BenchmarkWFSComplete1"]
PAT = re.compile(r"^(BenchmarkWFS\w+)-(\d+)\s+(\d+)\s+(\d+(?:\.\d+)?) ns/op"
                 r"(?:\s+(\d+) B/op\s+(\d+) allocs/op)?$")
PRUNE = [k for k in LEAVES if "Prune" in k and "MaybePrune" not in k]
# Wave22 physical median floors (ns/op, either arm), 7-31x below
# wave2b medians: below these the line cannot be this harness
# (units/label/fabrication), whatever the relative deltas say.
FLOOR = {
    "BenchmarkWFSPrune1kFresh": 2000, "BenchmarkWFSPrune1kStale": 20000,
    "BenchmarkWFSPrune10kFresh": 20000,
    "BenchmarkWFSPrune10kMix1pct": 20000,
    "BenchmarkWFSPrune10kStale": 200000,
    "BenchmarkWFSMaybePrune10kFresh": 1000,
    "BenchmarkWFSMaybePrune10kMix1pct": 1000,
    "BenchmarkWFSMaybePrune10kStale": 1000,
    "BenchmarkWFSPick100": 1000, "BenchmarkWFSComplete1": 20,
}

HDR = ("pkg:", "cpu:", "goos:", "goarch:")

def parse(path):
    data, cpus, hdr = defaultdict(list), set(), {}
    alloc, nalloc = defaultdict(list), 0  # leaf -> [(B/op, allocs/op)]
    try:
        with open(path, errors="replace") as fh:
            lines = fh.readlines()
    except OSError as ex:
        sys.exit(f"{path}: {ex.strerror}")
    for ln in lines:
        s = ln.strip()
        if s.startswith(("FAIL", "--- FAIL", "--- SKIP", "panic:",
                         "WARNING: DATA RACE", "fatal error:",
                         "exit status", "signal:")) or \
                (s.startswith("Found ") and "data race" in s):
            sys.exit(f"{path}: failure marker in bench arm: {s[:80]} "
                     "(arm is not a clean bench run, result UNKNOWN)")
        if s.startswith("Benchmark") and not PAT.match(s):
            sys.exit(f"{path}: foreign/malformed benchmark line: {s[:80]} "
                     "(arm is not a clean WFS split extract, result UNKNOWN)")
        for h in HDR:
            if s.startswith(h):
                if h in hdr and hdr[h] != s:
                    sys.exit(f"{path}: conflicting {h} headers in one arm")
                hdr[h] = s
        m = PAT.match(s)
        if m:
            leaf, cpu = m.group(1), int(m.group(2))
            iters, ns = int(m.group(3)), float(m.group(4))
            cpus.add(cpu)
            if ns <= 0 or not isfinite(ns):
                sys.exit(f"{path}: {leaf} ns/op={ns} not positive finite")
            if leaf not in LEAVES:
                sys.exit(f"{path}: unknown leaf {leaf}")
            if iters != LEAVES[leaf]:
                sys.exit(f"{path}: {leaf} iters={iters}, need {LEAVES[leaf]} "
                         f"(split benchtime; single 10x cannot measure tax)")
            data[leaf].append(ns)
            if m.group(5) is not None:
                b_op, a_op = int(m.group(5)), int(m.group(6))
                if (b_op == 0) != (a_op == 0):
                    sys.exit(f"{path}: {leaf} {b_op} B/op {a_op} allocs/op "
                             "inconsistent (go -benchmem cannot print "
                             "one zero without the other, result UNKNOWN)")
                alloc[leaf].append((b_op, a_op))
                nalloc += 1
    for leaf in LEAVES:
        if len(data[leaf]) != 10:
            sys.exit(f"{path}: {leaf} n={len(data[leaf])}, need count=10")
        dup = Counter(data[leaf]).most_common(1)[0][1]
        if dup > 3 and sorted(data[leaf])[5] > 1000:
            sys.exit(f"{path}: {leaf} {dup}/10 identical ns/op samples "
                     "(duplicated/fabricated arm, result UNKNOWN)")
    if len(cpus) != 1:
        sys.exit(f"{path}: mixed GOMAXPROCS suffixes {sorted(cpus)}, need one")
    return data, cpus.pop(), hdr, alloc, nalloc

def mwu_p(a, b):
    """Exact two-sided Mann-Whitney p, n1=n2=10, ties via midranks.

    Enumerates U distribution by DP over rank assignments; with ties
    the midrank U is used against the no-tie distribution (standard
    approximation, labelled p~)."""
    vals = sorted([(v, 0) for v in a] + [(v, 1) for v in b])
    ranks, i = [0.0] * len(vals), 0
    while i < len(vals):
        j = i
        while j + 1 < len(vals) and vals[j + 1][0] == vals[i][0]:
            j += 1
        for k in range(i, j + 1):
            ranks[k] = (i + j) / 2 + 1
        i = j + 1
    r1 = sum(r for r, (_, g) in zip(ranks, vals) if g == 0)
    u1 = r1 - len(a) * (len(a) + 1) / 2
    u = min(u1, len(a) * len(b) - u1)
    # DP over (chosen, rank-sum): count assignments of ranks 1..20
    dp = {(0, 0): 1}
    for r in range(1, 21):
        for (c, s), n in list(dp.items()):
            if c < 10:
                dp[(c + 1, s + r)] = dp.get((c + 1, s + r), 0) + n
    total = comb(20, 10)
    # U <= u  <=>  rank-sum <= u + 55
    tail = sum(n for (c, s), n in dp.items() if c == 10 and s <= u + 55)
    return min(1.0, 2 * tail / total)

def aa_main(before_path, after_path):
    """A/A control: same code both arms, one session. A return
    collapse or large tax here invalidates the session (drift,
    contamination, mislabelled arms), so the paired A/B verdict
    from the same dispatch must not be trusted (result UNKNOWN)."""
    before, cpu_b, hdr_b, _alloc_b, na_b = parse(before_path)
    after, cpu_a, hdr_a, _alloc_a, na_a = parse(after_path)
    if na_b != 100 or na_a != 100:
        sys.exit(f"A/A alloc fields missing: {na_b}/100 {na_a}/100")
    if cpu_b != cpu_a or cpu_b < 2:
        sys.exit(f"A/A GOMAXPROCS mismatch/floor: -{cpu_b} vs -{cpu_a}")
    for h in HDR:
        if hdr_b.get(h) != hdr_a.get(h):
            sys.exit(f"A/A header mismatch {h}")
    bad = 0
    for leaf in LEAVES:
        mb, ma = st.median(before[leaf]), st.median(after[leaf])
        delta = (ma - mb) / mb * 100
        p = mwu_p(before[leaf], after[leaf])
        tag = ""
        if leaf in RETURN and ma < mb / 5:
            tag = "AA-COLLAPSE (same code collapsed: session invalid)"; bad += 1
        if leaf in TAX and abs(delta) > 20 and p < 0.05:
            tag = "AA-TAX-DRIFT>20% p<0.05 (session invalid)"; bad += 1
        if leaf in PRUNE and (delta < -20 or delta > 40) and p < 0.05:
            tag = "AA-PRUNE-DRIFT (arms incomparable)"; bad += 1
        print(f"A/A {leaf:38} a={mb:12.0f}ns b={ma:12.0f}ns "
              f"delta={delta:+7.2f}% p~{p:.2g} {tag}")
    print("A/A control:", "PASS (no collapse/drift; A/B may be read)"
          if not bad else f"FAIL {bad} leaves; A/B verdict void, rerun")
    sys.exit(0 if not bad else 1)

def main():
    if len(sys.argv) == 4 and sys.argv[1] == "--aa":
        aa_main(sys.argv[2], sys.argv[3]); return
    if len(sys.argv) != 3:
        sys.exit("usage: wfs_bench_check.py [--aa] bench-before.txt bench-after.txt")
    before, cpu_b, hdr_b, _alloc_b, na_b = parse(sys.argv[1])
    after, cpu_a, hdr_a, _alloc_a, na_a = parse(sys.argv[2])
    if na_b != 100 or na_a != 100:
        sys.exit(f"alloc fields missing: before {na_b}/100 after {na_a}/100 "
                 "lines carry B/op+allocs/op (README split mandates "
                 "-benchmem; alloc cost uncheckable, result UNKNOWN)")
    for h in HDR:
        if hdr_b.get(h) != hdr_a.get(h):
            sys.exit(f"header mismatch {h} before={hdr_b.get(h)!r} "
                     f"after={hdr_a.get(h)!r}: arms not same pkg/host "
                     "shape, result UNKNOWN")
    if cpu_b != cpu_a:
        sys.exit(f"GOMAXPROCS mismatch before=-{cpu_b} after=-{cpu_a}: "
                 "arms not same host/session shape, result UNKNOWN")
    if cpu_b < 2:
        sys.exit(f"GOMAXPROCS=-{cpu_b} below >=2-CPU benchmark floor: "
                 "1-CPU bench is smoke only, result UNKNOWN")
    print("Arithmetic only: host quiet/>=2CPU/same-session NOT verified here")
    ok, prune_reg, tail, alloc_reg, btail, control, tax_inc = True, 0, 0, 0, 0, 0, 0
    extreme, alloc_ctl, prune_deltas, scale_ctl = 0, 0, [], 0
    for leaf in LEAVES:
        mb, ma = st.median(before[leaf]), st.median(after[leaf])
        delta = (ma - mb) / mb * 100
        p = mwu_p(before[leaf], after[leaf])
        tag = ""
        if leaf in RETURN:
            tail_ok = max(after[leaf]) < mb / 5
            collapsed = ma < mb / 5 and p < 0.05 and tail_ok
            tag = ("RETURN-COLLAPSE" if collapsed else
                   "RETURN-TAIL-NOT-COLLAPSED" if ma < mb / 5 and not tail_ok else
                   "RETURN-COLLAPSE-NSIG" if ma < mb / 5 else
                   "RETURN-NOT-COLLAPSED")
            ok &= collapsed
            prune_leaf = leaf.replace("MaybePrune", "Prune")
            ratio = mb / st.median(before[prune_leaf])
            if ratio > 3:
                tag += f" RETURN-CONTROL (before return/prune {ratio:.1f}x >3)"
                control += 1
            aratio = ma / st.median(after[prune_leaf])
            if aratio >= 0.2:
                tag += (f" RETURN-CONTROL (after return/prune {aratio:.2f}x "
                        ">=1/5, return still pays sweep inline)")
                control += 1
        if leaf in TAX:
            tag = ("TAX<=+5%" if delta <= 5 and p < 0.05 else
                   "TAX>+5% report-as-cost" if delta > 5 and p < 0.05 else
                   "TAX-INCONCLUSIVE p>=0.05")
            if delta > 5 and p >= 0.05:
                tax_inc += 1
        if leaf in PRUNE:
            prune_deltas.append(delta)
        if min(mb, ma) < FLOOR[leaf]:
            tag = (tag + " " if tag else "") + \
                f"SCALE-CONTROL (median {mb:.0f}->{ma:.0f}ns below harness floor {FLOOR[leaf]}ns)"
            scale_ctl += 1
        if leaf in TAX + PRUNE and delta > 40 and p < 0.05:
            tag = (tag + " " if tag else "") + "EXTREME-COST>+40%"
            extreme += 1
        if leaf in PRUNE and delta > 5 and p < 0.05:
            tag = (tag + " " if tag else "") + "PRUNE-REGRESSION>+5% report-as-cost"
            prune_reg += 1
        if leaf in TAX + PRUNE and max(after[leaf]) > 2 * mb:
            tag = (tag + " " if tag else "") + \
                f"TAIL>2x-before-median (max {max(after[leaf]) / mb:.1f}x)"
            tail += 1
        if leaf in TAX and (max(before[leaf]) / min(before[leaf]) > 1.5
                            or max(after[leaf]) / min(after[leaf]) > 1.5):
            tag = (tag + " " if tag else "") + \
                (f"TAX-SPREAD (before max/min {max(before[leaf]) / min(before[leaf]):.1f}x, "
                 f"after {max(after[leaf]) / min(after[leaf]):.1f}x)")
            btail += 1
        if na_b:
            bytes_before = st.median(x[0] for x in _alloc_b[leaf])
            bytes_after = st.median(x[0] for x in _alloc_a[leaf])
            allocs_before = st.median(x[1] for x in _alloc_b[leaf])
            allocs_after = st.median(x[1] for x in _alloc_a[leaf])
            if max(allocs_before, allocs_after) > 20 or max(bytes_before, bytes_after) > 4096 or \
                    (leaf != "BenchmarkWFSComplete1" and
                     (min(allocs_before, allocs_after) < 2 or min(bytes_before, bytes_after) < 64)):
                tag = (tag + " " if tag else "") + \
                    f"ALLOC-CONTROL (median B/op {bytes_before:.0f}->{bytes_after:.0f}, allocs {allocs_before:.0f}->{allocs_after:.0f}; harness bound 64-4096B/2-20, Complete1 exempt low)"
                alloc_ctl += 1
            if allocs_after - allocs_before >= 3 or (bytes_after > 2 * bytes_before and bytes_after - bytes_before > 512):
                tag = (tag + " " if tag else "") + \
                    f"ALLOC-REGRESSION (B/op {bytes_before:.0f}->{bytes_after:.0f}, allocs {allocs_before:.0f}->{allocs_after:.0f})"
                alloc_reg += 1
            bmax = max(x[0] for x in _alloc_a[leaf])
            amax = max(x[1] for x in _alloc_a[leaf])
            if amax - allocs_before >= 5 or (bmax > 3 * bytes_before and bmax - bytes_before > 1024):
                tag = (tag + " " if tag else "") + \
                    f"ALLOC-TAIL (after max {bmax} B/op {amax} allocs vs before median {bytes_before:.0f}/{allocs_before:.0f})"
                alloc_reg += 1
        print(f"{leaf:38} before={mb:12.0f}ns after={ma:12.0f}ns "
              f"delta={delta:+7.2f}% p~{p:.2g} {tag}")
    prune_ctl = 1 if st.median(prune_deltas) < -20 else 0
    print(f"prune-control median delta {st.median(prune_deltas):+.2f}% "
          f"({'PRUNE-CONTROL arms incomparable' if prune_ctl else 'ok, >=-20%'})")
    print("return collapse reproduced (all 3 MaybePrune leaves median+max <1/5, p<0.05):",
          "YES" if ok else "NO")
    print(f"prune-leaf regressions >+5% p<0.05: {prune_reg} "
          "(background sweep CPU cost; report, do not hide)")
    print(f"tax/prune tail leaves (after max >2x before median): {tail} "
          "(>0 = INCONCLUSIVE rerun, median cost understates tail)")
    print(f"alloc-regression/tail leaves: {alloc_reg}; tax-spread leaves: {btail}; "
          f"return-control leaves: {control}; tax-inconclusive>+5% leaves: "
          f"{tax_inc} (>0 any = INCONCLUSIVE rerun)")
    print(f"extreme-cost>+40% leaves: {extreme}; alloc-control leaves: "
          f"{alloc_ctl}; prune-control: {prune_ctl}; scale-control leaves: "
          f"{scale_ctl} (>0 any = INCONCLUSIVE rerun)")
    print("PASS still needs: quiet >=2-CPU host record + tax p<0.05 "
          "delta<=+5% or tax reported as cost + verifier != author.")
    sys.exit(0 if ok and not tail and not alloc_reg and not btail
             and not control and not tax_inc and not extreme
             and not alloc_ctl and not prune_ctl and not scale_ctl else 1)

if __name__ == "__main__":
    main()
