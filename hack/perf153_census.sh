#!/usr/bin/env bash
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
# In-repo census for 15.3 trusted-caller bounds: who configures it, what skew
# values appear, and where keys are constructed. Prevalence in deployments is
# NOT measurable here (opt-in, no telemetry); this bounds in-tree evidence only.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

echo "== trustedCallerAuth config sites (non-test) =="
grep -rn "trustedCallerAuth\|TrustedCallerAuth" --include='*.go' --include='*.yaml' \
  pkg/ apix/ config/ cmd/ 2>/dev/null | grep -v '_test\.go' || true
echo
echo "== maxClockSkew values in tree =="
grep -rhoE "maxClockSkew: *[0-9]+[a-z]+" --include='*.yaml' --include='*.go' . 2>/dev/null | sort | uniq -c || true
grep -rn "MaxClockSkew\|maxSkew" --include='*.go' pkg/epp/config/loader/ apix/ | head -20 || true
echo
echo "== key construction sites =="
grep -rn "NewTrustedCallerAuth\|ResolveTrustedCallerKeys" --include='*.go' pkg/ cmd/ internal/ 2>/dev/null | grep -v '_test\.go' || true
echo
echo "== caps in tree =="
grep -rn "MaxTrustedCallerAuthKeys\|MaxTrustedCallerAuthMaxSkew" --include='*.go' pkg/ || true
