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

"""Static index.html report for one interleaved benchmark gate run.

Reads base.txt and pr.txt (plus summary.md, heap escape files, and any
profile artifacts) from the gate output directory and writes a single
index.html next to them: verdict header, per-benchmark median table
with delta percentages, and collapsible detail sections. Standard
library only, no JavaScript, so the file renders as-is from a CI
artifact download. All interpolated text is HTML-escaped.
"""

import argparse
import difflib
import html
import os
import statistics
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from bench_gate_check import compare, parse_bench

METRICS = ("ns/op", "B/op", "allocs/op")
PROFILE_SUFFIXES = (".prof", ".svg", ".trace", ".html")
RAW_FILES = ("base.txt", "pr.txt", "summary.md", "base_escape.txt", "pr_escape.txt")
MAX_DIFF_LINES = 200


def delta_pct(base_med, pr_med):
    """Return the signed percent change, or None when base is zero."""
    if base_med == 0:
        return None if pr_med == 0 else float("inf")
    return (pr_med - base_med) / base_med * 100.0


def fmt_value(value):
    return f"{value:,.4g}"


def fmt_delta(base_med, pr_med):
    pct = delta_pct(base_med, pr_med)
    if pct is None:
        return "0.00%"
    if pct == float("inf"):
        return "new (base 0)"
    return f"{pct:+.2f}%"


def median_rows(base_text, pr_text):
    """Return one row dict per benchmark present on both sides."""
    base = parse_bench(base_text)
    pr = parse_bench(pr_text)
    rows = []
    for pkg, name in sorted(set(base) & set(pr)):
        row = {"pkg": pkg, "name": name, "metrics": {}}
        for metric in METRICS:
            base_vals = base[(pkg, name)].get(metric, [])
            pr_vals = pr[(pkg, name)].get(metric, [])
            if base_vals and pr_vals:
                row["metrics"][metric] = (
                    statistics.median(base_vals),
                    statistics.median(pr_vals),
                    len(base_vals),
                    len(pr_vals),
                )
        if row["metrics"]:
            rows.append(row)
    return rows


def verdict(gate_status, failures, rows):
    """Return (label, css_class, detail) for the report header."""
    if not rows:
        return "NO DATA", "warn", "no comparable benchmarks found"
    if gate_status is not None:
        if gate_status == 0:
            return "PASS", "pass", "no allocs/op regression"
        return "FAIL", "fail", f"gate exit status {gate_status}"
    if failures:
        return "FAIL", "fail", f"{len(failures)} allocs/op regression(s)"
    return "PASS", "pass", "no allocs/op regression"


def _read(path):
    try:
        with open(path, encoding="utf-8", errors="replace") as f:
            return f.read()
    except OSError:
        return None


def _table(rows):
    head = "".join(
        f"<th>{html.escape(label)}</th>"
        for label in (
            "Package", "Benchmark", "n (base/pr)",
            "ns/op base", "ns/op pr", "ns/op delta",
            "B/op base", "B/op pr", "B/op delta",
            "allocs/op base", "allocs/op pr", "allocs/op delta",
        )
    )
    body = []
    for row in rows:
        cells = [f"<td>{html.escape(row['pkg'])}</td>",
                 f"<td>{html.escape(row['name'])}</td>"]
        first = next(iter(row["metrics"].values()))
        cells.append(f"<td>{first[2]}/{first[3]}</td>")
        for metric in METRICS:
            if metric in row["metrics"]:
                base_med, pr_med, _, _ = row["metrics"][metric]
                cells.append(f"<td>{fmt_value(base_med)}</td>")
                cells.append(f"<td>{fmt_value(pr_med)}</td>")
                cells.append(f"<td>{html.escape(fmt_delta(base_med, pr_med))}</td>")
            else:
                cells.extend(["<td>-</td>"] * 3)
        body.append("<tr>" + "".join(cells) + "</tr>")
    return f"<table><thead><tr>{head}</tr></thead><tbody>{''.join(body)}</tbody></table>"


def _details(title, inner):
    return (f"<details><summary>{html.escape(title)}</summary>{inner}</details>")


