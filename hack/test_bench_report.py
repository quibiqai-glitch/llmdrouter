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

"""Tests for bench_report.render."""

import os
import tempfile
import unittest

from bench_report import delta_pct, fmt_delta, median_rows, render

BASE = """\
pkg: example.com/pkg
BenchmarkLookup-1  1000  100 ns/op  64 B/op  1 allocs/op
BenchmarkLookup-1  1000  120 ns/op  64 B/op  1 allocs/op
BenchmarkLookup-1  1000  110 ns/op  64 B/op  1 allocs/op
"""
PR = BASE.replace("110 ns/op", "121 ns/op")


def write_out(tmp, base=BASE, pr=PR, extra=None):
    with open(os.path.join(tmp, "base.txt"), "w", encoding="utf-8") as f:
        f.write(base)
    with open(os.path.join(tmp, "pr.txt"), "w", encoding="utf-8") as f:
        f.write(pr)
    for name, text in (extra or {}).items():
        with open(os.path.join(tmp, name), "w", encoding="utf-8") as f:
            f.write(text)


class TestBenchReport(unittest.TestCase):
    def test_pass_verdict_and_median_delta(self):
        with tempfile.TemporaryDirectory() as tmp:
            write_out(tmp)
            page = render(tmp, gate_status=0)
        self.assertIn("<strong>PASS</strong>", page)
        self.assertIn("BenchmarkLookup", page)
        # Median ns/op 110 -> 120 is +9.09%.
        self.assertIn("+9.09%", page)
        self.assertNotIn("<script", page)

    def test_fail_verdict_from_gate_status(self):
        with tempfile.TemporaryDirectory() as tmp:
            write_out(tmp, pr=BASE.replace("1 allocs/op", "2 allocs/op"))
            page = render(tmp, gate_status=1)
        self.assertIn("<strong>FAIL</strong>", page)
        self.assertIn("Allocations regressions", page)

    def test_fail_verdict_derived_without_gate_status(self):
        with tempfile.TemporaryDirectory() as tmp:
            write_out(tmp, pr=BASE.replace("1 allocs/op", "2 allocs/op"))
            page = render(tmp)
        self.assertIn("<strong>FAIL</strong>", page)

    def test_no_data_verdict(self):
        with tempfile.TemporaryDirectory() as tmp:
            page = render(tmp, gate_status=2)
        self.assertIn("<strong>NO DATA</strong>", page)

    def test_html_escaping(self):
        evil = BASE.replace("example.com/pkg", "x<script>alert(1)</script>")
        with tempfile.TemporaryDirectory() as tmp:
            write_out(tmp, base=evil, pr=evil,
                      extra={"summary.md": "<img src=x onerror=alert(1)>"})
            page = render(tmp, gate_status=0)
        self.assertNotIn("<script>alert", page)
        self.assertNotIn("<img", page)
        self.assertIn("&lt;script&gt;", page)

    def test_escape_diff_and_profile_links(self):
        with tempfile.TemporaryDirectory() as tmp:
            write_out(tmp, extra={
                "base_escape.txt": "a.go:1: x escapes to heap\n",
                "pr_escape.txt": "a.go:1: x escapes to heap\na.go:2: y escapes to heap\n",
                "pr_mutex.prof": "binary",
                "mutex_diff.svg": "<svg/>",
                "pr.trace": "binary",
            })
            page = render(tmp, gate_status=0)
        self.assertIn("Heap escape diff", page)
        self.assertIn("+a.go:2: y escapes to heap", page)
        self.assertIn('href="pr_mutex.prof"', page)
        self.assertIn('href="mutex_diff.svg"', page)
        self.assertIn('href="pr.trace"', page)
        self.assertIn('href="base.txt"', page)

    def test_missing_optional_sections_omitted(self):
        with tempfile.TemporaryDirectory() as tmp:
            write_out(tmp)
            page = render(tmp, gate_status=0)
        self.assertNotIn("Heap escape diff", page)
        self.assertNotIn("Profile artifacts", page)

    def test_delta_pct_zero_base(self):
        self.assertIsNone(delta_pct(0, 0))
        self.assertEqual(fmt_delta(0, 1), "new (base 0)")
        self.assertEqual(fmt_delta(0, 0), "0.00%")
        self.assertAlmostEqual(delta_pct(200, 190), -5.0)

    def test_median_rows_counts(self):
        rows = median_rows(BASE, PR)
        self.assertEqual(len(rows), 1)
        base_med, pr_med, base_n, pr_n = rows[0]["metrics"]["ns/op"]
        self.assertEqual((base_med, pr_med, base_n, pr_n), (110.0, 120.0, 3, 3))


if __name__ == "__main__":
    unittest.main()
