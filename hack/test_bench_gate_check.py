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

"""Tests for bench_gate_check.compare."""

import unittest

from bench_gate_check import (
    _split_unbracketed,
    aa_ns_verdict,
    compare,
    cv_pct,
    selection_matches,
    selection_report,
    split_selection_entry,
    verdict_table,
    verdicts,
)

PKG = "pkg: github.com/llm-d/llm-d-router/pkg/kvcache/kvblock"


def bench(name, allocs, bytes_=0, ns=120):
    """One benchmark with len(allocs) samples; allocs may be a scalar."""
    if isinstance(allocs, (int, float)):
        allocs = [allocs] * 10
    lines = [PKG]
    for a in allocs:
        b = bytes_ if not isinstance(bytes_, list) else bytes_[len(lines) - 1]
        lines.append(f"{name}-1  1000000  {ns} ns/op  {b:g} B/op  {a:g} allocs/op")
    return "\n".join(lines) + "\n"


BASE = bench("BenchmarkLookup", 0) + bench("BenchmarkAdd", 1, 64).split("\n", 1)[1]


class TestCompare(unittest.TestCase):
    def test_aa_passes(self):
        failures, warnings, rows, missing = compare(BASE, BASE)
        self.assertEqual(failures, [])
        self.assertEqual(warnings, [])
        self.assertEqual(missing, [])
        self.assertTrue(rows)

    def test_alloc_regression_fails(self):
        pr = bench("BenchmarkLookup", 1, 48) + bench("BenchmarkAdd", 1, 64).split("\n", 1)[1]
        failures, _, _, _ = compare(BASE, pr)
        self.assertEqual(len(failures), 1)
        self.assertIn("BenchmarkLookup", failures[0])

    def test_base_zero_new_alloc_fails(self):
        failures, _, _, _ = compare(bench("BenchmarkLookup", 0), bench("BenchmarkLookup", 1))
        self.assertEqual(len(failures), 1)

    def test_base_zero_stays_zero_passes(self):
        failures, warnings, _, _ = compare(bench("BenchmarkLookup", 0), bench("BenchmarkLookup", 0))
        self.assertEqual(failures, [])
        self.assertEqual(warnings, [])

    def test_sample_floor_fails(self):
        short = bench("BenchmarkLookup", [0] * 7)
        failures, _, _, _ = compare(short, short)
        self.assertEqual(len(failures), 1)
        self.assertIn("insufficient samples", failures[0])

    def test_sample_floor_configurable_for_smoke(self):
        short = bench("BenchmarkLookup", [0] * 3)
        failures, _, _, _ = compare(short, short, min_samples=3)
        self.assertEqual(failures, [])

    def test_one_sided_fails(self):
        pr = BASE + bench("BenchmarkNew", 5).split("\n", 1)[1]
        failures, _, _, missing = compare(BASE, pr)
        self.assertEqual(len(failures), 1)
        self.assertIn("one-sided", failures[0])
        self.assertEqual(missing, [])

    def test_one_sided_allowlisted_warns(self):
        pr = BASE + bench("BenchmarkNew", 5).split("\n", 1)[1]
        failures, warnings, _, missing = compare(
            BASE, pr, allow_missing=[r"BenchmarkNew$"]
        )
        self.assertEqual(failures, [])
        self.assertEqual(len(missing), 1)
        self.assertTrue(any("allowlisted" in w for w in warnings))

    def test_large_bench_small_noise_passes(self):
        failures, _, _, _ = compare(bench("BenchmarkBig", 3802), bench("BenchmarkBig", 3804))
        self.assertEqual(failures, [])

    def test_large_bench_real_increase_fails(self):
        # 3802 -> 3840 is +38, beyond max(0.5, 0, 0.25% of 3802 = 9.5).
        failures, _, _, _ = compare(bench("BenchmarkBig", 3802), bench("BenchmarkBig", 3840))
        self.assertEqual(len(failures), 1)
        self.assertIn("threshold", failures[0])

    def test_high_mad_absorbs_increase(self):
        base = bench("BenchmarkNoisy", [100, 110] * 5)
        pr = bench("BenchmarkNoisy", [108, 118] * 5)
        failures, _, rows, _ = compare(base, pr)
        self.assertEqual(failures, [])
        alloc_row = next(r for r in rows if r[2] == "allocs/op")
        self.assertEqual(alloc_row[7], 5)  # base MAD reported
        self.assertEqual((alloc_row[9], alloc_row[10]), (100, 110))  # min/max

    def test_bytes_only_increase_warns(self):
        failures, warnings, _, _ = compare(
            bench("BenchmarkAdd", 1, 64), bench("BenchmarkAdd", 1, 192)
        )
        self.assertEqual(failures, [])
        self.assertEqual(len(warnings), 1)

    def test_bytes_small_increase_no_warn(self):
        # +64 B exactly is not beyond max(64, 1% of base).
        failures, warnings, _, _ = compare(
            bench("BenchmarkAdd", 1, 64), bench("BenchmarkAdd", 1, 128)
        )
        self.assertEqual(failures, [])
        self.assertEqual(warnings, [])

    def test_bytes_relative_threshold(self):
        failures, warnings, _, _ = compare(
            bench("BenchmarkBig", 1, 10000), bench("BenchmarkBig", 1, 10050)
        )
        self.assertEqual((failures, warnings), ([], []))
        failures, warnings, _, _ = compare(
            bench("BenchmarkBig", 1, 10000), bench("BenchmarkBig", 1, 10200)
        )
        self.assertEqual(failures, [])
        self.assertEqual(len(warnings), 1)

    def test_timing_change_alone_passes(self):
        pr = bench("BenchmarkLookup", 0, ns=999) + bench("BenchmarkAdd", 1, 64, ns=999).split("\n", 1)[1]
        failures, warnings, _, _ = compare(BASE, pr)
        self.assertEqual(failures, [])
        self.assertEqual(warnings, [])


