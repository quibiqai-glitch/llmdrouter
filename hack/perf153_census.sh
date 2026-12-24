#!/usr/bin/env bash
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
