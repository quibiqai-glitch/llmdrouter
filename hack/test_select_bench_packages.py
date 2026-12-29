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

"""Tests for select_bench_packages.select_packages."""

import os
import sys
import tempfile
import unittest
from unittest import mock

from select_bench_packages import main, select_named, select_packages

BENCH = "package x\n\nimport \"testing\"\n\nfunc BenchmarkThing(b *testing.B) {}\n"
PLAIN_TEST = "package x\n\nimport \"testing\"\n\nfunc TestThing(t *testing.T) {}\n"


class TestSelectPackages(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.root = self.tmp.name
        self.addCleanup(self.tmp.cleanup)

    def write(self, rel_path, content):
        abs_path = os.path.join(self.root, rel_path)
        os.makedirs(os.path.dirname(abs_path), exist_ok=True)
        with open(abs_path, "w", encoding="utf-8") as f:
            f.write(content)

    def test_exact_package_with_benchmarks(self):
        self.write("pkg/a/a.go", "package a\n")
        self.write("pkg/a/a_bench_test.go", BENCH)
        selected, dropped = select_packages(self.root, ["pkg/a/a.go"])
        self.assertEqual(selected, ["pkg/a"])
        self.assertEqual(dropped, [])

    def test_walks_up_to_nearest_benchmark_ancestor(self):
        self.write("pkg/a/sub/sub.go", "package sub\n")
        self.write("pkg/a/sub/sub_test.go", PLAIN_TEST)
        self.write("pkg/a/a_bench_test.go", BENCH)
        selected, _ = select_packages(self.root, ["pkg/a/sub/sub.go"])
        self.assertEqual(selected, ["pkg/a"])

    def test_no_benchmarks_anywhere_maps_to_nothing(self):
        self.write("pkg/a/a.go", "package a\n")
        self.write("pkg/a/a_test.go", PLAIN_TEST)
        selected, dropped = select_packages(self.root, ["pkg/a/a.go"])
        self.assertEqual(selected, [])
        self.assertEqual(dropped, [])

    def test_non_go_and_testdata_ignored(self):
        self.write("pkg/a/a_bench_test.go", BENCH)
        self.write("pkg/a/testdata/fixture.go", "package fixture\n")
        selected, _ = select_packages(
            self.root, ["README.md", "pkg/a/testdata/fixture.go", "go.mod"])
        self.assertEqual(selected, [])

    def test_dedupes_and_caps_sorted(self):
        for name in ("c", "a", "b"):
            self.write(f"pkg/{name}/{name}.go", f"package {name}\n")
            self.write(f"pkg/{name}/{name}_bench_test.go", BENCH)
        selected, dropped = select_packages(
            self.root,
            ["pkg/c/c.go", "pkg/a/a.go", "pkg/b/b.go", "pkg/a/other.go"],
            cap=2)
        self.assertEqual(selected, ["pkg/a", "pkg/b"])
        self.assertEqual(dropped, ["pkg/c"])

    def test_main_fails_when_cap_drops_packages(self):
        for name in ("a", "b"):
            self.write(f"pkg/{name}/{name}.go", f"package {name}\n")
            self.write(f"pkg/{name}/{name}_bench_test.go", BENCH)
        argv = ["select_bench_packages.py", "--root", self.root,
                "--cap", "1", "pkg/a/a.go", "pkg/b/b.go"]
        with mock.patch.object(sys, "argv", argv):
            self.assertEqual(main(), 3)

    def test_emit_names_groups_dedupes_sorts(self):
        self.write("pkg/a/a_bench_test.go",
                   "package a\n\nfunc BenchmarkZulu(b *testing.B) {}\n"
                   "func BenchmarkAlpha(b *testing.B) {}\n")
        self.write("pkg/a/more_test.go",
                   "package a\n\nfunc BenchmarkAlpha(b *testing.B) {}\n")
        self.write("pkg/b/b_bench_test.go",
                   "package b\n\nfunc BenchmarkMid(b *testing.B) {}\n")
        entries, dropped_pkgs, dropped_names = select_named(
            self.root,
            ["pkg/b/b_bench_test.go", "pkg/a/a_bench_test.go",
             "pkg/a/more_test.go", "pkg/a/a.go"])
        self.assertEqual(entries, [
            "pkg/a|BenchmarkAlpha|BenchmarkZulu",
            "pkg/b|BenchmarkMid",
        ])
        self.assertEqual(dropped_pkgs, [])
        self.assertEqual(dropped_names, [])

    def test_emit_names_prod_only_emits_nothing(self):
        self.write("pkg/a/a.go", "package a\n")
        self.write("pkg/a/a_bench_test.go", BENCH)
        entries, dropped_pkgs, dropped_names = select_named(
            self.root, ["pkg/a/a.go"])
        self.assertEqual(entries, [])
        self.assertEqual(dropped_pkgs, [])
        self.assertEqual(dropped_names, [])

    def test_emit_names_name_cap_drops_loud(self):
        self.write("pkg/a/a_bench_test.go",
                   "package a\n\nfunc BenchmarkOne(b *testing.B) {}\n"
                   "func BenchmarkTwo(b *testing.B) {}\n")
        entries, _, dropped_names = select_named(
            self.root, ["pkg/a/a_bench_test.go"], name_cap=1)
        self.assertEqual(entries, ["pkg/a|BenchmarkOne"])
        self.assertEqual(dropped_names, ["pkg/a|BenchmarkTwo"])

    def test_main_emit_names_fails_when_name_cap_drops(self):
        self.write("pkg/a/a_bench_test.go",
                   "package a\n\nfunc BenchmarkOne(b *testing.B) {}\n"
                   "func BenchmarkTwo(b *testing.B) {}\n")
        argv = ["select_bench_packages.py", "--root", self.root,
                "--emit-names", "--name-cap", "1",
                "pkg/a/a_bench_test.go"]
        with mock.patch.object(sys, "argv", argv):
            self.assertEqual(main(), 3)


if __name__ == "__main__":
    unittest.main()