def bench_text(ns_values, allocs=0):
    lines = ["pkg: example.com/p"]
    for ns in ns_values:
        lines.append(f"BenchmarkThing-1  1000  {ns} ns/op  0 B/op  {allocs} allocs/op")
    return "\n".join(lines) + "\n"


class TestVerdicts(unittest.TestCase):
    def test_cv_pct(self):
        self.assertEqual(cv_pct([100.0]), 0.0)
        self.assertAlmostEqual(cv_pct([90.0, 110.0]), 10.0)

    def test_measured_when_cv_within_limit(self):
        rows = verdicts(bench_text([100, 102, 98]), bench_text([90, 91, 89]))
        self.assertEqual(rows[0]["label"], "Measured")
        self.assertAlmostEqual(rows[0]["ns_delta_pct"], -10.0)

    def test_no_verdict_suppresses_delta_when_cv_high(self):
        rows = verdicts(bench_text([100, 200, 50]), bench_text([90, 91, 89]))
        self.assertEqual(rows[0]["label"], "No-verdict (~)")
        self.assertIsNone(rows[0]["ns_delta_pct"])
        self.assertIn("~ suppressed", verdict_table(rows))

    def test_alloc_regression_overrides_noisy_timing(self):
        rows = verdicts(bench_text([100, 200, 50], allocs=0),
                        bench_text([90, 180, 45], allocs=2))
        self.assertEqual(rows[0]["label"], "Alloc-regression")


