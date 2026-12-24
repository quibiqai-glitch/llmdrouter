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

"""Hard-limit A/B for the GOMEMLIMIT clamp (gomem item, gates E5/E6).

Same pd-sidecar binary, two arms differing only in RUNTIMEBUDGET_MODE:
enforce (clamp to 90% of cgroup memory.max) vs off (operator limit kept,
here GOMEMLIMIT = 100% of the docker --memory limit, as the chart wires
EPP). ABBA order on one host. This is the exact-patch test the pack
lacked: prior docker evidence used a reimplementation (F8).

Gate (pre-registered in GOAL.md E5/E6): enforce arm OOMKilled 0, only
200 codes, memory.events oom_kill=0; off arm is the control and is
reported, not gated (if it survives, the thesis weakens, not the CI).
Needs docker (GitHub-hosted runners have it; this dev VM does not).
--self-test exercises the verdict logic without docker.
"""

import argparse
import concurrent.futures
import http.client
import http.server
import json
import statistics
import subprocess
import sys
import threading
import time

LIMIT = 512 * 1024 * 1024
BODY = 6 * 1024 * 1024
CONC = 32


def verdict(arms):
    """arms: list of dicts with mode/oom_killed/codes/events. Returns
    (ok, reasons). Only the enforce arm gates."""
    reasons = []
    enf = [a for a in arms if a["mode"] == "enforce"]
    if not enf:
        return False, ["no enforce arm ran"]
    for a in enf:
        if a["oom_killed"]:
            reasons.append(f"enforce rep{a['rep']} OOMKilled")
        bad = {c: n for c, n in a["codes"].items() if c != "200"}
        if bad or not a["codes"].get("200"):
            reasons.append(f"enforce rep{a['rep']} codes={a['codes']}")
        if a.get("events", {}).get("oom_kill", 0):
            reasons.append(f"enforce rep{a['rep']} oom_kill>0")
    return not reasons, reasons


class Backend(http.server.BaseHTTPRequestHandler):
    delay = 0.8

    def do_POST(self):
        n = int(self.headers.get("Content-Length", 0))
        body = self.rfile.read(n)  # hold the body like a prefill stage
        time.sleep(self.delay)
        out = json.dumps({"choices": [{"message": {"content": "ok"}}],
                          "echo_bytes": len(body)}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(out)))
        self.end_headers()
        self.wfile.write(out)

    def log_message(self, *a):
        pass


def loadgen(port, backend_port, seconds):
    body = json.dumps({"model": "m", "messages": [
        {"role": "user", "content": "x" * BODY}]}).encode()
    codes, lat = {}, []
    lock = threading.Lock()
    deadline = time.time() + seconds

    def one():
        while time.time() < deadline:
            t0 = time.time()
            try:
                c = http.client.HTTPConnection("127.0.0.1", port, timeout=30)
                c.request("POST", "/v1/chat/completions", body,
                          {"Content-Type": "application/json",
                           "x-llm-d-prefiller-host-port":
                               f"127.0.0.1:{backend_port}"})
                r = c.getresponse()
                r.read()
                code = str(r.status)
                c.close()
            except (OSError, http.client.HTTPException):
                code = "conn-error"
                time.sleep(0.05)
            with lock:
                codes[code] = codes.get(code, 0) + 1
                if code == "200":
                    lat.append(time.time() - t0)

    with concurrent.futures.ThreadPoolExecutor(CONC) as ex:
        list(ex.map(lambda _: one(), range(CONC)))
    lat.sort()
    def pct(p):
        return round(lat[min(len(lat) - 1, int(p * len(lat)))], 3) if lat else None
    return codes, pct(0.50), pct(0.95)


def docker(*args, **kw):
    return subprocess.run(["docker", *args], capture_output=True,
                          text=True, check=False, **kw)


