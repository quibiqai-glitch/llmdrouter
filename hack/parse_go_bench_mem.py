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

"""Parse Go benchmark output (-benchmem) into github-action-benchmark JSON.

Repeated samples of one benchmark (go test -count=N) are collapsed to their
median, so the history holds one entry per benchmark per night however many
samples were taken. The raw samples stay in bench-raw.txt for benchstat.
"""

import argparse
import json
import math
import os
import re
import statistics
import sys

BENCH_LINE_RE = re.compile(r"^(Benchmark\S+?)(?:-(\d+))?\s+(\d+)\s+(.+)$")


def _parse_finite_nonneg(raw):
    try:
        value = float(raw)
    except ValueError:
        return None
    if not math.isfinite(value) or value < 0:
        return None
    return value


def parse_go_bench_mem(text):
    """Return (bytes_entries, allocs_entries) formatted for customSmallerIsBetter."""
    current_pkg = ""
    raw_rows = []
    seen_pkgs = set()

    for line in (text or "").splitlines():
        if line.startswith("pkg:"):
            current_pkg = line[4:].strip()
            if current_pkg:
                seen_pkgs.add(current_pkg)
            continue

        match = BENCH_LINE_RE.match(line.rstrip())
        if not match:
            continue

        name, procs, iters, remainder = match.groups()
        pieces = remainder.split()
        metrics = {}
        for idx in range(0, len(pieces) - 1, 2):
            unit = pieces[idx + 1]
            if unit in ("B/op", "allocs/op"):
                val = _parse_finite_nonneg(pieces[idx])
                if val is not None:
                    metrics[unit] = val

        if not metrics:
            continue

        raw_rows.append((current_pkg, name, procs, int(iters), metrics))

    multi_pkg = len(seen_pkgs) > 1
    bytes_entries = []
    allocs_entries = []

    for (pkg, name, procs), rows in _group_samples(raw_rows).items():
        bench_name = f"{name} ({pkg})" if multi_pkg and pkg and pkg not in name else name
        for unit, entries in (("B/op", bytes_entries), ("allocs/op", allocs_entries)):
            values = [m[unit] for _, _, _, _, m in rows if unit in m]
            if values:
                entries.append({
                    "name": bench_name,
                    "unit": unit,
                    "value": statistics.median(values),
                    "extra": _extra(rows, procs),
                })

    return bytes_entries, allocs_entries


def _group_samples(raw_rows):
    """Group samples by (pkg, name, procs), preserving first-seen order."""
    grouped = {}
    for row in raw_rows:
        grouped.setdefault((row[0], row[1], row[2]), []).append(row)
    return grouped


def _extra(rows, procs):
    if len(rows) == 1:
        iters = rows[0][3]
        return f"{iters} times\n{procs} procs" if procs is not None else f"{iters} times"
    median = f"median of {len(rows)} runs"
    return f"{median}\n{procs} procs" if procs is not None else median


def _format_decimal(value):
    """Plain decimal, never scientific notation (>=1e6 ns/op stays digits)."""
    text = f"{value:.10f}".rstrip("0").rstrip(".")
    return text if text else "0"


def format_ns_op(text):
    """Return bench.txt content: median ns/op, one line per benchmark.

    Lines keep the go tool shape (name-procs, iterations, ns/op) that
    github-action-benchmark's go parser and the stored history expect;
    iterations is the median iteration count (truncated).
    """
    current_pkg = ""
    raw_rows = []
    for line in (text or "").splitlines():
        if line.startswith("pkg:"):
            current_pkg = line[4:].strip()
            continue
        match = BENCH_LINE_RE.match(line.rstrip())
        if not match:
            continue
        name, procs, iters, remainder = match.groups()
        pieces = remainder.split()
        metrics = {}
        for idx in range(0, len(pieces) - 1, 2):
            if pieces[idx + 1] == "ns/op":
                val = _parse_finite_nonneg(pieces[idx])
                if val is not None:
                    metrics["ns/op"] = val
        if metrics:
            raw_rows.append((current_pkg, name, procs, int(iters), metrics))

    lines = []
    last_pkg = None
    for (pkg, name, procs), rows in _group_samples(raw_rows).items():
        if pkg != last_pkg:
            lines.append(f"pkg: {pkg}")
            last_pkg = pkg
        median_ns = statistics.median(m["ns/op"] for _, _, _, _, m in rows)
        median_iters = int(statistics.median(r[3] for r in rows))
        suffix = f"-{procs}" if procs is not None else ""
        lines.append(f"{name}{suffix}\t{median_iters}\t{_format_decimal(median_ns)} ns/op")
    return "\n".join(lines) + ("\n" if lines else "")


def write_json(path, entries):
    parent = os.path.dirname(path)
    if parent:
        os.makedirs(parent, exist_ok=True)
    with open(path, "w") as f:
        json.dump(entries, f, indent=2)
        f.write("\n")


def main(argv=None):
    parser = argparse.ArgumentParser(
        description="Extract B/op and allocs/op from Go benchmark output for github-action-benchmark."
    )
    parser.add_argument("--input", required=True, help="Path to raw `go test -benchmem` output")
    parser.add_argument("--bytes-output", required=True, help="Output JSON path for B/op entries")
    parser.add_argument("--allocs-output", required=True, help="Output JSON path for allocs/op entries")
    parser.add_argument("--ns-output", help="Output path for median ns/op lines (bench.txt)")
    args = parser.parse_args(argv)

    with open(args.input, "r") as f:
        raw_text = f.read()

    bytes_entries, allocs_entries = parse_go_bench_mem(raw_text)
    write_json(args.bytes_output, bytes_entries)
    write_json(args.allocs_output, allocs_entries)
    if args.ns_output:
        with open(args.ns_output, "w") as f:
            f.write(format_ns_op(raw_text))

    github_output = os.environ.get("GITHUB_OUTPUT")
    if github_output:
        with open(github_output, "a") as f:
            f.write(f"has_bytes={'true' if bytes_entries else 'false'}\n")
            f.write(f"has_allocs={'true' if allocs_entries else 'false'}\n")

    print(f"Extracted {len(bytes_entries)} B/op and {len(allocs_entries)} allocs/op benchmark entries.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
