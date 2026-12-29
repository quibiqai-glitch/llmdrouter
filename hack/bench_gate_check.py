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
increases beyond max(64 B, 1% of base) warn, and fail on claim runs
(--fail-bop) and in A/A mode (--mode aa), since byte counts can move
with map growth and size-class effects. A/A is a head-vs-itself
control: median allocs/op and B/op must not move in either direction
(allocs tolerance 0.02/op for amortised fractional allocs, disclosed
in the failure text); ns/op is report-only and the A/A ns verdict is
printed explicitly, never implied by a green allocs gate. When every
bench is CV-suppressed the verdict is NO DATA, never a flat 0.0%.

Requested extra benches (--require-selection pkg|regex, repeatable)
must each match at least one benchmark that actually ran on both
sides; a typo, a regex matching nothing, or an entry dropped by the
selection cap fails loudly instead of printing a core-only green.

Each side needs at least --min-samples samples per benchmark (default
8) and every benchmark must appear on both sides; a short or
one-sided result is a broken measurement, not a pass. Intentionally
added or removed benchmarks are exempted with --allow-missing REGEX
(repeatable, matched against "<pkg> <benchmark>").

Each benchmark also gets a verdict label for the summary. Timing is
only labelled Measured when the coefficient of variation (CV) of ns/op
is at most 10% on both sides; above that the ns/op delta is suppressed
and the label is No-verdict (~). An allocs/op regression overrides both.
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
CV_LIMIT_PCT = 10.0

VERDICT_MEASURED = "Measured"
VERDICT_NO_VERDICT = "No-verdict (~)"
VERDICT_ALLOC_REGRESSION = "Alloc-regression"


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


def _go_regex(pattern):
    """Translate Go-only regex syntax Python re rejects.

    Go supports \\Q...\\E literal quoting; Python re does not.
    Rewrite each quoted span as re.escape of its literal text.
    """
    out, i = [], 0
    while i < len(pattern):
        if pattern.startswith("\\Q", i):
            end = pattern.find("\\E", i + 2)
            if end == -1:
                out.append(re.escape(pattern[i + 2:]))
                break
            out.append(re.escape(pattern[i + 2:end]))
            i = end + 2
        else:
            out.append(pattern[i])
            i += 1
    return "".join(out)


def _split_unbracketed(pattern, sep="/"):
    """Split on sep only at regex top level.

    A sep inside a character class ([ab/c], [^/], []/]), a group
    (Benchmark(Foo|Bar)), escaped (\\/, \\|), a POSIX class
    ([[:alpha:]/]), or \\Q...\\E quoting is regex syntax, not a
    separator. An unterminated class/group stays one part and
    fails at compile, preserving the bad-regex path.
    """
    parts, cur, i, in_class, depth = [], [], 0, False, 0
    while i < len(pattern):
        if not in_class and pattern.startswith("\\Q", i):
            end = pattern.find("\\E", i + 2)
            end = len(pattern) if end == -1 else end + 2
            cur.append(pattern[i:end]); i = end; continue
        ch = pattern[i]
        if ch == "\\" and i + 1 < len(pattern):
            cur.append(pattern[i:i+2]); i += 2; continue
        if in_class and pattern.startswith("[:", i):
            end = pattern.find(":]", i + 2)
            if end != -1:
                cur.append(pattern[i:end+2]); i = end + 2; continue
        if ch == "[" and not in_class:
            in_class = True; cur.append(ch); i += 1
            if i < len(pattern) and pattern[i] == "^":
                cur.append("^"); i += 1
            if i < len(pattern) and pattern[i] == "]":
                cur.append("]"); i += 1
            continue
        if ch == "]" and in_class:
            in_class = False
        if not in_class:
            if ch == "(":
                depth += 1
            elif ch == ")" and depth:
                depth -= 1
            elif ch == sep and depth == 0:
                parts.append("".join(cur)); cur = []; i += 1; continue
        cur.append(ch); i += 1
    parts.append("".join(cur))
    return parts


