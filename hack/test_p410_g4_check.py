#!/usr/bin/env python3
"""Unit tests for p410_g4_check.py A/A control mode.

Synthetic arms only: identical arms must PASS the control, an arm
where MaybePrune collapses (impossible for identical code) must FAIL.
Run: python3 -m unittest hack.test_p410_g4_check (from repo root)
or:  cd hack && python3 -m unittest test_p410_g4_check
"""
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
CHECKER = HERE / "p410_g4_check.py"

# leaf -> (iterations, median ns/op, B/op, allocs/op); realistic scale
LEAVES = {
    "BenchmarkP410Prune1kFresh": (10, 90000, 200, 4),
    "BenchmarkP410Prune1kStale": (10, 300000, 300, 5),
    "BenchmarkP410Prune10kFresh": (10, 900000, 200, 4),
    "BenchmarkP410Prune10kMix1pct": (10, 950000, 250, 5),
    "BenchmarkP410Prune10kStale": (10, 2200000, 461, 7),
    "BenchmarkP410MaybePrune10kFresh": (10, 900000, 200, 4),
    "BenchmarkP410MaybePrune10kMix1pct": (10, 950000, 250, 5),
    "BenchmarkP410MaybePrune10kStale": (10, 2200000, 461, 7),
    "BenchmarkP410Pick100": (20000, 6800, 300, 5),
    "BenchmarkP410Complete1": (200000, 220, 0, 0),
}


def arm(scale_maybe=1.0, jitter=0.02):
    lines = []
    for leaf, (iters, ns, bop, allocs) in LEAVES.items():
        s = scale_maybe if "MaybePrune" in leaf else 1.0
        for i in range(10):
            v = int(ns * s * (1 + jitter * ((i % 5) - 2) / 2))
            lines.append(
                f"{leaf}-2\t{iters}\t{v} ns/op\t{bop} B/op\t{allocs} allocs/op"
            )
    return "\n".join(lines) + "\n"


def run_aa(a_text, b_text):
    with tempfile.TemporaryDirectory() as d:
        a, b = Path(d) / "a.txt", Path(d) / "b.txt"
        a.write_text(a_text)
        b.write_text(b_text)
        return subprocess.run(
            [sys.executable, str(CHECKER), "--aa", str(a), str(b)],
            check=False, capture_output=True, text=True,
        )


class TestAAControl(unittest.TestCase):
    def test_identical_arms_pass(self):
        r = run_aa(arm(), arm(jitter=0.03))
        self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
        self.assertIn("A/A control: PASS", r.stdout)

    def test_collapse_in_aa_fails(self):
        r = run_aa(arm(), arm(scale_maybe=0.02))
        self.assertEqual(r.returncode, 1, r.stdout + r.stderr)
        self.assertIn("AA-COLLAPSE", r.stdout)

    def test_missing_samples_fail(self):
        r = run_aa(arm(), "BenchmarkP410Pick100-2\t20000\t6800 ns/op\n")
        self.assertNotEqual(r.returncode, 0)


if __name__ == "__main__":
    unittest.main()
