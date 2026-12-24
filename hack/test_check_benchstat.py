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

import contextlib
import io
import pathlib
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

import check_benchstat as gate


# Shape of `benchstat -format=csv old.txt new.txt` (benchstat, x/perf).
CSV = """,old.txt,,new.txt,,,
,sec/op,CI,sec/op,CI,vs base,P
Regressed-8,1.01e-07,1%,1.11e-07,1%,+9.90%,p=0.000 n=10
Noise-8,1.01e-07,9%,1.11e-07,9%,~,p=0.400 n=10
SmallButReal-8,1.01e-07,0%,1.04e-07,0%,+2.97%,p=0.000 n=10
Improved-8,1.11e-07,1%,1.01e-07,1%,-9.01%,p=0.000 n=10
ThinBaseline-8,1.01e-07,,1.20e-07,1%,+18.81%,p=0.010 n=1+10
geomean,1.01e-07,,1.11e-07,,+9.90%,
,B/op,CI,B/op,CI,vs base,P
Regressed-8,64,0%,128,0%,+100.00%,p=0.000 n=10
"""


def repeat_unique(row, count):
    # Real benchstat never repeats a row verbatim in a table, and
    # the gate counts exact duplicates once (coverage inflation);
    # fixtures that need N rows use N distinct benchmark names.
    name, rest = row.split(",", 1)
    stem = name[:-2] if name.endswith("-8") else name
    return "".join(f"{stem}{i}-8,{rest}" for i in range(count))


