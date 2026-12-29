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

"""Shell-level tests for hack/bench-gate.sh selection wiring.

The python checker tests cannot catch a wiring regression in the
shell merge/cap/require-selection plumbing (the exact false-green
class the gate exists to prevent), so these run the real script
against a stub `go` whose test binaries honour -test.bench
element-wise prefix matching, mirroring Go. A stub that printed
every bench unconditionally would itself false-green.
"""

import os
import stat
import subprocess
import tempfile
import unittest

HACK_DIR = os.path.dirname(os.path.abspath(__file__))
SCRIPT = os.path.join(HACK_DIR, "bench-gate.sh")

# Every core bench name from SELECTION in bench-gate.sh, plus the
# extra-selection benches the cases below request. Identical on
# both sides, so allocs/B/op are flat and only wiring can fail.
BENCH_NAMES = [
    "BenchmarkInMemoryIndexLookup/keys=3750/pods=8/filtered=false",
    "BenchmarkTokensToKVBlockKeysXXH64",
    "BenchmarkQueues/PriorityQueue/AddPeekRemove",
    "BenchmarkQueues/PriorityQueue/AddRemove",
    "BenchmarkQueues/PriorityQueue/BulkAddThenBulkRemove",
    "BenchmarkDecodeRequestBody/Chat64KiB",
    "BenchmarkMarshalRequestBody/Chat64KiB_PrefillDecode/MarshalRequestBody",
    "BenchmarkHashLRUContainsHit",
    "BenchmarkProduce/disjoint/pods=96",
    "BenchmarkProduce/hotspot/pods=96",
    "BenchmarkApplyUnchangedRefresh",
    "BenchmarkSetBatchUnchanged/endpoints=32",
    "BenchmarkSendHeartbeat",
    "BenchmarkExpireNoop/peers=8",
    "BenchmarkRefreshAggregate/peers=8",
    "BenchmarkSliceChurn/unchanged_refresh/endpoints=1000",
    "BenchmarkSliceChurn/one_endpoint_flip/endpoints=1000",
    "BenchmarkExtraMerged",
    "BenchmarkCapA",
    "BenchmarkCapB",
    "BenchmarkCapC",
    "BenchmarkDroppedByCap",
    "BenchmarkPipeA",
    "BenchmarkPipeB",
]

STUB_BINARY = '''#!/usr/bin/env python3
import re
import sys

NAMES = __NAMES__
pattern = ""
for arg in sys.argv[1:]:
    if arg.startswith("-test.bench="):
        pattern = arg[len("-test.bench="):]
pattern = pattern.removeprefix("^").removesuffix("$")
parts = pattern.split("/")
for name in NAMES:
    name_parts = name.split("/")
    if len(parts) > len(name_parts):
        continue
    if all(re.fullmatch(pat, part)
           for pat, part in zip(parts, name_parts)):
        print(f"{name}-1  1000000  120 ns/op  64 B/op  1 allocs/op")
'''.replace('__NAMES__', repr(BENCH_NAMES))

STUB_GO = '''#!/usr/bin/env python3
import os
import stat
import sys

args = sys.argv[1:]
if args[:1] == ["version"]:
    print("go version go0.0.0-stub linux/amd64")
    sys.exit(0)
if args[:2] == ["test", "-c"]:
    out = args[args.index("-o") + 1]
    with open(out, "w", encoding="utf-8") as fh:
        fh.write(STUB_BINARY)
    os.chmod(out, os.stat(out).st_mode | stat.S_IXUSR)
    sys.exit(0)
sys.exit(0)
'''


def _write_executable(path, text):
    with open(path, "w", encoding="utf-8") as fh:
        fh.write(text)
    os.chmod(path, os.stat(path).st_mode | stat.S_IXUSR)


class TestBenchGateShellWiring(unittest.TestCase):
    def run_gate(self, extra_selection):
        tmp = tempfile.mkdtemp(prefix="bench-gate-sh-")
        self.addCleanup(lambda: subprocess.run(
            ["rm", "-rf", tmp], check=False))
        stub_bin = os.path.join(tmp, "bin")
        os.makedirs(stub_bin)
        _write_executable(
            os.path.join(stub_bin, "go"),
            "#!/usr/bin/env python3\nSTUB_BINARY = {!r}\n{}".format(STUB_BINARY, STUB_GO))
        base = os.path.join(tmp, "base")
        pr = os.path.join(tmp, "pr")
        out = os.path.join(tmp, "out")
        os.makedirs(base)
        os.makedirs(pr)
        env = dict(os.environ)
        env.update({
            "PATH": stub_bin + os.pathsep + env["PATH"],
            "ROUNDS": "2",
            "WARMUP_ROUNDS": "0",
            "MIN_SAMPLES": "2",
            "BENCHTIME": "1ms",
            "TAIL": "0",
            "PROFILE": "0",
            "ESCAPE": "0",
            "MODE": "ab",
            "CLAIM": "0",
            "EXTRA_SELECTION": extra_selection,
        })
        proc = subprocess.run(
            ["bash", SCRIPT, base, pr, out],
            capture_output=True, text=True, env=env, timeout=300,
            check=False)
        summary = ""
        summary_path = os.path.join(out, "summary.md")
        if os.path.exists(summary_path):
            with open(summary_path, encoding="utf-8") as fh:
                summary = fh.read()
        return proc, summary

    def test_core_package_extra_merges_and_runs(self):
        proc, summary = self.run_gate(
            "pkg/kvcache/kvblock|BenchmarkExtraMerged")
        self.assertIn("1 requested, 1 added", proc.stdout)
        self.assertIn("BenchmarkExtraMerged", summary)
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)

    def test_cap_dropped_entry_fails_checker(self):
        proc, summary = self.run_gate(
            "pkg/a|BenchmarkCapA pkg/b|BenchmarkCapB "
            "pkg/c|BenchmarkCapC pkg/d|BenchmarkDroppedByCap")
        self.assertIn("4 requested, 3 added", proc.stdout)
        self.assertIn("BenchmarkDroppedByCap", summary)
        self.assertIn("NONE", summary)
        self.assertNotEqual(proc.returncode, 0)

    def test_core_merge_counts_toward_cap(self):
        # Pins current semantics: a merged core entry still counts
        # toward cap 3, so the third new package is dropped and
        # the checker fails on it.
        proc, summary = self.run_gate(
            "pkg/kvcache/kvblock|BenchmarkExtraMerged "
            "pkg/a|BenchmarkCapA pkg/b|BenchmarkCapB "
            "pkg/c|BenchmarkCapC")
        self.assertIn("4 requested, 3 added", proc.stdout)
        self.assertIn("BenchmarkCapC", summary)
        self.assertNotEqual(proc.returncode, 0)

    def test_pipe_alternation_regex_runs_both_benches(self):
        proc, summary = self.run_gate("pkg/x|Benchmark(PipeA|PipeB)")
        self.assertIn("BenchmarkPipeA", summary)
        self.assertIn("BenchmarkPipeB", summary)
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)


if __name__ == "__main__":
    unittest.main()