def run_arm(binary, mode, rep, seconds):
    name = f"gomem-{mode}-{rep}"
    docker("rm", "-f", name)
    r = docker("run", "-d", "--name", name, "--network", "host",
               "--memory=512m", "--memory-swap=512m",
               "-e", f"GOMEMLIMIT={LIMIT}", "-e", "GOMAXPROCS=2",
               "-e", "GODEBUG=gctrace=1",
               "-e", f"RUNTIMEBUDGET_MODE={mode}",
               "-v", f"{binary}:/pd-sidecar:ro",
               "--entrypoint", "/pd-sidecar", "alpine:3.20",
               "--port=18080", "--model-server-port=18081",
               "--secure-serving=false")
    if r.returncode:
        raise RuntimeError(f"docker run failed: {r.stderr}")
    time.sleep(2)
    codes, p50, p95 = loadgen(18080, 18081, seconds)
    peak = events = None
    ex = docker("exec", name, "sh", "-c",
                "cat /sys/fs/cgroup/memory.peak; cat /sys/fs/cgroup/memory.events")
    if ex.returncode == 0:
        lines = ex.stdout.splitlines()
        peak = int(lines[0])
        events = {k: int(v) for k, v in
                  (ln.split() for ln in lines[1:] if ln.split())}
    insp = json.loads(docker("inspect", name).stdout)[0]["State"]
    logs = docker("logs", name).stdout + docker("logs", name).stderr
    docker("rm", "-f", name)
    return {"mode": mode, "rep": rep, "oom_killed": insp["OOMKilled"],
            "exit": insp["ExitCode"], "codes": codes, "p50_s": p50,
            "p95_s": p95, "memory_peak": peak, "events": events or {},
            "gc_lines": logs.count("gc "),
            "clamp_line": next((ln for ln in logs.splitlines()
                                if "runtimebudget" in ln), None)}


def self_test():
    good = [{"mode": "enforce", "rep": 0, "oom_killed": False,
             "codes": {"200": 790}, "events": {"oom_kill": 0}},
            {"mode": "off", "rep": 0, "oom_killed": True,
             "codes": {"conn-error": 32}, "events": {}}]
    ok, _ = verdict(good)
    assert ok
    bad = [dict(good[0], oom_killed=True)]
    ok, reasons = verdict(bad)
    assert not ok and reasons
    print("self-test PASS")
    return 0


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--binary", help="pd-sidecar binary (static, CGO off)")
    ap.add_argument("--reps", type=int, default=2, help="reps per arm")
    ap.add_argument("--seconds", type=int, default=40, help="load s/arm")
    ap.add_argument("--out", default="gomem-hardlimit.json")
    ap.add_argument("--self-test", action="store_true")
    a = ap.parse_args()
    if a.self_test:
        return self_test()
    if not a.binary:
        ap.error("--binary required")
    backend = http.server.ThreadingHTTPServer(("127.0.0.1", 18081), Backend)
    threading.Thread(target=backend.serve_forever, daemon=True).start()
    order = []
    for rep in range(a.reps):  # ABBA across reps
        pair = [("off", rep), ("enforce", rep)]
        order += pair if rep % 2 == 0 else pair[::-1]
    arms = [run_arm(a.binary, mode, rep, a.seconds) for mode, rep in order]
    ok, reasons = verdict(arms)
    result = {"limit_bytes": LIMIT, "body_bytes": BODY, "conc": CONC,
              "arms": arms, "gate_pass": ok, "gate_reasons": reasons,
              "control_oomkilled": [x["oom_killed"] for x in arms
                                    if x["mode"] == "off"]}
    with open(a.out, "w") as f:
        json.dump(result, f, indent=2)
    for x in arms:
        print(x["mode"], x["rep"], "OOMKilled=", x["oom_killed"],
              "codes=", x["codes"], "p95=", x["p95_s"],
              "peak=", x["memory_peak"], "gc=", x["gc_lines"],
              "|", x["clamp_line"])
    print("GATE", "PASS" if ok else f"FAIL {reasons}")
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