class CheckBenchstatTests(unittest.TestCase):
    def test_only_significant_sec_op_regressions_fail(self):
        self.assertEqual(
            gate.find_regressions(CSV),
            [("Regressed-8", 9.90, 0.0)],
        )

    def test_throughput_sections_after_sec_op_are_not_gated(self):
        # B/s and msg/s are larger-is-better and follow sec/op in real
        # benchstat output; a significant gain there must not fail.
        csv_text = CSV + """\
,old.txt,,new.txt,,,
,B/s,CI,B/s,CI,vs base,P
Regressed-8,1.0e8,0%,1.2e8,0%,+20.00%,p=0.000 n=10
,old.txt,,new.txt,,,
,msg/s,CI,msg/s,CI,vs base,P
Regressed-8,100,0%,120,0%,+20.00%,p=0.000 n=10
"""
        self.assertEqual(
            gate.find_regressions(csv_text),
            [("Regressed-8", 9.90, 0.0)],
        )

    def test_zero_compared_sec_op_rows_fails_closed(self):
        disjoint = (
            ",old.txt,,new.txt,,,\n"
            ",sec/op,CI,sec/op,CI,vs base,P\n"
            "Foo-8,1.0e-07,0%\n"
            "Bar-8,,,1.1e-07,0%\n"
        )
        for text in ("", "garbage\n", disjoint):
            failures, compared = gate.analyze(text)
            self.assertEqual((failures, compared), ([], 0))
            with mock.patch.object(sys, "stdin", io.StringIO(text)):
                self.assertEqual(gate.main(), 2)

    def test_workflow_pins_benchstat_and_ignores_cpu(self):
        workflow = (
            pathlib.Path(__file__).resolve().parent.parent
            / ".github" / "workflows" / "nightly-go-benchmarks.yaml"
        ).read_text()
        self.assertIn(
            "golang.org/x/perf/cmd/benchstat@"
            "v0.0.0-20261209194708-331cfee220ce",
            workflow,
        )
        self.assertNotIn("cmd/benchstat@latest", workflow)
        # Wiring, not just the pin: dropping any of these silently
        # disables or un-pins the gate while the pin string remains.
        # (Timeouts are deliberately not pinned: 180m/60m is still
        # unjustified, see README cap/kill.)
        for needle in ("-ignore cpu", "-alpha=0.05", "-format=csv",
                       "-count=10", "hashFiles('bench-prev/bench-raw.txt')",
                       "bench-prev-norm.txt", "bench-norm.txt",
                       "check_benchstat.py < benchstat.csv"):
            self.assertIn(needle, workflow)

    def test_gate_boundaries_are_exact(self):
        # Pin ALPHA / floor / MIN_SAMPLES by behaviour: each row sits
        # on one boundary, so drifting any constant turns this red
        # (alpha 0.05->0.001 survived the old fixtures: p was 0/0.400).
        header = ",old.txt,,new.txt,,,\n,sec/op,CI,sec/op,CI,vs base,P\n"
        def row(pct, p_value, n):
            return (f"B-8,1.0e-07,1%,1.1e-07,1%,{pct},"
                    f"p={p_value} n={n}\n")
        cases = [
            (row("+5.00%", "0.049", "5+5"), 1),   # floor+p+n all at edge: FAIL
            (row("+4.99%", "0.000", "10"), 0),    # under floor
            (row("+50.00%", "0.050", "10"), 0),   # p == alpha: strict <
            (row("+50.00%", "0.049", "10"), 1),
            (row("+50.00%", "0.000", "4+10"), 0),  # thin side
            (row("+50.00%", "0.000", "5+10"), 1),  # n == MIN_SAMPLES
        ]
        for text, expected in cases:
            failures, compared, gated = gate.analyze_detail(header + text)
            self.assertEqual(compared, 1, text)
            self.assertEqual(len(failures), expected, text)
            self.assertEqual(gated, 0 if "4+10" in text else 1, text)

    def test_all_thin_is_loud_inactive_not_silent_pass(self):
        # Seed night (prev n=1): exit 0 so history can seed, but the
        # warning must say the gate never judged anything.
        header = ",old.txt,,new.txt,,,\n,sec/op,CI,sec/op,CI,vs base,P\n"
        text = header + "B-8,1.0e-07,,3.5e-07,1%,+250.00%,p=0.000 n=1+10\n"
        out = io.StringIO()
        with mock.patch.object(sys, "stdin", io.StringIO(text)), \
                contextlib.redirect_stdout(out):
            self.assertEqual(gate.main(), 0)
        self.assertIn("::warning::benchstat gate INACTIVE", out.getvalue())
        self.assertNotIn("no significant regression", out.getvalue())

    def test_malformed_rows_fail_closed_not_crash_or_pass(self):
        header = ",old.txt,,new.txt,,,\n,sec/op,CI,sec/op,CI,vs base,P\n"
        for row in ("B-8,1,1%,2,1%,abc%,p=0.000 n=10\n",
                    "B-8,1,1%,2,1%,nan%,p=0.000 n=10\n",
                    "B-8,1,1%,2,1%,+Inf%,p=0.000 n=10\n",
                    "B-8,1,1%,2,1%,+50.00%,p=1.2.3 n=10\n",
                    "B-8,1,1%,2,1%,+50.00%,p=1.500 n=10\n"):
            self.assertEqual(gate.analyze(header + row), ([], 0), row)

    def test_duplicate_names_are_numbered_in_output(self):
        header = ",old.txt,,new.txt,,,\n,sec/op,CI,sec/op,CI,vs base,P\n"
        row = "Foo-8,1.0e-07,1%,1.5e-07,1%,+50.00%,p=0.000 n=10\n"
        out = io.StringIO()
        with mock.patch.object(sys, "stdin", io.StringIO(header + row + row)), \
                contextlib.redirect_stdout(out):
            self.assertEqual(gate.main(), 1)
        self.assertIn("Foo-8 regressed", out.getvalue())
        self.assertIn("Foo-8 (occurrence 2) regressed", out.getvalue())

    def test_mutation_survivors_are_pinned(self):
        # Deep-R2 mutation round: each row kills a mutant that survived
        # the earlier fixtures (score 38/50 before this test).
        header = ",old.txt,,new.txt,,,\n,sec/op,CI,sec/op,CI,vs base,P\n"
        def row(name, vs, p_cell):
            return f"{name},1.0e-07,1%,1.5e-07,1%,{vs},{p_cell}\n"
        # Consistent "~" (p>=alpha) counts as compared+gated, passes.
        # Inconsistent "~" (p<alpha) is pinned by the alpha-drift test.
        self.assertEqual(
            gate.analyze_detail(header + row("B-8", "~", "p=0.400 n=10")),
            ([], 1, 1))
        # The second n is a side too: 10+4 is thin, 10+5 gates.
        self.assertEqual(
            gate.analyze_detail(
                header + row("B-8", "+50.00%", "p=0.000 n=10+4")),
            ([], 1, 0))
        failures, compared, gated = gate.analyze_detail(
            header + row("B-8", "+50.00%", "p=0.000 n=10+5"))
        self.assertEqual((len(failures), compared, gated), (1, 1, 1))
        # p=1.000 is a valid p-value: compared+gated, passes.
        self.assertEqual(
            gate.analyze_detail(
                header + row("B-8", "+50.00%", "p=1.000 n=10")),
            ([], 1, 1))
        # Truncated, geomean and empty-name rows are not compared,
        # even when they carry a p-cell; nor is a pre-header row.
        for text in (header + "B-8,1,1%,2,1%,+50.00%\n",
                     header + row("geomean", "+50.00%", "p=0.000 n=10"),
                     header + row("", "+50.00%", "p=0.000 n=10"),
                     row("B-8", "+50.00%", "p=0.000 n=10")):
            self.assertEqual(gate.analyze(text), ([], 0), text)
        # Output shape: gated/compared in the pass line, pct/p in errors.
        # 4 gated + 1 thin sits exactly on the coverage floor (below).
        mixed = (header + row("Thin-8", "+50.00%", "p=0.000 n=1+10")
                 + repeat_unique(row("Ok-8", "+1.00%", "p=0.000 n=10"), 4))
        out = io.StringIO()
        with mock.patch.object(sys, "stdin", io.StringIO(mixed)), \
                contextlib.redirect_stdout(out):
            self.assertEqual(gate.main(), 0)
        self.assertIn("4/5 rows gated", out.getvalue())
        out = io.StringIO()
        bad = header + row("Foo-8", "+50.00%", "p=0.000 n=10")
        with mock.patch.object(sys, "stdin", io.StringIO(bad)), \
                contextlib.redirect_stdout(out):
            self.assertEqual(gate.main(), 1)
        self.assertIn("Foo-8 regressed +50.00% (p=0.000", out.getvalue())

    def test_alpha_drift_tilde_row_fails_closed(self):
        # Benchstat prints "~" (pct hidden) only when p >= its
        # -alpha. A gated "~" row with p < ALPHA means alpha drifted
        # and the deciding pct is hidden: exit 2, even diluted
        # 1-in-100 (coverage floor alone would pass it). p == ALPHA
        # is consistent (printed p rounds); thin "~" stays seed.
        header = ",old.txt,,new.txt,,,\n,sec/op,CI,sec/op,CI,vs base,P\n"
        ok = "Ok-8,1.0e-07,1%,1.01e-07,1%,+1.00%,p=0.000 n=10\n"
        hidden = "Hidden-8,1.0e-07,1%,2.0e-07,1%,~,p=0.001 n=10\n"

        def run(text):
            out = io.StringIO()
            with mock.patch.object(sys, "stdin", io.StringIO(text)), \
                    contextlib.redirect_stdout(out):
                return gate.main(), out.getvalue()

        self.assertEqual(gate.analyze_coverage(header + hidden),
                         ([], 0, 0, 1))
        for text in (header + hidden, header + repeat_unique(ok, 99) + hidden):
            rc, out = run(text)
            self.assertEqual(rc, 2, out)
            self.assertIn("inconsistent '~'", out)
            self.assertIn("Hidden-8 p=0.001", out)
        rc, out = run(header + "B-8,1,1%,1,1%,~,p=0.050 n=10\n")
        self.assertEqual(rc, 0, out)
        rc, out = run(header + "B-8,1,,2,1%,~,p=0.000 n=1+10\n")
        self.assertEqual(rc, 0, out)
        self.assertIn("gate INACTIVE", out)
        # Proven regression keeps exit 1; inconsistency warned along.
        rc, out = run(header + hidden
                      + "Reg-8,1,1%,2,1%,+50.00%,p=0.000 n=10\n")
        self.assertEqual(rc, 1, out)
        self.assertIn("::warning::benchstat gate: 1 inconsistent", out)

    def test_coverage_floor_partial_night_fails_closed(self):
        # One clean gated row must not pass a night where the rest
        # vanished (disjoint), went thin, or turned malformed: that
        # is the all-thin silent pass one step removed. Eight
        # fixtures pin the floor, its boundary, the seed exception,
        # and regression precedence.
        header = ",old.txt,,new.txt,,,\n,sec/op,CI,sec/op,CI,vs base,P\n"
        ok = "Ok-8,1.0e-07,1%,1.01e-07,1%,+1.00%,p=0.000 n=10\n"
        thin = "Thin-8,1.0e-07,,1.5e-07,1%,+50.00%,p=0.000 n=1+10\n"
        bad = "Bad-8,1,1%,2,1%,nan%,p=0.000 n=10\n"
        disjoint = (repeat_unique("Gone-8,1.0e-07,1%,,,\n", 50)
                    + repeat_unique("New-8,,,1.0e-07,1%,,\n", 49))

        def run(text):
            out = io.StringIO()
            with mock.patch.object(sys, "stdin", io.StringIO(text)), \
                    contextlib.redirect_stdout(out):
                return gate.main(), out.getvalue()

        # 1-3: 1 gated + 99 disjoint / thin / malformed => exit 2.
        for body, seen in ((disjoint, 100), (repeat_unique(thin, 99), 100), (repeat_unique(bad, 99), 100)):
            text = header + ok + body
            self.assertEqual(gate.analyze_coverage(text)[3], seen)
            rc, out = run(text)
            self.assertEqual(rc, 2, out)
            self.assertIn("coverage below floor", out)
            self.assertIn(f"1/{seen} sec/op rows gated", out)
        # 4: exactly on the floor (4/5 gated) passes, no warning;
        # geomean and B/op rows do not dilute coverage. (Empty-name
        # data rows are corrupt and exit 2: pinned separately.)
        text = (header + repeat_unique(ok, 4) + thin
                + "geomean,1.0e-07,,1.01e-07,,+1.00%,\n" * 99
                + ",old.txt,,new.txt,,,\n,B/op,CI,B/op,CI,vs base,P\n"
                + repeat_unique("Ok-8,64,0%,128,0%,+100.00%,p=0.000 n=10\n", 99))
        self.assertEqual(gate.analyze_coverage(text), ([], 5, 4, 5))
        rc, out = run(text)
        self.assertEqual(rc, 0, out)
        self.assertNotIn("coverage below floor", out)
        # 5: just under the floor (3/4 gated) fails closed.
        rc, out = run(header + repeat_unique(ok, 3) + thin)
        self.assertEqual(rc, 2, out)
        self.assertIn("3/4 sec/op rows gated", out)
        # 6: seed night (all thin, all compared) still warns, exit 0.
        rc, out = run(header + repeat_unique(thin, 5))
        self.assertEqual(rc, 0, out)
        self.assertIn("::warning::benchstat gate INACTIVE", out)
        # 7: gated == 0 but mostly malformed is not a seed night.
        rc, out = run(header + thin + repeat_unique(bad, 99))
        self.assertEqual(rc, 2, out)
        self.assertIn("coverage below floor", out)
        self.assertNotIn("INACTIVE", out)
        # 8: a proven regression under the floor still exits 1,
        # with the coverage shortfall warned alongside it.
        regressed = "Foo-8,1.0e-07,1%,1.5e-07,1%,+50.00%,p=0.000 n=10\n"
        rc, out = run(header + regressed + repeat_unique(thin, 99))
        self.assertEqual(rc, 1, out)
        self.assertIn("Foo-8 regressed +50.00%", out)
        self.assertIn("::warning::benchstat gate coverage below floor", out)

    def test_csv_shape_corruption_fails_closed(self):
        # Wave6: D1/D2/E7 contract shapes closed in-gate. Exact
        # header shape only, empty-name data rows corrupt, exact
        # duplicates count once toward coverage.
        header = ",old.txt,,new.txt,,,\n,sec/op,CI,sec/op,CI,vs base,P\n"
        ok = "Ok-8,1.0e-07,1%,1.01e-07,1%,+1.00%,p=0.000 n=10\n"
        reg = "Reg-8,1.0e-07,1%,2.0e-07,1%,+100.00%,p=0.000 n=10\n"

        def run(text):
            out = io.StringIO()
            with mock.patch.object(sys, "stdin", io.StringIO(text)), \
                    contextlib.redirect_stdout(out):
                return gate.main(), out.getvalue()

        # E7: a data row named "vs base" is a row, not a header;
        # the regression after it still gates.
        rc, out = run(header + ok
                      + "vs base,1.0e-07,1%,1.01e-07,1%,+1.00%,p=0.000 n=10\n"
                      + reg)
        self.assertEqual(rc, 1, out)
        self.assertIn("Reg-8 regressed", out)
        # A near-header (wrong CI cells) does not switch section:
        # zero compared, exit 2 loud rather than silent pass.
        rc, out = run(",sec/op,XX,sec/op,XX,vs base,P\n" + ok)
        self.assertEqual(rc, 2, out)
        # D2: empty-name data rows are corrupt, even diluted and
        # even when the hidden row itself looks clean; the config
        # row (no vs-base value) stays ignored.
        empty = ",1.0e-07,1%,2.0e-07,1%,+100.00%,p=0.000 n=10\n"
        for text in (header + empty,
                     header + repeat_unique(ok, 99) + empty):
            rc, out = run(text)
            self.assertEqual(rc, 2, out)
            self.assertIn("empty-name", out)
        rc, out = run(header + ok + ",old.txt,,new.txt,,,\n"
                      + ",B/op,CI,B/op,CI,vs base,P\n"
                      + "Ok-8,64,0%,128,0%,+100.00%,p=0.000 n=10\n")
        self.assertEqual(rc, 0, out)
        # D1: exact duplicates count once: 4x one clean row + 1
        # disjoint is 1/2 gated, under the floor, exit 2. A
        # duplicate regression still reports per occurrence.
        rc, out = run(header + ok * 4 + "Gone-8,1.0e-07,1%,,,\n")
        self.assertEqual(rc, 2, out)
        self.assertIn("1/2 sec/op rows gated", out)
        self.assertEqual(gate.analyze_coverage(header + ok * 4),
                         ([], 1, 1, 1))
        rc, out = run(header + reg + reg)
        self.assertEqual(rc, 1, out)
        self.assertIn("Reg-8 (occurrence 2) regressed", out)
        # Proven regression + corrupt row: exit 1, corrupt warned.
        rc, out = run(header + reg + empty)
        self.assertEqual(rc, 1, out)
        self.assertIn("::warning::benchstat gate: 1 empty-name", out)

    @unittest.skipUnless(shutil.which("benchstat"), "benchstat not on PATH")
    def test_cpu_mismatch_still_compares_with_ignore_cpu(self):
        # Runner cpu: strings drift night to night. Without -ignore cpu
        # benchstat splits old/new into separate tables and compares
        # nothing (gate exits 2); with it, a +10% regression still gates.
        def bench_text(cpu, ns_op):
            lines = [
                "goos: linux",
                "goarch: amd64",
                "pkg: example.com/p",
                f"cpu: {cpu}",
            ]
            lines += [
                f"BenchmarkFoo-8\t10000000\t{ns_op + (i % 3) - 1} ns/op"
                for i in range(10)
            ]
            return "\n".join(lines) + "\n"

        with tempfile.TemporaryDirectory() as tmp:
            old = pathlib.Path(tmp, "old.txt")
            new = pathlib.Path(tmp, "new.txt")
            old.write_text(bench_text("Old CPU @ 2.00GHz", 100))
            new.write_text(bench_text("New CPU @ 2.50GHz", 110))
            for extra, expected in (([], ([], 0)), (["-ignore", "cpu"], None)):
                csv_text = subprocess.run(
                    ["benchstat", "-alpha=0.05", *extra, "-format=csv",
                     str(old), str(new)],
                    capture_output=True, text=True, check=True,
                ).stdout
                failures, compared = gate.analyze(csv_text)
                if expected is not None:
                    self.assertEqual((failures, compared), expected)
                else:
                    self.assertEqual(compared, 1)
                    self.assertEqual(len(failures), 1)
                    self.assertEqual(failures[0][0], "Foo-8")
                    self.assertGreaterEqual(failures[0][1], 5.0)


if __name__ == "__main__":
    unittest.main()