class TestAaAndClaim(unittest.TestCase):
    def test_aa_flat_passes(self):
        failures, _, rows, _ = compare(BASE, BASE, mode="aa")
        self.assertEqual(failures, [])
        self.assertTrue(rows)

    def test_aa_alloc_delta_fails_both_directions(self):
        for allocs in (0, 2):
            pr = bench("BenchmarkAdd", allocs, 64)
            failures, _, _, _ = compare(
                bench("BenchmarkAdd", 1, 64), pr, mode="aa")
            self.assertTrue(
                any("A/A control moved" in f for f in failures))

    def test_aa_fractional_alloc_jitter_passes(self):
        failures, _, _, _ = compare(
            bench("BenchmarkAdd", 0.01, 64),
            bench("BenchmarkAdd", 0.02, 64), mode="aa")
        self.assertEqual(failures, [])

    def test_aa_bop_move_fails_both_directions(self):
        for bop in (64, 512):
            failures, _, _, _ = compare(
                bench("BenchmarkAdd", 1, 256),
                bench("BenchmarkAdd", 1, bop), mode="aa")
            self.assertTrue(any("B/op delta" in f for f in failures))

    def test_aa_bop_boundary_passes(self):
        # +64 B exactly is not beyond max(64, 1% of base).
        failures, _, _, _ = compare(
            bench("BenchmarkAdd", 1, 64),
            bench("BenchmarkAdd", 1, 128), mode="aa")
        self.assertEqual(failures, [])

    def test_claim_bop_fails_and_boundary_passes(self):
        failures, _, _, _ = compare(
            bench("BenchmarkAdd", 1, 64),
            bench("BenchmarkAdd", 1, 512), fail_bop=True)
        self.assertTrue(any("claim threshold" in f for f in failures))
        failures, warnings, _, _ = compare(
            bench("BenchmarkAdd", 1, 64),
            bench("BenchmarkAdd", 1, 128), fail_bop=True)
        self.assertEqual((failures, warnings), ([], []))

    def test_claim_bop_base_zero(self):
        failures, _, _, _ = compare(
            bench("BenchmarkAdd", 1, 0),
            bench("BenchmarkAdd", 1, 128), fail_bop=True)
        self.assertTrue(failures)

    def test_bad_mode_raises(self):
        with self.assertRaises(ValueError):
            compare(BASE, BASE, mode="banana")

    def test_aa_one_sided_still_fails(self):
        pr = BASE + bench("BenchmarkNew", 5).split("\n", 1)[1]
        failures, _, _, _ = compare(BASE, pr, mode="aa")
        self.assertTrue(any("one-sided" in f for f in failures))


class TestAaNsVerdict(unittest.TestCase):
    def test_all_suppressed_is_no_data_never_flat_zero(self):
        rows = verdicts(bench_text([100, 200, 50] * 4),
                        bench_text([90, 180, 45] * 4))
        line = aa_ns_verdict(rows)
        self.assertIn("NO DATA", line)
        self.assertIn("0/1 benches measured", line)
        self.assertIn("1 CV", line)
        self.assertNotIn("0.0%", line)
        self.assertNotIn("flat;", line)
        self.assertNotIn("worst |median delta|", line)

    def test_measured_reports_worst_delta_and_max_cv(self):
        rows = verdicts(bench_text([100, 102, 98]),
                        bench_text([90, 91, 89]))
        line = aa_ns_verdict(rows)
        self.assertIn("1/1 benches measured", line)
        self.assertIn("worst |median delta| 10.0%", line)
        self.assertIn("max CV", line)

    def test_mixed_measured_and_suppressed_counts_both(self):
        base = bench_text([100, 102, 98])
        pr = bench_text([100, 101, 99])
        noisy = bench_text([100, 200, 50]).replace(
            "BenchmarkThing", "BenchmarkNoisy")
        rows = verdicts(base + noisy.split("\n", 1)[1],
                        pr + noisy.split("\n", 1)[1])
        line = aa_ns_verdict(rows)
        self.assertIn("1/2 benches measured", line)
        self.assertIn("suppressed: 1 CV", line)


KV = "pkg/kvcache/kvblock"


