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

from bench_gate_check import compare

BASE = """\
pkg: github.com/llm-d/llm-d-router/pkg/kvcache/kvblock
BenchmarkInMemoryIndexLookup-1  1000000  120 ns/op  0 B/op  0 allocs/op
BenchmarkInMemoryIndexLookup-1  1000000  130 ns/op  0 B/op  0 allocs/op
BenchmarkInMemoryIndexAdd-1  500000  200 ns/op  64 B/op  1 allocs/op
BenchmarkInMemoryIndexAdd-1  500000  210 ns/op  64 B/op  1 allocs/op
"""


class TestCompare(unittest.TestCase):
    def test_aa_passes(self):
        failures, warnings, rows, missing = compare(BASE, BASE)
        self.assertEqual(failures, [])
        self.assertEqual(warnings, [])
        self.assertEqual(missing, [])
        self.assertTrue(rows)

    def test_alloc_regression_fails(self):
        pr = BASE.replace("0 B/op  0 allocs/op", "48 B/op  1 allocs/op")
        failures, _, _, _ = compare(BASE, pr)
        self.assertEqual(len(failures), 1)
        self.assertIn("BenchmarkInMemoryIndexLookup", failures[0])

    def test_bytes_only_increase_warns(self):
        pr = BASE.replace("64 B/op  1 allocs/op", "128 B/op  1 allocs/op")
        failures, warnings, _, _ = compare(BASE, pr)
        self.assertEqual(failures, [])
        self.assertEqual(len(warnings), 1)

    def test_small_alloc_noise_passes(self):
        # A/A runs of large benchmarks move by a few allocs/op; that is
        # noise, not a regression, when it is under 1% of the base median.
        base = BASE.replace("1 allocs/op", "3802 allocs/op")
        pr = BASE.replace("1 allocs/op", "3804 allocs/op")
        failures, _, _, _ = compare(base, pr)
        self.assertEqual(failures, [])

    def test_timing_change_alone_passes(self):
        pr = BASE.replace("120 ns/op", "999 ns/op").replace("130 ns/op", "999 ns/op")
        failures, warnings, _, _ = compare(BASE, pr)
        self.assertEqual(failures, [])
        self.assertEqual(warnings, [])


if __name__ == "__main__":
    unittest.main()
