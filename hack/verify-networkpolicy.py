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

"""Render matrix for the p2p NetworkPolicy in the three charts.
Usage: HELM=/path/to/helm python3 hack/verify-networkpolicy.py (needs PyYAML).
Each case checks the exact policy count, any-source and proxy-scoped ports,
and the peer rule."""

import os
import shutil
import subprocess
import sys
import tempfile

import yaml

ROOT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..")
HELM = os.environ.get("HELM", os.path.join(ROOT, "bin", "helm"))
BASE = ["--set", "router.modelServers.matchLabels.app=x"]
P2P = ["--set", "router.epp.crossReplica.enabled=true",
       "--set", "router.epp.crossReplica.type=p2p"]
NP = "router.epp.crossReplica.p2p.networkPolicy"
EXTRA = '[{"from":[{"podSelector":{"matchLabels":{"app":"caller"}}}],'
EXTRA += '"ports":[{"protocol":"TCP","port":8080}]}]'
PER_ROLE = ["--set", "router.inferencePool.create=false",
            "--set", "router.proxy.mode=service",
            "--set", "router.proxy.failOpen=false",
            "--set", "router.coordinator.enabled=true",
            "--set", "router.callerAuth.secretName=caller-auth",
            "--set", "router.coordinator.eppTopology=perRole",
            "--set", "router.coordinator.roles.encode.enabled=true"]

# (name, chart, args, policies, any-source ports, proxy-scoped ports)
CASES = []
for chart in ("linked", "gateway", "standalone"):
    CASES += [(f"{chart}-off", chart, [], 0, set(), set()),
              (f"{chart}-optout", chart, P2P + ["--set", f"{NP}.enabled=false"], 0, set(), set())]
CASES += [
    ("linked-p2p", "linked", P2P, 1, {8080, 9090}, set()),
    ("gateway-p2p", "gateway", P2P, 1, {9002, 9003, 9090}, set()),
    ("standalone-p2p", "standalone", P2P, 1, {8081, 19001, 9090}, {9002, 9003}),
    ("linked-legacy-off", "linked", P2P + ["--set", "router.linked.networkPolicy.enabled=false"], 0, set(), set()),
    ("linked-legacy-extra", "linked", P2P + ["--set-json", f"router.linked.networkPolicy.extraIngress={EXTRA}"], 1, {8080, 9090}, set()),
    ("linked-new-off-over-legacy", "linked", P2P + ["--set", f"{NP}.enabled=false", "--set", "router.linked.networkPolicy.enabled=true"], 0, set(), set()),
    ("linked-new-extra-over-legacy", "linked", P2P + ["--set-json", f"{NP}.extraIngress={EXTRA}", "--set-json", 'router.linked.networkPolicy.extraIngress=[{"ports":[{"port":1}]}]'], 1, {8080, 9090}, set()),
    ("linked-app-ports-false", "linked", P2P + ["--set", f"{NP}.appPortsFromAnySource=false", "--set-json", f"{NP}.extraIngress={EXTRA}"], 1, set(), set()),
    ("gateway-app-ports-false", "gateway", P2P + ["--set", f"{NP}.appPortsFromAnySource=false"], 1, set(), set()),
    ("standalone-app-ports-false", "standalone", P2P + ["--set", f"{NP}.appPortsFromAnySource=false"], 1, {8081, 19001, 9090}, {9002, 9003}),
    ("standalone-app-ports-true", "standalone", P2P + ["--set", f"{NP}.appPortsFromAnySource=true"], 1, {8081, 19001, 9002, 9003, 9090}, set()),
    ("standalone-agentgateway", "standalone", P2P + ["--set", "router.proxy.proxyType=agentgateway", "--set", "router.inferencePool.create=false"], 1, {8081, 15020, 15021, 9090}, {9002, 9003}),
    ("standalone-proxy-service", "standalone", P2P + ["--set", "router.proxy.mode=service"], 1, {9090}, {9002, 9003}),
    ("standalone-per-role", "standalone", P2P + PER_ROLE, 3, {9090}, {9002, 9003}),
    ("standalone-redis", "standalone", ["--set", "router.epp.crossReplica.enabled=true", "--set", "router.epp.crossReplica.redis.address=r:6379"], 0, set(), set()),
]


def render(chart, args, release="rel"):
    path = os.path.join(ROOT, "config", "charts", f"llm-d-router-{chart}")
    out = subprocess.run([HELM, "template", release, path] + BASE + args,
                         check=False, capture_output=True, text=True)
    if out.returncode:
        raise AssertionError(f"{chart} {args}: {out.stderr.strip()}")
    docs = [d for d in yaml.safe_load_all(out.stdout) if d]
    return out.stdout, [d for d in docs if d["kind"] == "NetworkPolicy"]


