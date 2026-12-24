#!/usr/bin/env python3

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

"""Fail on a statistically significant sec/op regression in benchstat CSV.

Reads `benchstat -format=csv old.txt new.txt` on stdin. A benchmark fails
the gate when benchstat reports p < ALPHA (its own significance test, not
the "~" noise marker) and the median regressed by at least
MIN_REGRESSION_PCT. Rows with fewer than MIN_SAMPLES samples on either
side are skipped: the first -count=10 night compares against a
single-sample baseline, where a p-value means nothing -- but that seed
night is loud, not silent: if rows were compared yet none had
MIN_SAMPLES per side, main() prints a ::warning:: that the gate was
inactive and still exits 0, so seeding history cannot fail the nightly
and cannot be mistaken for a gated pass. Only sec/op sections are
gated: throughput units (B/s, msg/s, ...) are larger-is-better, so any
unit header switches the section. Malformed sec/op rows (unparsable or
non-finite pct/p) do not count as compared. If no sec/op row was
compared at all (empty, garbage, or disjoint benchmark sets) the gate
exits 2 instead of passing silently. Coverage floor: every named
sec/op row is "seen" (disjoint, malformed and thin rows included;
geomean and non-sec/op sections excluded), and a night where fewer
than MIN_GATED_FRACTION of seen rows were actually gated exits 2 --
one clean row must not pass a night where the rest vanished, went
thin, or turned malformed (partial timeout, renamed package,
half-restored history). The seed night is the one exception: gated
== 0 with at least MIN_GATED_FRACTION of seen rows compared (all
thin) still warns INACTIVE and exits 0; gated == 0 with most rows
uncompared is not a seed night and exits 2. A proven regression
still exits 1 even under the floor, with the coverage shortfall
printed as a warning alongside it. Alpha consistency: benchstat
prints "~" (pct hidden) only when p >= its -alpha, so a gated "~"
row with p < ALPHA means benchstat's alpha drifted from ALPHA (or
the CSV is corrupt) and the deciding pct is hidden; such rows are
seen but not compared/gated, and any one of them exits 2 -- the
coverage floor alone would let 1 hidden row pass among many clean
ones. Thin "~" rows stay seed-night rows: the gate is inactive
there either way, and p on a thin side decides nothing. CSV shape
is pinned, not guessed: a unit header is exactly
",<unit>,CI,<unit>,CI,vs base,P" (real benchstat output), so a
data row that merely contains "vs base" cannot switch the section
off and hide later rows; if a future benchstat changes the header
the gate compares nothing and exits 2 loudly instead of passing.
An empty-name sec/op row carrying a vs-base value is corrupt
(benchstat always names rows; the empty-name config row carries
none) and exits 2 like an inconsistent "~" row. Exact-duplicate
sec/op rows count once toward seen/compared/gated, so repeating
one clean row cannot inflate coverage over a partial night; a
duplicate regression is still reported per occurrence. Near-
duplicates (same name, different values) still count per row:
the same name in different package tables is legitimately
distinct and the CSV carries no package column.
"""

import csv
import io
import math
import re
import sys

ALPHA = 0.05
MIN_REGRESSION_PCT = 5.0
MIN_SAMPLES = 5
# A normal night gates ~every seen row (both sides -count=10; only
# genuinely new/removed benchmarks are disjoint/thin). 0.8 leaves
# room for that churn while failing a night that lost >1/5 of its
# benchmarks. Maintainer-tunable; burn-in data may move it.
MIN_GATED_FRACTION = 0.8

P_RE = re.compile(r"p=(\d+(?:\.\d+)?)\s+n=(\d+)(?:\+(\d+))?")


def analyze_coverage(csv_text):
    """Return (failures, compared, gated, seen); see analyze_full."""
    failures, compared, gated, seen, _, _ = analyze_full(csv_text)
    return failures, compared, gated, seen


def analyze_full(csv_text):
    """Return (failures, compared, gated, seen, inconsistent, corrupt).

    seen: sec/op rows, however broken (disjoint one-sided,
    malformed, thin and empty-name data rows all count; geomean
    and non-sec/op rows do not; exact duplicates count once).
    compared: parseable named sec/op rows. gated: of those, rows
    with at least MIN_SAMPLES per side, i.e. rows the gate
    actually judged (consistent "~" noise rows with enough
    samples are gated; thin rows are not). inconsistent:
    (name, p) gated "~" rows with p < ALPHA -- pct hidden by an
    alpha that is not ALPHA, so the row cannot be judged; seen
    only, never compared/gated. corrupt: count of empty-name
    sec/op rows carrying a vs-base value; seen only, exits 2.
    """
    failures = []
    inconsistent = []
    corrupt = 0
    compared = 0
    gated = 0
    seen = 0
    counted_rows = set()
    in_sec_op = False
    for row in csv.reader(io.StringIO(csv_text)):
        # Every unit header switches section, not only */op units:
        # B/s, msg/s etc. follow sec/op and are larger-is-better.
        # Exact header shape only: a data row containing "vs base"
        # (e.g. named "vs base") must not switch the section off.
        cells = [c.strip() for c in row]
        if (len(cells) >= 7 and cells[0] == "" and cells[1]
                and cells[2] == "CI" and cells[3] == cells[1]
                and cells[4] == "CI" and cells[5] == "vs base"
                and cells[6] == "P"):
            in_sec_op = cells[1] == "sec/op"
            continue
        if not in_sec_op or not row or row[0] == "geomean":
            continue
        if row[0] == "":
            # Config rows (",old.txt,,new.txt,,,") carry no vs-base
            # value; an empty-name row that does is corrupt data.
            if len(row) >= 6 and (cells[5] == "~"
                                  or cells[5].endswith("%")):
                if tuple(row) not in counted_rows:
                    counted_rows.add(tuple(row))
                    seen += 1
                    corrupt += 1
            continue
        duplicate = tuple(row) in counted_rows
        counted_rows.add(tuple(row))
        if not duplicate:
            seen += 1
        if len(row) < 7:
            continue
        name, vs_base, p_cell = row[0], row[5].strip(), row[6].strip()
        if vs_base != "~" and not vs_base.endswith("%"):
            continue
        match = P_RE.search(p_cell)
        if not match:
            continue
        p_value = float(match.group(1))
        samples = int(match.group(2))
        if match.group(3) is not None:
            samples = min(samples, int(match.group(3)))
        if not 0.0 <= p_value <= 1.0:
            continue
        pct = None
        if vs_base != "~":
            try:
                pct = float(vs_base.rstrip("%"))
            except ValueError:
                continue
            if not math.isfinite(pct):
                continue
        if vs_base == "~" and samples >= MIN_SAMPLES and p_value < ALPHA:
            if not duplicate:
                inconsistent.append((name, p_value))
            continue
        if not duplicate:
            compared += 1
        if samples < MIN_SAMPLES:
            continue
        if not duplicate:
            gated += 1
        if pct is not None and p_value < ALPHA and pct >= MIN_REGRESSION_PCT:
            failures.append((name, pct, p_value))
    return failures, compared, gated, seen, inconsistent, corrupt