def split_selection_entry(entry):
    """(pkg, [regex...]) for pkg|regex|regex; pipes inside groups,
    classes, escapes or \\Q..\\E belong to the regex."""
    pkg, _, rest = entry.partition("|")
    return pkg, [r for r in _split_unbracketed(rest, "|") if r]


def _bench_name_matches(pattern, name):
    """True when a Go -test.bench pattern selects benchmark name.

    bench-gate.sh anchors each pattern (^pattern$); Go matches it
    element-wise across "/" sub-benchmark levels, so a pattern naming
    the parent selects its sub-benchmarks too.
    """
    pattern_parts = _split_unbracketed(pattern)
    name_parts = name.split("/")
    if len(pattern_parts) > len(name_parts):
        return False
    return all(re.fullmatch(_go_regex(pat), part)
               for pat, part in zip(pattern_parts, name_parts))


def selection_matches(entry, results):
    """Return [(regex, [matched (pkg, name) keys])] for a pkg|regex entry.

    The entry format mirrors bench-gate.sh SELECTION: pkg|regex, with
    further |-separated regexes each run as its own anchored pattern.
    pkg is a repo-relative path; output pkg lines carry the module
    prefix, so a path-suffix match counts.
    """
    pkg, regexes = split_selection_entry(entry)
    matched = []
    for regex in regexes:
        # Compile before filtering: a malformed regex is a bad
        # regex even when the package has no parsed rows.
        for part in _split_unbracketed(regex):
            re.compile(_go_regex(part))
        keys = sorted(
            (out_pkg, name) for (out_pkg, name) in results
            if (out_pkg == pkg or out_pkg.endswith("/" + pkg))
            and _bench_name_matches(regex, name)
        )
        matched.append((regex, keys))
    return pkg, matched


def selection_report(base_text, pr_text, entries):
    """Human lines naming what each required selection matched."""
    base = parse_bench(base_text)
    pr = parse_bench(pr_text)
    lines = []
    for entry in entries:
        pkg, regexes = split_selection_entry(entry)
        if not regexes:
            lines.append(
                f"extra selection matched (base|pr): {entry} "
                f"-> 0 bench(es): NONE (no regex given)"
            )
            continue
        for side, results in (("base", base), ("pr", pr)):
            for regex in regexes:
                try:
                    _, matched = selection_matches(
                        f"{pkg}|{regex}", results)
                except re.error as exc:
                    # compare() already records the FAIL; the report
                    # must not crash main() before it is printed.
                    lines.append(
                        f"extra selection matched ({side}): "
                        f"{pkg}|{regex} -> 0 bench(es): NONE "
                        f"(bad regex: {exc})"
                    )
                    continue
                for _, keys in matched:
                    names = [name for _, name in keys]
                    shown = ", ".join(names) if names else "NONE"
                    lines.append(
                        f"extra selection matched ({side}): "
                        f"{pkg}|{regex} -> {len(names)} bench(es): "
                        f"{shown}"
                    )
    return lines


