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

"""Map changed Go files to packages that contain benchmarks.

For each changed .go file, the owning package directory is used when it
contains a Benchmark function; otherwise the nearest ancestor directory
with benchmarks is used, stopping at the repository root. Directories
named testdata or vendor never map. The result is sorted and capped so
a wide change cannot turn the PR gate into the nightly suite.

CI feeds the top selections into the gate as EXTRA_SELECTION (cap 3);
the fixed core selection always runs as well.

With --emit-names the selector instead emits one ``pkg|Name1|Name2``
entry per package, naming only benchmarks defined in changed
``*_test.go`` files. That bounds the gate by construction: an
unbounded ``Benchmark.*`` also runs slow benches the PR never touched
(a 10s-tick poll bench timed the gate out). A prod-only change emits
no names and is not gated by the extra selection; the core selection
still runs. Emitted names are capped; truncation fails loud (exit 3)
rather than silently gating a subset.
"""

import argparse
import os
import re
import sys

BENCH_RE = re.compile(r"^func Benchmark\w*\s*\(", re.MULTILINE)
BENCH_NAME_RE = re.compile(r"^func (Benchmark\w*)\s*\(", re.MULTILINE)
SKIP_DIRS = {"testdata", "vendor", ".git"}
DEFAULT_CAP = 8
DEFAULT_NAME_CAP = 12


def has_benchmarks(root, rel_dir):
    """Return True when rel_dir under root has a *_test.go Benchmark."""
    abs_dir = os.path.join(root, rel_dir) if rel_dir else root
    try:
        names = os.listdir(abs_dir)
    except OSError:
        return False
    for name in names:
        if not name.endswith("_test.go"):
            continue
        try:
            with open(os.path.join(abs_dir, name), encoding="utf-8", errors="replace") as f:
                if BENCH_RE.search(f.read()):
                    return True
        except OSError:
            continue
    return False


def package_for(root, changed_path):
    """Return the benchmark package dir for one changed path, or None."""
    path = changed_path.strip().replace(os.sep, "/")
    if not path.endswith(".go"):
        return None
    parts = [p for p in path.split("/") if p not in ("", ".")]
    if not parts or any(p in SKIP_DIRS for p in parts[:-1]):
        return None
    rel_dir = "/".join(parts[:-1])
    while True:
        if has_benchmarks(root, rel_dir):
            return rel_dir or "."
        if not rel_dir:
            return None
        rel_dir = rel_dir.rpartition("/")[0]


def select_packages(root, changed_paths, cap=DEFAULT_CAP):
    """Return (selected, dropped) sorted benchmark package dirs, capped."""
    found = set()
    for path in changed_paths:
        pkg = package_for(root, path)
        if pkg is not None:
            found.add(pkg)
    ordered = sorted(found)
    return ordered[:cap], ordered[cap:]


def bench_names_in(root, changed_path):
    """Return benchmark names defined in one changed *_test.go file."""
    path = changed_path.strip().replace(os.sep, "/")
    if not path.endswith("_test.go"):
        return []
    parts = [p for p in path.split("/") if p not in ("", ".")]
    if not parts or any(p in SKIP_DIRS for p in parts[:-1]):
        return []
    try:
        with open(os.path.join(root, path), encoding="utf-8",
                  errors="replace") as f:
            return BENCH_NAME_RE.findall(f.read())
    except OSError:
        return []


def select_named(root, changed_paths, cap=DEFAULT_CAP,
                 name_cap=DEFAULT_NAME_CAP):
    """Return (entries, dropped_pkgs, dropped_names).

    Entries are ``pkg|Name1|Name2`` strings naming only benchmarks
    defined in changed *_test.go files, grouped by package, sorted
    and deduped. Packages and total names are capped; whatever the
    caps drop is reported so callers can fail loud.
    """
    by_pkg = {}
    for path in changed_paths:
        names = bench_names_in(root, path)
        if not names:
            continue
        clean = path.strip().replace(os.sep, "/")
        pkg = clean.rpartition("/")[0] or "."
        by_pkg.setdefault(pkg, set()).update(names)
    ordered = sorted(by_pkg)
    dropped_pkgs = ordered[cap:]
    entries = []
    dropped_names = []
    budget = name_cap
    for pkg in ordered[:cap]:
        names = sorted(by_pkg[pkg])
        if len(names) > budget:
            dropped_names.extend(f"{pkg}|{n}" for n in names[budget:])
            names = names[:budget]
        budget -= len(names)
        if names:
            entries.append(pkg + "|" + "|".join(names))
    return entries, dropped_pkgs, dropped_names


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", default=".", help="repository root")
    parser.add_argument("--cap", type=int, default=DEFAULT_CAP,
                        help="maximum packages to select")
    parser.add_argument("--emit-names", action="store_true",
                        help="emit pkg|BenchmarkName entries for benches "
                             "defined in changed *_test.go files")
    parser.add_argument("--name-cap", type=int, default=DEFAULT_NAME_CAP,
                        help="maximum benchmark names to emit")
    parser.add_argument("files", nargs="*",
                        help="changed files; read from stdin when omitted")
    args = parser.parse_args()
    changed = args.files or [line.strip() for line in sys.stdin if line.strip()]
    if args.emit_names:
        entries, dropped_pkgs, dropped_names = select_named(
            args.root, changed, cap=args.cap, name_cap=args.name_cap)
        for entry in entries:
            print(entry)
        if dropped_pkgs or dropped_names:
            print(f"# capped: dropped {len(dropped_pkgs)} package(s) "
                  f"and {len(dropped_names)} benchmark name(s): "
                  + ", ".join(dropped_pkgs + dropped_names),
                  file=sys.stderr)
            return 3
        if not entries:
            print("# no benchmark names in changed files, extra "
                  "selection not gated", file=sys.stderr)
        return 0
    selected, dropped = select_packages(args.root, changed, cap=args.cap)
    for pkg in selected:
        print("./" + pkg + "/" if pkg != "." else "./")
    if dropped:
        print(f"# capped at {args.cap}: dropped {len(dropped)} package(s): "
              + ", ".join(dropped), file=sys.stderr)
        # Distinct from a selector crash (1): callers must fail
        # rather than silently gate only the selected subset.
        return 3
    if not selected:
        print("# no benchmark packages mapped from changed files", file=sys.stderr)
    return 0


if __name__ == "__main__":
    sys.exit(main())