def check(name, chart, args, count, any_ports, scoped_ports):
    text, policies = render(chart, args)
    assert len(policies) == count, f"{name}: {len(policies)} policies, want {count}"
    for policy in policies:
        spec = policy["spec"]
        assert spec["policyTypes"] == ["Ingress"] and "egress" not in spec, name
        rules = spec["ingress"]
        got_any = {p["port"] for r in rules if "from" not in r for p in r["ports"]}
        scoped = [r for r in rules if r.get("from") and
                  "llm-d-router-proxy" in str(r["from"])]
        got_scoped = {p["port"] for r in scoped for p in r["ports"]}
        assert got_any == any_ports, f"{name}: any {got_any} != {any_ports}"
        assert got_scoped == scoped_ports, f"{name}: scoped {got_scoped} != {scoped_ports}"
        peer = [r for r in rules if [p["port"] for p in r.get("ports", [])] == [9005]]
        assert len(peer) == 1, f"{name}: peer rules {peer}"
        assert peer[0]["from"][0]["podSelector"]["matchLabels"] == \
            spec["podSelector"]["matchLabels"], f"{name}: peer selector"
    if count:
        assert text.count("# The p2p port has no encryption") == count, name
    print(f"ok {name}")


def notes(chart, args):
    """Render NOTES.txt through a test ConfigMap, as verify-cross-replica does."""
    src = os.path.join(ROOT, "config", "charts", f"llm-d-router-{chart}")
    with tempfile.TemporaryDirectory() as tmp:
        dst = os.path.join(tmp, "chart")
        shutil.copytree(src, dst)
        with open(os.path.join(dst, "templates", "test-notes.yaml"), "w") as f:
            f.write('apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: test-notes\n'
                    'data:\n  notes: |\n{{ include "llm-d-router.crossReplica.notes" . | indent 4 }}\n')
        out = subprocess.run([HELM, "template", "rel", dst, "--show-only",
                              "templates/test-notes.yaml"] + BASE + args,
                             check=False, capture_output=True, text=True)
        assert out.returncode == 0, out.stderr
        return yaml.safe_load(out.stdout)["data"]["notes"]


def main():
    for chart in ("linked", "gateway", "standalone"):
        subprocess.run([HELM, "dependency", "build",
                        os.path.join(ROOT, "config", "charts", f"llm-d-router-{chart}")],
                       check=True, capture_output=True)
    for case in CASES:
        check(*case)
    # extraIngress is appended verbatim; the legacy rule must not leak through.
    _, policies = render("linked", P2P + ["--set-json", f"{NP}.extraIngress={EXTRA}",
                                          "--set-json", 'router.linked.networkPolicy.extraIngress=[{"ports":[{"port":1}]}]'])
    ports = {p["port"] for r in policies[0]["spec"]["ingress"] for p in r.get("ports", [])}
    assert 1 not in ports and 8080 in ports, ports
    # A non-list extraIngress fails the render instead of rendering verbatim.
    path = os.path.join(ROOT, "config", "charts", "llm-d-router-gateway")
    out = subprocess.run([HELM, "template", "rel", path] + BASE + P2P +
                         ["--set", f"{NP}.extraIngress=oops"], check=False, capture_output=True, text=True)
    assert out.returncode and "must be a list of ingress rules" in out.stderr, out.stderr
    print("ok invalid-extra-ingress")
    # Two releases in one namespace select only their own pods and peers.
    seen = []
    for release in ("rel-a", "rel-b"):
        _, policies = render("standalone", P2P, release)
        seen.append(policies[0]["spec"]["podSelector"]["matchLabels"])
    assert seen[0] != seen[1] and all(release in str(labels)
                                      for release, labels in zip(("rel-a", "rel-b"), seen)), seen
    print("ok multi-release")
    assert "reachable from no source" in notes("gateway", P2P + ["--set", f"{NP}.appPortsFromAnySource=false"])
    assert "disabled by value" in notes("standalone", P2P + ["--set", f"{NP}.enabled=false"])
    assert "deprecated" in notes("linked", P2P + ["--set", "router.linked.networkPolicy.enabled=true"])
    print("ok notes")
    print(f"PASS {len(CASES) + 3} cases")


if __name__ == "__main__":
    sys.exit(main())