def compare(base_text, pr_text, min_samples=DEFAULT_MIN_SAMPLES,
            allow_missing=(), mode="ab", fail_bop=False,
            require_selection=(), require_any_selection=()):
    """Return (failures, warnings, rows, missing) comparing allocs/op and B/op.

    rows entries: (pkg, name, metric, base_med, pr_med, base_n, pr_n,
    base_mad, pr_mad, base_min, base_max, pr_min, pr_max).
    missing lists one-sided benchmarks that were allowlisted; one-sided
    benchmarks without an allowlist match are failures.
    """
    if mode not in ("ab", "aa"):
        raise ValueError(f"bad mode: {mode!r} (want ab or aa)")
    base = parse_bench(base_text)
    pr = parse_bench(pr_text)
    allow_res = [re.compile(pat) for pat in allow_missing]
    failures, warnings, rows, missing = [], [], [], []

    def allowlisted(key):
        return any(r.search(f"{key[0]} {key[1]}") for r in allow_res)

    # A requested bench that matched nothing did not run: the run is
    # core-only and must not print green. Both sides are required, so
    # a bench new in the PR needs a harness-first landing on base.
    for entry in require_selection:
        per_side = {}
        for side, results in (("base", base), ("pr", pr)):
            try:
                pkg, matched = selection_matches(entry, results)
            except re.error as exc:
                failures.append(
                    f"extra selection {entry!r}: bad regex ({exc})")
                per_side = None
                break
            if not matched:
                failures.append(
                    f"extra selection {entry!r}: no regex given")
                per_side = None
                break
            per_side[side] = matched
            for regex, keys in matched:
                if not keys:
                    failures.append(
                        f"extra selection matched no bench on {side} "
                        f"side: {pkg}|{regex} (requested bench did "
                        f"not run; typo, empty match, or dropped by "
                        f"the selection cap)"
                    )
        if per_side is None:
            continue
        # Per-side matches are not enough: different benches on each
        # side can satisfy one regex while --allow-missing downgrades
        # both one-sided rows to warnings, passing without measuring
        # any requested bench on both sides. Require a common
        # (pkg, name) key per regex.
        for (regex, base_keys), (_, pr_keys) in zip(
                per_side["base"], per_side["pr"]):
            if base_keys and pr_keys and not set(base_keys) & set(pr_keys):
                failures.append(
                    f"extra selection matched no common bench on both "
                    f"sides: {pkg}|{regex} (base: "
                    f"{', '.join(name for _, name in base_keys)}; pr: "
                    f"{', '.join(name for _, name in pr_keys)}; a "
                    f"requested bench must run on both sides)"
                )

    # Core selections: each regex must produce rows on at least one
    # side. A core bench renamed away on both sides otherwise
    # vanishes silently and the gate greens on the remaining rows
    # (zero-row PASS). One-sided core loss stays governed by
    # --allow-missing above/below, not by this check.
    for entry in require_any_selection:
        try:
            pkg, regexes = split_selection_entry(entry)
            if not regexes:
                failures.append(f"core selection {entry!r}: no regex given")
                continue
            for regex in regexes:
                hits = 0
                for results in (base, pr):
                    _, matched = selection_matches(f"{pkg}|{regex}", results)
                    hits += sum(len(keys) for _, keys in matched)
                if not hits:
                    failures.append(
                        f"core selection matched no bench on either "
                        f"side: {pkg}|{regex} (zero rows; renamed or "
                        f"removed benchmark must not pass silently)")
        except re.error as exc:
            failures.append(f"core selection {entry!r}: bad regex ({exc})")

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
                if mode == "aa":
                    # Exact for integer allocs; 0.02/op absorbs
                    # amortised fractional allocs (once per ~100 ops
                    # reports 0.01 vs 0.02 by iteration count alone).
                    if abs(increase) > max(0.02, 3 * pooled):
                        failures.append(
                            f"{detail} A/A control moved: delta "
                            f"{increase:g} beyond max(0.02, 3xMAD)"
                        )
                    elif pooled > 0:
                        warnings.append(
                            f"{detail} A/A allocs spread: pooled "
                            f"MAD {pooled:g}"
                        )
                else:
                    threshold = max(0.5, 3 * pooled, 0.0025 * base_med)
                    if increase > threshold:
                        failures.append(
                            f"{detail} increase {increase:g} "
                            f"> threshold {threshold:g}"
                        )
            elif mode == "aa" and abs(increase) > max(64, 0.01 * base_med):
                failures.append(
                    f"{detail} A/A control moved: B/op delta "
                    f"{increase:g} beyond max(64, 1% of base)"
                )
            elif increase > max(64, 0.01 * base_med):
                if fail_bop:
                    failures.append(
                        f"{detail} B/op increase {increase:g} beyond "
                        f"claim threshold max(64, 1% of base)"
                    )
                else:
                    warnings.append(detail)
    if not any(row[2] == "allocs/op" for row in rows):
        failures.append(
            "no comparable allocs/op rows on both sides "
            "(zero-row run is a broken measurement, not a PASS)")
    return failures, warnings, rows, missing


