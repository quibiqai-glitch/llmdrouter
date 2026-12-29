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

import json
import os
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import parse_go_bench_mem as parser

SAMPLE_OUTPUT = """goos: linux
goarch: amd64
pkg: github.com/llm-d/llm-d-router/pkg/epp/handlers
cpu: Intel(R) Xeon(R) CPU @ 2.20GHz
BenchmarkRewriteModelName/equal_length-24         \t       1\t      3858 ns/op\t       0 B/op\t       0 allocs/op
BenchmarkHandleRequestHeadersAndMutate/20headers-24\t  100000\t    134824 ns/op\t    6528 B/op\t      56 allocs/op
pkg: github.com/llm-d/llm-d-router/pkg/epp/flowcontrol/benchmark
BenchmarkFlowController_FullPath-24               \t   10000\t   1589575 ns/op\t     629.0 d/s\t   21568 B/op\t     473 allocs/op
BenchmarkProcessInFlightRetainedHeap/body=4KiB-24 \t       1\t  72210491 ns/op\t   22442 alloc-B/stream\t    6562 retained-B/stream
pkg: github.com/llm-d/llm-d-router/pkg/epp/datalayer
BenchmarkNoMemFlag                                \t    5000\t       420 ns/op
PASS
"""


class ParseGoBenchMemTests(unittest.TestCase):
    def test_extracts_bytes_and_allocs_with_multi_package_suffixes(self):
        bytes_entries, allocs_entries = parser.parse_go_bench_mem(SAMPLE_OUTPUT)

        self.assertEqual(
            bytes_entries,
            [
                {
                    "name": "BenchmarkRewriteModelName/equal_length (github.com/llm-d/llm-d-router/pkg/epp/handlers)",
                    "unit": "B/op",
                    "value": 0.0,
                    "extra": "1 times\n24 procs",
                },
                {
                    "name": "BenchmarkHandleRequestHeadersAndMutate/20headers (github.com/llm-d/llm-d-router/pkg/epp/handlers)",
                    "unit": "B/op",
                    "value": 6528.0,
                    "extra": "100000 times\n24 procs",
                },
                {
                    "name": "BenchmarkFlowController_FullPath (github.com/llm-d/llm-d-router/pkg/epp/flowcontrol/benchmark)",
                    "unit": "B/op",
                    "value": 21568.0,
                    "extra": "10000 times\n24 procs",
                },
            ],
        )
        self.assertEqual(
            allocs_entries,
            [
                {
                    "name": "BenchmarkRewriteModelName/equal_length (github.com/llm-d/llm-d-router/pkg/epp/handlers)",
                    "unit": "allocs/op",
                    "value": 0.0,
                    "extra": "1 times\n24 procs",
                },
                {
                    "name": "BenchmarkHandleRequestHeadersAndMutate/20headers (github.com/llm-d/llm-d-router/pkg/epp/handlers)",
                    "unit": "allocs/op",
                    "value": 56.0,
                    "extra": "100000 times\n24 procs",
                },
                {
                    "name": "BenchmarkFlowController_FullPath (github.com/llm-d/llm-d-router/pkg/epp/flowcontrol/benchmark)",
                    "unit": "allocs/op",
                    "value": 473.0,
                    "extra": "10000 times\n24 procs",
                },
            ],
        )

    def test_single_package_omits_package_suffix_and_filters_invalid_values(self):
        single = (
            "pkg: github.com/llm-d/llm-d-router/pkg/epp/handlers\n"
            "BenchmarkValid-8\t100\t10 ns/op\t128.5 B/op\t2 allocs/op\n"
            "BenchmarkBad-8\t100\t10 ns/op\tNaN B/op\t-1 allocs/op\n"
        )
        bytes_entries, allocs_entries = parser.parse_go_bench_mem(single)
        self.assertEqual(len(bytes_entries), 1)
        self.assertEqual(bytes_entries[0]["name"], "BenchmarkValid")
        self.assertAlmostEqual(bytes_entries[0]["value"], 128.5)
        self.assertEqual(len(allocs_entries), 1)
        self.assertEqual(allocs_entries[0]["value"], 2.0)

    def test_ignores_indented_pkg_lines_from_test_logs(self):
        output = (
            "pkg: github.com/llm-d/llm-d-router/pkg/epp/handlers\n"
            "    foo_test.go:12: pkg: fake\n"
            "    pkg: fake\n"
            "BenchmarkReal-8\t100\t10 ns/op\t64 B/op\t1 allocs/op\n"
        )
        bytes_entries, allocs_entries = parser.parse_go_bench_mem(output)
        self.assertEqual(len(bytes_entries), 1)
        self.assertEqual(bytes_entries[0]["name"], "BenchmarkReal")
        self.assertEqual(bytes_entries[0]["value"], 64.0)
        self.assertEqual(len(allocs_entries), 1)
        self.assertEqual(allocs_entries[0]["name"], "BenchmarkReal")
        self.assertEqual(allocs_entries[0]["value"], 1.0)

    def test_cli_writes_json_and_github_output(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp_dir = Path(tmp)
            raw_path = tmp_dir / "bench-raw.txt"
            bytes_path = tmp_dir / "bench-bytes.json"
            allocs_path = tmp_dir / "bench-allocs.json"
            gh_output = tmp_dir / "gh_output.txt"
            raw_path.write_text(SAMPLE_OUTPUT)

            with (
                mock.patch.dict(os.environ, {"GITHUB_OUTPUT": str(gh_output)}),
                mock.patch("builtins.print"),
            ):
                rc = parser.main([
                    "--input", str(raw_path),
                    "--bytes-output", str(bytes_path),
                    "--allocs-output", str(allocs_path),
                ])

            self.assertEqual(rc, 0)
            self.assertEqual(len(json.loads(bytes_path.read_text())), 3)
            self.assertEqual(len(json.loads(allocs_path.read_text())), 3)
            self.assertEqual(gh_output.read_text(), "has_bytes=true\nhas_allocs=true\n")

    def test_cli_reports_false_flags_when_no_mem_entries_present(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp_dir = Path(tmp)
            raw_path = tmp_dir / "bench-raw.txt"
            bytes_path = tmp_dir / "bench-bytes.json"
            allocs_path = tmp_dir / "bench-allocs.json"
            gh_output = tmp_dir / "gh_output.txt"
            raw_path.write_text("pkg: example.com/pkg\nBenchmarkFast-4\t100\t10 ns/op\n")

            with (
                mock.patch.dict(os.environ, {"GITHUB_OUTPUT": str(gh_output)}),
                mock.patch("builtins.print"),
            ):
                rc = parser.main([
                    "--input", str(raw_path),
                    "--bytes-output", str(bytes_path),
                    "--allocs-output", str(allocs_path),
                ])

            self.assertEqual(rc, 0)
            self.assertEqual(json.loads(bytes_path.read_text()), [])
            self.assertEqual(json.loads(allocs_path.read_text()), [])
            self.assertEqual(gh_output.read_text(), "has_bytes=false\nhas_allocs=false\n")

    def test_count_samples_collapse_to_median(self):
        output = (
            "pkg: example.com/p\n"
            "BenchmarkFoo-8\t100\t100 ns/op\t64 B/op\t2 allocs/op\n"
            "BenchmarkFoo-8\t100\t300 ns/op\t128 B/op\t4 allocs/op\n"
            "BenchmarkFoo-8\t100\t200 ns/op\t96 B/op\t3 allocs/op\n"
        )
        bytes_entries, allocs_entries = parser.parse_go_bench_mem(output)
        self.assertEqual(len(bytes_entries), 1)
        self.assertEqual(bytes_entries[0]["value"], 96.0)
        self.assertEqual(bytes_entries[0]["extra"], "median of 3 runs\n8 procs")
        self.assertEqual(allocs_entries[0]["value"], 3.0)
        self.assertEqual(
            parser.format_ns_op(output),
            "pkg: example.com/p\nBenchmarkFoo-8\t100\t200 ns/op\n",
        )

    def test_format_ns_op_plain_decimal_not_scientific(self):
        output = (
            "pkg: example.com/p\n"
            "BenchmarkBig-8\t10\t1234567 ns/op\n"
            "BenchmarkBig-8\t10\t1450000 ns/op\n"
            "BenchmarkSmall-8\t10\t0.5 ns/op\n"
        )
        # Median of 1234567 and 1450000 is 1342283.5, in plain decimal.
        self.assertEqual(
            parser.format_ns_op(output),
            "pkg: example.com/p\n"
            "BenchmarkBig-8\t10\t1342283.5 ns/op\n"
            "BenchmarkSmall-8\t10\t0.5 ns/op\n",
        )
    def test_parser_mutation_survivors_are_pinned(self):
        # Asymmetric samples: median != mean for ns/op and B/op;
        # allocs/op missing from one sample (per-unit filter).
        output = (
            "pkg:example.com/p\n"
            "BenchmarkFoo-8\t100\t100 ns/op\t64 B/op\t2 allocs/op\n"
            "BenchmarkFoo-8\t103\t1000 ns/op\t1000 B/op\t4 allocs/op\n"
            "BenchmarkFoo-8\t101\t200 ns/op\t96 B/op\n"
            "BenchmarkIters-8\t100\t100 ns/op\n"
            "BenchmarkIters-8\t103\t200 ns/op\n"
        )
        bytes_entries, allocs_entries = parser.parse_go_bench_mem(output)
        self.assertEqual([e["value"] for e in bytes_entries], [96.0])
        self.assertEqual([e["value"] for e in allocs_entries], [3.0])
        # pkg: with no space still parses; median iters truncated
        # (101.5 -> 101, not rounded, not first sample).
        self.assertEqual(
            parser.format_ns_op(output),
            "pkg: example.com/p\n"
            "BenchmarkFoo-8\t101\t200 ns/op\n"
            "BenchmarkIters-8\t101\t150 ns/op\n",
        )
        # No pkg line, no -procs suffix, sub-ns precision kept.
        self.assertEqual(
            parser.format_ns_op("BenchmarkBar\t10\t0.123456 ns/op\n"),
            "pkg: \nBenchmarkBar\t10\t0.123456 ns/op\n",
        )
        self.assertEqual(parser.format_ns_op(""), "")
        self.assertEqual(parser.format_ns_op(None), "")
        self.assertEqual(parser.parse_go_bench_mem(None), ([], []))
        # B/op-only line contributes no ns/op row (no crash).
        self.assertEqual(
            parser.format_ns_op(
                "pkg: example.com/p\nBenchmarkMemOnly-8\t10\t64 B/op\n"),
            "",
        )
        # Indented pkg: (test-log echo) is not a package switch,
        # and a shifted pair makes no ns/op row.
        self.assertEqual(
            parser.format_ns_op(
                "pkg: example.com/p\n  pkg: example.com/evil\n"
                "BenchmarkFoo-8\t10\t100 ns/op\n"
                "BenchmarkShift-8\t10\t64 128 ns/op\n"),
            "pkg: example.com/p\nBenchmarkFoo-8\t10\t100 ns/op\n",
        )
        # Non-numeric values/iters and shifted pairs are ignored,
        # not zero-filled; ns/op-only line makes no mem entries.
        bad = (
            "pkg: example.com/p\n"
            "BenchmarkBad-8\t10\tabc ns/op\txyz B/op\t1 allocs/op\n"
            "BenchmarkShift-8\t10\t64 128 B/op\n"
            "BenchmarkNsOnly-8\t10\t100 ns/op\n"
            "BenchmarkBadIters-8\tabc\t100 ns/op\t64 B/op\n"
        )
        bytes_entries, allocs_entries = parser.parse_go_bench_mem(bad)
        self.assertEqual(bytes_entries, [])
        self.assertEqual([e["name"] for e in allocs_entries],
                         ["BenchmarkBad"])
        # Allocs-only group: no spurious B/op entry.
        bytes_entries, allocs_entries = parser.parse_go_bench_mem(
            "pkg: example.com/p\n"
            "BenchmarkAllocOnly-8\t10\t100 ns/op\t3 allocs/op\n")
        self.assertEqual(bytes_entries, [])
        self.assertEqual([e["value"] for e in allocs_entries], [3.0])
        # An ns/op-only sample of a mem benchmark is not a mem
        # sample: extra stays single-run, value unshifted.
        bytes_entries, _ = parser.parse_go_bench_mem(
            "pkg: example.com/p\n"
            "BenchmarkMixed-8\t10\t100 ns/op\n"
            "BenchmarkMixed-8\t10\t100 ns/op\t64 B/op\n")
        self.assertEqual(
            [(e["value"], e["extra"]) for e in bytes_entries],
            [(64.0, "10 times\n8 procs")],
        )
        # Exactly two packages is multi-package; a pkg string already
        # inside the benchmark name is not suffixed again.
        two_pkg = (
            "pkg: BenchmarkFoo\n"
            "BenchmarkFoo-8\t10\t100 ns/op\t64 B/op\n"
            "pkg:example.com/q\n"
            "BenchmarkBar-8\t10\t100 ns/op\t32 B/op\n"
        )
        bytes_entries, _ = parser.parse_go_bench_mem(two_pkg)
        self.assertEqual(
            [e["name"] for e in bytes_entries],
            ["BenchmarkFoo", "BenchmarkBar (example.com/q)"],
        )
        # CLI: --ns-output written, bytes/allocs not swapped, nested
        # output dirs created, JSON indented with trailing newline.
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            src = root / "bench-raw.txt"
            src.write_text(output)
            rc = parser.main([
                "--input", str(src),
                "--bytes-output", str(root / "out/bytes.json"),
                "--allocs-output", str(root / "out/allocs.json"),
                "--ns-output", str(root / "out/bench.txt"),
            ])
            self.assertEqual(rc, 0)
            bytes_text = (root / "out/bytes.json").read_text()
            self.assertTrue(bytes_text.startswith("[\n  {"))
            self.assertTrue(bytes_text.endswith("\n"))
            self.assertEqual(
                json.loads(bytes_text)[0]["value"], 96.0)
            self.assertEqual(
                json.loads((root / "out/allocs.json").read_text())
                [0]["value"], 3.0)
            self.assertIn("BenchmarkFoo-8\t101\t200 ns/op",
                          (root / "out/bench.txt").read_text())



if __name__ == "__main__":
    unittest.main()
