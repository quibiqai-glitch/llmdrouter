#!/usr/bin/env python3
# Copyright 2026 The llm-d Authors.
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#     http://www.apache.org/licenses/LICENSE-2.0
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
"""Seeded-mutation tests: the gate must go red on known-bad input.

A gate that has never failed on purpose is unproven. Each test seeds
one mutation into otherwise-identical benchmark output and asserts the
checker verdict; the A/A control asserts green.
"""
import os
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))


def bench(name="BenchmarkFoo", ns=100, b=64, allocs=2, n=10):
    lines = ["pkg: example.com/pkg"]
    lines += [f"{name}-4  1000  {ns} ns/op  {b} B/op  {allocs} allocs/op"] * n
    return "\n".join(lines) + "\n"


def run_checker(base, pr, extra_env=None):
    with tempfile.TemporaryDirectory() as td:
        bp, pp = os.path.join(td, "base.txt"), os.path.join(td, "pr.txt")
        with open(bp, "w") as f:
            f.write(base)
        with open(pp, "w") as f:
            f.write(pr)
        env = dict(os.environ, **(extra_env or {}))
        r = subprocess.run(
            [sys.executable, os.path.join(HERE, "bench_gate_check.py"), bp, pp],
            check=False, capture_output=True, text=True, env=env)
        return r.returncode, r.stdout + r.stderr


class TestSeededMutations(unittest.TestCase):
    def test_aa_control_green(self):
        rc, out = run_checker(bench(), bench())
        self.assertEqual(rc, 0, out)

    def test_alloc_escape_red(self):
        rc, out = run_checker(bench(allocs=2), bench(allocs=12))
        self.assertEqual(rc, 1, out)
        self.assertIn("BenchmarkFoo", out)

    def test_renamed_benchmark_red(self):
        rc, out = run_checker(bench(), bench(name="BenchmarkBar"))
        # Renamed bench is one-sided on both sides with zero common
        # rows: a broken measurement (rc2), not a gate verdict (rc1).
        self.assertEqual(rc, 2, out)
        self.assertIn("one-sided", out)
        self.assertIn("zero rows", out)

    def test_bop_growth_warns_not_red(self):
        rc, out = run_checker(bench(b=64), bench(b=4096))
        self.assertEqual(rc, 0, out)
        self.assertIn("warning", out.lower())

    def test_timing_only_green(self):
        rc, out = run_checker(bench(ns=100), bench(ns=10000))
        self.assertEqual(rc, 0, out)

    def test_thin_samples_red(self):
        rc, out = run_checker(bench(n=3), bench(n=3))
        self.assertEqual(rc, 1, out)


if __name__ == "__main__":
    unittest.main()