def cv_pct(values):
    """Coefficient of variation of values, in percent (0 for <2 samples)."""
    if len(values) < 2:
        return 0.0
    mean = statistics.fmean(values)
    if mean == 0:
        return 0.0
    return statistics.pstdev(values) / mean * 100.0


def verdicts(base_text, pr_text):
    """Return per-benchmark verdict dicts with ns/op CV and label.

    The ns/op delta percent is None when suppressed (CV above the limit
    on either side); allocs/op medians are always reported.
    """
    base = parse_bench(base_text)
    pr = parse_bench(pr_text)
    result = []
    for key in sorted(set(base) & set(pr)):
        pkg, name = key
        base_ns = base[key].get("ns/op", [])
        pr_ns = pr[key].get("ns/op", [])
        base_cv = cv_pct(base_ns)
        pr_cv = cv_pct(pr_ns)
        base_alloc = base[key].get("allocs/op", [])
        pr_alloc = pr[key].get("allocs/op", [])
        base_alloc_med = statistics.median(base_alloc) if base_alloc else None
        pr_alloc_med = statistics.median(pr_alloc) if pr_alloc else None
        alloc_regressed = (
            base_alloc_med is not None and pr_alloc_med is not None
            and pr_alloc_med - base_alloc_med > 0.5
            and pr_alloc_med - base_alloc_med > 0.01 * base_alloc_med
        )
        noisy = max(base_cv, pr_cv) > CV_LIMIT_PCT
        if alloc_regressed:
            label = VERDICT_ALLOC_REGRESSION
        elif noisy or not base_ns or not pr_ns:
            label = VERDICT_NO_VERDICT
        else:
            label = VERDICT_MEASURED
        ns_delta_pct = None
        if not noisy and base_ns and pr_ns:
            base_med = statistics.median(base_ns)
            if base_med:
                ns_delta_pct = (statistics.median(pr_ns) - base_med) / base_med * 100.0
        result.append({
            "pkg": pkg, "name": name, "label": label,
            "base_cv_pct": base_cv, "pr_cv_pct": pr_cv,
            "ns_delta_pct": ns_delta_pct,
            "base_allocs": base_alloc_med, "pr_allocs": pr_alloc_med,
            "n": (len(base_ns), len(pr_ns)),
        })
    return result


def verdict_table(rows):
    """Render verdict dicts as a Markdown table for summary.md."""
    lines = [
        "| Benchmark | Verdict | ns/op delta | CV base/PR | allocs/op base -> PR | n |",
        "|---|---|---|---|---|---|",
    ]
    for row in rows:
        if row["ns_delta_pct"] is None:
            delta = "~ suppressed"
        else:
            delta = f"{row['ns_delta_pct']:+.1f}%"
        if row["base_allocs"] is None or row["pr_allocs"] is None:
            allocs = "n/a"
        else:
            allocs = f"{row['base_allocs']:g} -> {row['pr_allocs']:g}"
        lines.append(
            f"| `{row['name']}` | {row['label']} | {delta} | "
            f"{row['base_cv_pct']:.1f}% / {row['pr_cv_pct']:.1f}% | {allocs} | "
            f"{row['n'][0]}/{row['n'][1]} |"
        )
    return "\n".join(lines)