class TestRequireSelection(unittest.TestCase):
    def test_matched_selection_passes(self):
        failures, _, _, _ = compare(
            BASE, BASE, require_selection=[f"{KV}|BenchmarkLookup"])
        self.assertEqual(failures, [])

    def test_unmatched_regex_fails_both_sides(self):
        failures, _, _, _ = compare(
            BASE, BASE, require_selection=[f"{KV}|BenchmarkTypo"])
        self.assertEqual(len(failures), 2)
        self.assertTrue(all("matched no bench" in f for f in failures))

    def test_plain_benchmark_regex_matches_nothing(self):
        # Anchored ^Benchmark$ selects no bench; Benchmark.* does.
        failures, _, _, _ = compare(
            BASE, BASE, require_selection=[f"{KV}|Benchmark"])
        self.assertTrue(failures)
        failures, _, _, _ = compare(
            BASE, BASE, require_selection=[f"{KV}|Benchmark.*"])
        self.assertEqual(failures, [])

    def test_wrong_package_fails(self):
        failures, _, _, _ = compare(
            BASE, BASE,
            require_selection=["pkg/other|BenchmarkLookup"])
        self.assertTrue(failures)

    def test_missing_on_base_side_only_fails(self):
        pr = BASE + bench("BenchmarkNew", 5).split("\n", 1)[1]
        failures, _, _, _ = compare(
            BASE, pr, require_selection=[f"{KV}|BenchmarkNew"],
            allow_missing=[r"BenchmarkNew$"])
        self.assertEqual(len(failures), 1)
        self.assertIn("base side", failures[0])

    def test_different_benches_per_side_fail_despite_allow_missing(self):
        # BenchmarkOld on base and BenchmarkNew on PR both satisfy
        # Benchmark.*, and package-level allow-missing downgrades both
        # one-sided rows to warnings; without a common (pkg, name)
        # key no requested bench was measured on both sides.
        failures, warnings, _, _ = compare(
            bench("BenchmarkOld", 0), bench("BenchmarkNew", 0),
            require_selection=[f"{KV}|Benchmark.*"],
            allow_missing=[KV])
        self.assertEqual(len(failures), 2)
        self.assertIn("no common bench", failures[0])
        self.assertIn("zero-row", failures[1])
        self.assertIn("BenchmarkOld", failures[0])
        self.assertIn("BenchmarkNew", failures[0])
        self.assertTrue(any("allowlisted" in w for w in warnings))

    def test_same_name_different_package_is_not_common(self):
        def in_pkg(pkg):
            return bench("BenchmarkLookup", 0).replace(
                "pkg/kvcache/kvblock", pkg)
        failures, _, _, _ = compare(
            in_pkg("pkg/a/kvblock"), in_pkg("pkg/b/kvblock"),
            require_selection=["kvblock|BenchmarkLookup"],
            allow_missing=["kvblock"])
        self.assertTrue(any("no common bench" in f for f in failures))

    def test_partial_overlap_with_allow_missing_passes(self):
        # A common bench plus one-sided extras (new/removed bench in
        # a changed package) still passes via allow-missing.
        base = bench("BenchmarkCommon", 0) + \
            bench("BenchmarkOld", 0).split("\n", 1)[1]
        pr = bench("BenchmarkCommon", 0) + \
            bench("BenchmarkNew", 0).split("\n", 1)[1]
        failures, _, _, _ = compare(
            base, pr, require_selection=[f"{KV}|Benchmark.*"],
            allow_missing=[KV])
        self.assertEqual(failures, [])

    def test_cap_dropped_entry_fails(self):
        # Four requested, the fourth never ran (selection cap 3):
        # the checker sees every requested entry and fails on it.
        entries = [f"{KV}|BenchmarkLookup", f"{KV}|BenchmarkAdd",
                   f"{KV}|Benchmark.*", f"{KV}|BenchmarkDropped"]
        failures, _, _, _ = compare(
            BASE, BASE, require_selection=entries)
        self.assertTrue(any("BenchmarkDropped" in f for f in failures))

    def test_multi_regex_entry_each_must_match(self):
        failures, _, _, _ = compare(
            BASE, BASE,
            require_selection=[f"{KV}|BenchmarkLookup|BenchmarkAdd"])
        self.assertEqual(failures, [])
        failures, _, _, _ = compare(
            BASE, BASE,
            require_selection=[f"{KV}|BenchmarkLookup|BenchmarkNope"])
        self.assertTrue(failures)

    def test_parent_pattern_matches_sub_benchmarks(self):
        text = bench("BenchmarkLookup/keys=3750", 0)
        failures, _, _, _ = compare(
            text, text, require_selection=[f"{KV}|BenchmarkLookup"])
        self.assertEqual(failures, [])

    def test_bad_regex_and_empty_entry_fail(self):
        failures, _, _, _ = compare(
            BASE, BASE, require_selection=[f"{KV}|Benchmark["])
        self.assertTrue(any("bad regex" in f for f in failures))
        failures, _, _, _ = compare(
            BASE, BASE, require_selection=[KV])
        self.assertTrue(any("no regex" in f for f in failures))

    def test_pipe_alternation_regex_is_one_regex(self):
        # Benchmark(Lookup|Add): the pipe is regex alternation,
        # not an entry separator; both benches must match.
        _pkg, regexes = split_selection_entry(
            f"{KV}|Benchmark(Lookup|Add)|BenchmarkLookup")
        self.assertEqual(regexes,
                         ["Benchmark(Lookup|Add)", "BenchmarkLookup"])
        failures, _, _, _ = compare(
            BASE, BASE,
            require_selection=[f"{KV}|Benchmark(Lookup|Add)"])
        self.assertEqual(failures, [])
        # Escaped pipe and class pipe also stay inside the regex.
        self.assertEqual(
            split_selection_entry(rf"{KV}|BenchmarkFoo\|Bar")[1],
            [r"BenchmarkFoo\|Bar"])
        self.assertEqual(
            split_selection_entry(f"{KV}|BenchmarkFoo/[a|b]")[1],
            ["BenchmarkFoo/[a|b]"])

    def test_char_class_slash_matches(self):
        text = bench("BenchmarkFoo/a", 0) + \
            bench("BenchmarkFoo/c", 0).split("\n", 1)[1]
        failures, _, _, _ = compare(
            text, text,
            require_selection=[f"{KV}|BenchmarkFoo/[ab/c]"])
        self.assertEqual(failures, [])
        only_c = bench("BenchmarkFoo/c", 0)
        failures, _, _, _ = compare(
            only_c, only_c,
            require_selection=[f"{KV}|BenchmarkFoo/[ab]"])
        self.assertTrue(failures)

    def test_negated_and_literal_bracket_class_slash(self):
        text = bench("BenchmarkFoo/x", 0)
        failures, _, _, _ = compare(
            text, text,
            require_selection=[f"{KV}|BenchmarkFoo/[^/]"])
        self.assertEqual(failures, [])
        selection_matches(f"{KV}|BenchmarkFoo/[]/]", {})

    def test_escaped_and_quoted_slash_not_split(self):
        selection_matches(rf"{KV}|BenchmarkFoo\/bar", {})
        selection_matches(rf"{KV}|\QBenchmarkFoo/bar\E", {})
        self.assertEqual(_split_unbracketed("BenchmarkFoo/[ab/c]/sub"),
                         ["BenchmarkFoo", "[ab/c]", "sub"])
        self.assertEqual(_split_unbracketed("BenchmarkFoo/[[:alpha:]/]"),
                         ["BenchmarkFoo", "[[:alpha:]/]"])

    def test_unterminated_class_still_bad_regex(self):
        failures, _, _, _ = compare(
            BASE, BASE, require_selection=[f"{KV}|BenchmarkFoo/[ab"])
        self.assertTrue(any("bad regex" in f for f in failures))

    def test_zero_row_core_selection_fails(self):
        failures, _, _, _ = compare(
            BASE, BASE,
            require_any_selection=[f"{KV}|BenchmarkRenamedAway"])
        self.assertTrue(any("zero rows" in f for f in failures))
        failures, _, _, _ = compare(
            BASE, BASE,
            require_any_selection=[f"{KV}|BenchmarkLookup"])
        self.assertEqual(failures, [])

    def test_zero_alloc_rows_never_pass(self):
        text = PKG + "\nBenchmarkLookup-1  1000  120 ns/op\n" * 10
        failures, _, _rows, _ = compare(text, text)
        self.assertTrue(any("zero-row" in f for f in failures))

    def test_selection_report_names_matched_benches(self):
        lines = selection_report(
            BASE, BASE, [f"{KV}|Benchmark.*", f"{KV}|BenchmarkTypo"])
        self.assertTrue(any(
            "matched (pr)" in line and "BenchmarkLookup" in line
            and "2 bench(es)" in line for line in lines))
        self.assertTrue(any("NONE" in line for line in lines))


