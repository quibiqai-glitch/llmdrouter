#!/usr/bin/env python3
#
# Copyright 2026 The llm-d Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#   http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

import os
import tempfile
import unittest

import bench_quotability as bq


def bench_text(p99s, allocs):
    lines = ["pkg: example/pkg"]
    for p99, alloc in zip(p99s, allocs):
        lines.append(
            f"BenchmarkStorm-2 200 1000 ns/op {p99} p99-ms 100 B/op {alloc} allocs/op"
        )
    return "\n".join(lines) + "\n"


class QuotabilityTest(unittest.TestCase):
    def run_checker(self, aa1, aa2, old, new, extra=()):
        with tempfile.TemporaryDirectory() as td:
            paths = []
            for i, text in enumerate((aa1, aa2, old, new)):
                path = os.path.join(td, f"arm{i}.txt")
                with open(path, "w", encoding="utf-8") as fh:
                    fh.write(text)
                paths.append(path)
            return bq.main(["prog", *paths, *extra])

    def test_bk42_shape_quotable_despite_high_cv(self):
        # Example new arm: one 3.686ms outlier, CV >100%, median ratio ~110x.
        old = bench_text([47.0] * 20, [112000] * 20)
        aa = bench_text([46.0, 48.0] * 10, [112000] * 20)
        aa2 = bench_text([45.0, 49.0] * 10, [112000] * 20)
        new = bench_text([0.43] * 19 + [3.686], [1030] * 20)
        self.assertEqual(self.run_checker(aa, aa2, old, new), 0)

    def test_no_aa_control_not_quotable(self):
        old = bench_text([47.0] * 20, [112000] * 20)
        aa_bad = bench_text([90.0] * 20, [112000] * 20)
        new = bench_text([0.43] * 20, [1030] * 20)
        aa1 = bench_text([46.0, 48.0] * 10, [112000] * 20)
        self.assertEqual(self.run_checker(aa1, aa_bad, old, new), 2)

    def test_self_aa_provenance_fail(self):
        old = bench_text([47.0] * 20, [112000] * 20)
        new = bench_text([0.43] * 20, [1030] * 20)
        with tempfile.TemporaryDirectory() as td:
            paths = []
            for i, text in enumerate((old, new)):
                path = os.path.join(td, f"arm{i}.txt")
                with open(path, "w", encoding="utf-8") as fh:
                    fh.write(text)
                paths.append(path)
            self.assertEqual(
                bq.main(["prog", paths[0], paths[0], paths[0], paths[1]]), 3
            )

    def test_alloc_regression_kills_quote(self):
        old = bench_text([47.0] * 20, [1000] * 20)
        aa = bench_text([46.0, 48.0] * 10, [1000] * 20)
        aa2 = bench_text([45.0, 49.0] * 10, [1000] * 20)
        new = bench_text([0.43] * 20, [2000] * 20)
        self.assertEqual(self.run_checker(aa, aa2, old, new), 2)

    def test_ci_crossing_bar_not_quotable(self):
        # Median ratio clears 5x but spread is wide enough that the
        # bootstrap CI lower bound does not.
        old = bench_text([10.0, 100.0] * 10, [1000] * 20)
        aa = bench_text([46.0, 48.0] * 10, [1000] * 20)
        aa2 = bench_text([45.0, 49.0] * 10, [1000] * 20)
        new = bench_text([1.0, 9.0] * 10, [1000] * 20)
        self.assertEqual(self.run_checker(aa, aa2, old, new), 2)

    def test_looser_options_rejected(self):
        old = bench_text([47.0] * 20, [112000] * 20)
        new = bench_text([0.43] * 20, [1030] * 20)
        self.assertEqual(
            self.run_checker(old, old, old, new, ("--min-speedup", "2")), 3
        )


if __name__ == "__main__":
    unittest.main()