def aa_ns_verdict(rows):
    """A/A ns/op verdict line; NO DATA when nothing was measured.

    A suppressed delta is not a measured flat control, so the
    all-suppressed case never prints a numeric worst delta.
    """
    measured = [r for r in rows if r["ns_delta_pct"] is not None]
    suppressed = [r for r in rows if r["ns_delta_pct"] is None]
    missing_ns = [r for r in suppressed if 0 in r["n"]]
    missing_ids = {id(r) for r in missing_ns}
    cv_suppressed = [
        r for r in suppressed
        if id(r) not in missing_ids
        and max(r["base_cv_pct"], r["pr_cv_pct"]) > CV_LIMIT_PCT
    ]
    other = len(suppressed) - len(missing_ns) - len(cv_suppressed)
    counts = (f"suppressed: {len(cv_suppressed)} CV, "
              f"{len(missing_ns)} missing ns/op, {other} other")
    if not measured:
        return (f"A/A ns verdict: NO DATA (0/{len(rows)} benches "
                f"measured; {counts}); ns/op flatness NOT established")
    worst = max(abs(r["ns_delta_pct"]) for r in measured)
    max_cv = max(max(r["base_cv_pct"], r["pr_cv_pct"]) for r in measured)
    return (f"A/A ns verdict: {len(measured)}/{len(rows)} benches "
            f"measured, worst |median delta| {worst:.1f}%, max CV "
            f"{max_cv:.1f}% (limit {CV_LIMIT_PCT:g}%); {counts}; "
            f"ns/op report-only, never gated")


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
    parser.add_argument(
        "--mode", choices=("ab", "aa"), default="ab",
        help="aa: head vs itself; allocs/op and B/op movement fails",
    )
    parser.add_argument(
        "--fail-bop", action="store_true",
        help="fail (not warn) on B/op increase beyond max(64 B, 1%%)",
    )
    parser.add_argument(
        "--require-any-selection", action="append", default=[],
        metavar="PKG|REGEX",
        help="core selection; each regex must match a bench on at "
             "least one side or the run is zero-row (repeatable)",
    )
    parser.add_argument(
        "--require-selection", action="append", default=[],
        metavar="PKG|REGEX",
        help="requested extra bench selection; each regex must match "
             "a bench that ran on both sides (repeatable)",
    )
    args = parser.parse_args()
    env_allow = os.environ.get("BENCH_GATE_ALLOW_MISSING", "")
    allow_missing = args.allow_missing + [p for p in env_allow.split(",") if p]

    with open(args.base, encoding="utf-8", errors="replace") as f:
        base_text = f.read()
    with open(args.pr, encoding="utf-8", errors="replace") as f:
        pr_text = f.read()

    failures, warnings, rows, _ = compare(
        base_text, pr_text, min_samples=args.min_samples,
        allow_missing=allow_missing, mode=args.mode,
        fail_bop=args.fail_bop,
        require_selection=args.require_selection,
        require_any_selection=args.require_any_selection,
    )
    if not rows:
        print("bench-gate: no comparable benchmarks found "
              "(zero rows; never a PASS)", file=sys.stderr)
        for failure in failures:
            print(f"FAIL: {failure}", file=sys.stderr)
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
    print()
    print(f"Verdicts (ns/op delta suppressed when CV > {CV_LIMIT_PCT:g}% "
          "on either side; ns/op never fails the gate):")
    print()
    verdict_rows = verdicts(base_text, pr_text)
    print(verdict_table(verdict_rows))
    for line in selection_report(base_text, pr_text,
                                 args.require_selection):
        print(line)
    if args.mode == "aa":
        # Printed on the failure path too: a failing A/A still owes
        # its ns verdict, and NO DATA must not read as flat.
        print(aa_ns_verdict(verdict_rows))
    if failures:
        for failure in failures:
            print(f"FAIL: {failure}", file=sys.stderr)
        return 1
    if args.mode == "aa":
        print("A/A verdict: allocs/op and B/op within tolerance "
              "(allocs max(0.02, 3xMAD), B/op max(64 B, 1% of base))")
    else:
        bop = "gated" if args.fail_bop else "warn-only"
        print(f"bench-gate: PASS (allocs/op gate, B/op {bop})")
    return 0


if __name__ == "__main__":
    sys.exit(main())
