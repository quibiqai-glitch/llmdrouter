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
"""Gate join-existing register latency during a slow unsubscribe.

Reads go test -bench output, extracts every p99-ms sample, prints a
histogram, and fails when no sample is present or any sample reaches
the item bar (100ms at a 100ms injected unsubscribe delay). The
deterministic merge gate is the synctest test; this checker keeps the
bench magnitude honest in CI.
"""

import re
import sys

BAR_MS = 100.0
P99 = re.compile(r"([0-9]+(?:\.[0-9]+)?)\s+p99-ms\b")
BUCKETS = [(0.01, "<0.01"), (0.1, "0.01-0.1"), (1, "0.1-1"),
           (10, "1-10"), (100, "10-100"), (float("inf"), ">=100")]


def check(text):
    samples = [float(m) for m in P99.findall(text)]
    if not samples:
        print("FAIL: no p99-ms samples in bench output")
        return 1
    counts = [0] * len(BUCKETS)
    for s in samples:
        for i, (edge, _) in enumerate(BUCKETS):
            if s < edge:
                counts[i] += 1
                break
    print(f"p99-ms histogram over {len(samples)} runs (bar <{BAR_MS:g}ms):")
    for (_, label), n in zip(BUCKETS, counts):
        print(f"  {label:>9} ms: {n}")
    print(f"  max: {max(samples):g} ms")
    if max(samples) >= BAR_MS:
        print("FAIL: p99-ms reached the 100ms stall bar")
        return 1
    print("PASS: all p99-ms samples below the stall bar")
    return 0


if __name__ == "__main__":
    sys.exit(check(sys.stdin.read()))