def render(out_dir, gate_status=None):
    """Return the index.html text for the gate output in out_dir."""
    base_text = _read(os.path.join(out_dir, "base.txt")) or ""
    pr_text = _read(os.path.join(out_dir, "pr.txt")) or ""
    failures, warnings, _, missing = compare(base_text, pr_text)
    rows = median_rows(base_text, pr_text)
    label, css_class, detail = verdict(gate_status, failures, rows)

    parts = [
        "<!DOCTYPE html>",
        '<html lang="en"><head><meta charset="utf-8">',
        "<title>Interleaved benchmark gate</title>",
        ("<style>"
         "body{font-family:system-ui,sans-serif;margin:2rem;color:#111}"
         "table{border-collapse:collapse;font-size:.85rem}"
         "th,td{border:1px solid #ccc;padding:.25rem .5rem;text-align:left}"
         "pre{overflow-x:auto;background:#f6f6f6;padding:1rem}"
         ".verdict{padding:1rem;border-radius:.5rem;font-size:1.25rem}"
         ".pass{background:#e2f2e2}.fail{background:#fbe3e3}.warn{background:#fdf3d7}"
         "details{margin:1rem 0}summary{cursor:pointer;font-weight:600}"
         "</style></head><body>"),
        (f'<div class="verdict {css_class}"><strong>{html.escape(label)}</strong>'
         f" - {html.escape(detail)}"
         f" ({len(rows)} benchmarks, {len(warnings)} warning(s),"
         f" {len(missing)} one-sided)</div>"),
        ("<p>Median of interleaved rounds per side. The gate fails only on a"
         " median allocs/op increase beyond noise tolerance; ns/op is"
         " reported, not gated, on shared runners.</p>"),
    ]
    if failures:
        items = "".join(f"<li>{html.escape(f)}</li>" for f in failures)
        parts.append(f"<h2>Allocations regressions</h2><ul>{items}</ul>")
    if warnings:
        items = "".join(f"<li>{html.escape(w)}</li>" for w in warnings)
        parts.append(_details("Warnings (B/op increases)", f"<ul>{items}</ul>"))
    if missing:
        items = "".join(
            f"<li>{html.escape(pkg)} {html.escape(name)}</li>" for pkg, name in missing
        )
        parts.append(_details("Benchmarks present on one side only", f"<ul>{items}</ul>"))

    parts.append("<h2>Per-benchmark medians</h2>")
    parts.append(_table(rows) if rows else "<p>No comparable benchmarks.</p>")

    base_escape = _read(os.path.join(out_dir, "base_escape.txt"))
    pr_escape = _read(os.path.join(out_dir, "pr_escape.txt"))
    if base_escape is not None and pr_escape is not None:
        diff = list(difflib.unified_diff(
            base_escape.splitlines(), pr_escape.splitlines(),
            fromfile="base_escape.txt", tofile="pr_escape.txt", lineterm="",
        ))
        shown = diff[:MAX_DIFF_LINES]
        text = "\n".join(shown) if shown else "(no heap escape changes)"
        if len(diff) > MAX_DIFF_LINES:
            text += f"\n... truncated, {len(diff) - MAX_DIFF_LINES} more lines"
        parts.append(_details("Heap escape diff", f"<pre>{html.escape(text)}</pre>"))

    summary = _read(os.path.join(out_dir, "summary.md"))
    if summary is not None:
        parts.append(_details(
            "summary.md (benchstat and gate output)",
            f"<pre>{html.escape(summary)}</pre>",
        ))

    try:
        present = sorted(os.listdir(out_dir))
    except OSError:
        present = []
    profiles = [
        name for name in present
        if name.endswith(PROFILE_SUFFIXES) and name != "index.html"
    ]
    if profiles:
        items = "".join(
            f'<li><a href="{html.escape(name, quote=True)}">'
            f"{html.escape(name)}</a></li>"
            for name in profiles
        )
        parts.append(_details("Profile artifacts", f"<ul>{items}</ul>"))
    raw = [name for name in RAW_FILES if name in present]
    if raw:
        items = "".join(
            f'<li><a href="{html.escape(name, quote=True)}">'
            f"{html.escape(name)}</a></li>"
            for name in raw
        )
        parts.append(_details("Raw outputs", f"<ul>{items}</ul>"))

    parts.append("</body></html>")
    return "\n".join(parts) + "\n"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("out_dir", help="gate output directory with base.txt/pr.txt")
    parser.add_argument("--gate-status", type=int, default=None,
                        help="exit status of bench_gate_check.py, if known")
    args = parser.parse_args()
    path = os.path.join(args.out_dir, "index.html")
    with open(path, "w", encoding="utf-8") as f:
        f.write(render(args.out_dir, args.gate_status))
    print(f"bench-report: wrote {path}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