def analyze_detail(csv_text):
    """Return (failures, compared, gated); see analyze_coverage."""
    failures, compared, gated, _ = analyze_coverage(csv_text)
    return failures, compared, gated


def analyze(csv_text):
    """Return (failures, compared): sec/op rows failing, sec/op rows compared."""
    failures, compared, _ = analyze_detail(csv_text)
    return failures, compared


def find_regressions(csv_text):
    return analyze(csv_text)[0]


def main():
    failures, compared, gated, seen, inconsistent, corrupt = analyze_full(
        sys.stdin.read())
    # Coverage floor. Seed night (gated == 0) is judged on compared:
    # all-thin is a seed, mostly-uncompared is a broken night. Any
    # gated night is judged on gated.
    judged = compared if gated == 0 else gated
    under_floor = seen > 0 and judged / seen < MIN_GATED_FRACTION
    # Same benchmark name in two package tables prints twice; number
    # repeats so triage can tell the rows apart (CSV carries no pkg).
    occurrences = {}
    for name, pct, p_value in failures:
        occurrences[name] = occurrences.get(name, 0) + 1
        label = (name if occurrences[name] == 1
                 else f"{name} (occurrence {occurrences[name]})")
        print(f"::error::{label} regressed {pct:+.2f}% (p={p_value:.3f}, "
              f"gate: >={MIN_REGRESSION_PCT:g}% at p<{ALPHA})")
    if failures:
        print(f"benchstat gate: {len(failures)} significant regression(s)")
        if inconsistent:
            print(f"::warning::benchstat gate: {len(inconsistent)} "
                  "inconsistent '~' row(s) with p<"
                  f"{ALPHA} (benchstat -alpha drift?); pct hidden, "
                  "rows unjudged: "
                  + ", ".join(f"{n} p={p:.3f}" for n, p in inconsistent))
        if corrupt:
            print(f"::warning::benchstat gate: {corrupt} empty-name "
                  "sec/op data row(s) (corrupt CSV); rows unjudged")
        if under_floor:
            print(f"::warning::benchstat gate coverage below floor: "
                  f"{gated}/{seen} sec/op rows gated "
                  f"(<{MIN_GATED_FRACTION:.0%}); the rest were disjoint, "
                  "thin, or malformed")
        return 1
    if inconsistent:
        print(f"::error::benchstat gate: {len(inconsistent)} "
              "inconsistent '~' row(s) with p<"
              f"{ALPHA} (benchstat -alpha must equal gate ALPHA; "
              "pct hidden, cannot judge): "
              + ", ".join(f"{n} p={p:.3f}" for n, p in inconsistent)
              + "; refusing to pass silently")
        return 2
    if corrupt:
        print(f"::error::benchstat gate: {corrupt} empty-name "
              "sec/op data row(s) carrying a vs-base value (corrupt "
              "CSV; benchstat always names rows); refusing to pass "
              "silently")
        return 2
    if compared == 0:
        print("::error::benchstat gate: no sec/op rows compared "
              "(empty, unparsable, or disjoint benchmark sets); "
              "refusing to pass silently")
        return 2
    if under_floor:
        print(f"::error::benchstat gate coverage below floor: "
              f"{gated}/{seen} sec/op rows gated "
              f"({compared} compared, floor {MIN_GATED_FRACTION:.0%} of "
              "seen); refusing to pass a partial night silently")
        return 2
    if gated == 0:
        print(f"::warning::benchstat gate INACTIVE: {compared} sec/op "
              f"row(s) compared but none with n>={MIN_SAMPLES} per side "
              "(thin/seed baseline); this is not a gated pass")
        return 0
    print("benchstat gate: no significant regression "
          f"(>={MIN_REGRESSION_PCT:g}% at p<{ALPHA}, n>={MIN_SAMPLES}, "
          f"{gated}/{compared} rows gated, {gated}/{seen} seen)")
    return 0


if __name__ == "__main__":
    sys.exit(main())
