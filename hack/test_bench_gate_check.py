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

from bench_gate_check import compare, cv_pct, verdict_table, verdicts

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

    def test_required_selection_matching_nothing_fails(self):
        # Anchored ^Benchmark$ selects no benchmark; a requested
        # selection that ran zero benches must not pass on core rows.
        failures, _, _, _ = compare(
            BASE, BASE,
            require_selection=["pkg/kvcache/kvblock|Benchmark"])
        self.assertEqual(len(failures), 1)
        self.assertIn("matched no bench", failures[0])

    def test_required_selection_benchmark_star_matches(self):
        failures, _, _, _ = compare(
            BASE, BASE,
            require_selection=["pkg/kvcache/kvblock|Benchmark.*"])
        self.assertEqual(failures, [])

    def test_required_selection_new_bench_pr_only_matches(self):
        pr = BASE + bench("BenchmarkNew", 5).split("\n", 1)[1]
        failures, _, _, _ = compare(
            BASE, pr, allow_missing=["pkg/kvcache/kvblock"],
            require_selection=["pkg/kvcache/kvblock|BenchmarkNew"])
        self.assertEqual(failures, [])

    def test_required_selection_wrong_package_fails(self):
        failures, _, _, _ = compare(
            BASE, BASE,
            require_selection=["pkg/other|Benchmark.*"])
        self.assertEqual(len(failures), 1)
        self.assertIn("matched no bench", failures[0])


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


if __name__ == "__main__":
    unittest.main()