class TestMainVerdictPaths(unittest.TestCase):
    def run_main(self, base, pr, extra_args):
        import contextlib
        import io
        import os
        import sys
        import tempfile
        from unittest import mock

        import bench_gate_check

        with tempfile.TemporaryDirectory() as tmp:
            paths = []
            for name, text in (("base.txt", base), ("pr.txt", pr)):
                path = os.path.join(tmp, name)
                with open(path, "w", encoding="utf-8") as fh:
                    fh.write(text)
                paths.append(path)
            out, err = io.StringIO(), io.StringIO()
            argv = ["bench_gate_check.py", "--min-samples", "3",
                    *extra_args, *paths]
            with mock.patch.object(sys, "argv", argv), \
                    contextlib.redirect_stdout(out), \
                    contextlib.redirect_stderr(err):
                rc = bench_gate_check.main()
            return rc, out.getvalue(), err.getvalue()

    def test_aa_all_suppressed_prints_no_data_and_passes_gate(self):
        text = bench_text([100, 200, 50] * 4)
        rc, out, _ = self.run_main(text, text, ["--mode", "aa"])
        self.assertEqual(rc, 0)
        self.assertIn("A/A ns verdict: NO DATA", out)
        self.assertIn("within tolerance", out)
        self.assertNotIn("worst |median delta| 0.0%", out)

    def test_aa_failure_path_still_prints_ns_verdict(self):
        base = bench("BenchmarkAdd", 1, 64)
        pr = bench("BenchmarkAdd", 3, 64)
        rc, out, err = self.run_main(base, pr, ["--mode", "aa"])
        self.assertEqual(rc, 1)
        self.assertIn("A/A ns verdict:", out)
        self.assertIn("FAIL:", err)

    def test_bad_regex_require_selection_fails_main_without_crash(self):
        rc, out, err = self.run_main(
            BASE, BASE,
            ["--mode", "aa", "--require-selection",
             f"{KV}|Benchmark["])
        self.assertEqual(rc, 1)
        self.assertIn("bad regex", err)
        self.assertIn("-> 0 bench(es): NONE (bad regex:", out)
        self.assertIn("A/A ns verdict:", out)
        self.assertNotIn("Traceback", err)

    def test_bad_first_valid_second_and_regexless_main(self):
        # Bad regex first must not skip the valid second regex, and
        # a regex-less entry must report, not crash.
        rc, out, err = self.run_main(
            BASE, BASE,
            ["--mode", "aa", "--require-selection",
             f"{KV}|Benchmark[|BenchmarkLookup",
             "--require-selection", KV])
        self.assertEqual(rc, 1)
        self.assertIn("bad regex", err)
        self.assertIn("BenchmarkLookup", out)
        self.assertIn("no regex given", out)
        self.assertNotIn("Traceback", err)

    def test_go_quoted_regex_and_bad_regex_no_rows(self):
        failures, _, _, _ = compare(
            BASE, BASE,
            require_selection=[f"{KV}|\\QBenchmarkLookup\\E"])
        self.assertEqual(failures, [])
        failures, _, _, _ = compare(
            BASE, BASE, require_selection=["pkg/absent|Benchmark["])
        self.assertTrue(any("bad regex" in f for f in failures))

    def test_unmatched_require_selection_fails_main(self):
        rc, out, err = self.run_main(
            BASE, BASE,
            ["--require-selection", f"{KV}|BenchmarkTypo"])
        self.assertEqual(rc, 1)
        self.assertIn("matched no bench", err)
        self.assertIn("-> 0 bench(es): NONE", out)


if __name__ == "__main__":
    unittest.main()
