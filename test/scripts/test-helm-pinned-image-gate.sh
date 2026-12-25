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

# Renders the charts with router.requirePinnedImages on and off and asserts
# which image references the gate accepts. No cluster is needed.

set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
standalone="$root/config/charts/llm-d-router-standalone"
gateway="$root/config/charts/llm-d-router-gateway"
linked="$root/config/charts/llm-d-router-linked"
digest="sha256:$(printf 'a%.0s' {1..64})"
helm="${HELM:-helm}"
failures=0

for chart in "$standalone" "$gateway" "$linked"; do
  "$helm" dependency build "$chart" >/dev/null
done

# render <chart> [helm --set args...]; stdout is the render or the error.
render() {
  local chart="$1"
  shift
  "$helm" template rel "$chart" \
    --set router.modelServers.matchLabels.app=vllm "$@" 2>&1
}

expect_ok() {
  local name="$1" chart="$2" needle="$3"
  shift 3
  local out
  if ! out="$(render "$chart" "$@")"; then
    echo "FAIL $name: render failed: $out"
    failures=$((failures + 1))
  elif [[ "$out" != *"$needle"* ]]; then
    echo "FAIL $name: render lacks '$needle'"
    failures=$((failures + 1))
  else
    echo "ok $name"
  fi
}

expect_fail() {
  local name="$1" chart="$2" needle="$3"
  shift 3
  local out
  if out="$(render "$chart" "$@")"; then
    echo "FAIL $name: render succeeded, expected failure naming '$needle'"
    failures=$((failures + 1))
  elif [[ "$out" != *"$needle"* ]]; then
    echo "FAIL $name: error does not name '$needle': $out"
    failures=$((failures + 1))
  else
    echo "ok $name"
  fi
}

gate=(--set router.requirePinnedImages=true)

# Gate off: the mutable default renders as before.
expect_ok gate-off-defaults "$standalone" \
  "image: ghcr.io/llm-d/llm-d-router-endpoint-picker:main"

# Gate on with defaults fails in every chart, naming the deployed image.
expect_fail gate-on-standalone "$standalone" "router.epp.image is not pinned" "${gate[@]}"
expect_fail gate-on-gateway "$gateway" "router.epp.image is not pinned" "${gate[@]}"
expect_fail gate-on-linked "$linked" "router.linked.image is not pinned" "${gate[@]}"

# A version tag passes, with or without the v prefix or a prerelease suffix.
expect_ok version-tag "$standalone" "llm-d-router-endpoint-picker:v1.2.3" \
  "${gate[@]}" --set router.epp.image.tag=v1.2.3
expect_ok version-tag-no-v "$standalone" "llm-d-router-endpoint-picker:1.2.3" \
  "${gate[@]}" --set router.epp.image.tag=1.2.3
expect_ok prerelease-tag "$standalone" "llm-d-router-endpoint-picker:v1.2.3-rc.1" \
  "${gate[@]}" --set router.epp.image.tag=v1.2.3-rc.1
expect_ok linked-version-tag "$linked" "llm-d-router:v1.2.3" \
  "${gate[@]}" --set router.linked.image.tag=v1.2.3

# A digest passes even when the tag stays mutable, and renders by digest.
expect_ok digest "$standalone" "llm-d-router-endpoint-picker@$digest" \
  "${gate[@]}" --set "router.epp.image.digest=$digest"

# A sha512 digest passes at its full 128 hex characters.
digest512="sha512:$(printf 'a%.0s' {1..128})"
expect_ok digest-sha512 "$standalone" "llm-d-router-endpoint-picker@$digest512" \
  "${gate[@]}" --set "router.epp.image.digest=$digest512"

# Malformed digests fail. Only sha256 (64 hex) and sha512 (128 hex) pass:
# other algorithms, algorithm suffixes and other lengths fail even though
# the render helper's algo:value grammar would accept them.
expect_fail digest-short "$standalone" "router.epp.image.digest" \
  "${gate[@]}" --set router.epp.image.digest=sha256:xyz
expect_fail digest-uppercase "$standalone" "64 lowercase hex" \
  "${gate[@]}" --set "router.epp.image.digest=sha256:$(printf 'A%.0s' {1..64})"
expect_fail digest-sha256-63 "$standalone" "router.epp.image.digest" \
  "${gate[@]}" --set "router.epp.image.digest=sha256:$(printf 'a%.0s' {1..63})"
expect_fail digest-sha256-65 "$standalone" "router.epp.image.digest" \
  "${gate[@]}" --set "router.epp.image.digest=sha256:$(printf 'a%.0s' {1..65})"
expect_fail digest-sha512-nonhex "$standalone" "router.epp.image.digest" \
  "${gate[@]}" --set router.epp.image.digest=sha512:xyz
expect_fail digest-sha512-short "$standalone" "router.epp.image.digest" \
  "${gate[@]}" --set "router.epp.image.digest=sha512:$(printf 'a%.0s' {1..127})"
expect_fail digest-sha512-padded "$standalone" "router.epp.image.digest" \
  "${gate[@]}" --set "router.epp.image.digest=${digest512}=="
expect_fail digest-md5 "$standalone" "router.epp.image.digest" \
  "${gate[@]}" --set router.epp.image.digest=md5:1
expect_fail digest-sha384 "$standalone" "router.epp.image.digest" \
  "${gate[@]}" --set "router.epp.image.digest=sha384:$(printf 'a%.0s' {1..96})"
expect_fail digest-algo-suffix "$standalone" "router.epp.image.digest" \
  "${gate[@]}" --set "router.epp.image.digest=sha256+foo:$(printf 'a%.0s' {1..64})"

# Mutable or partial tags fail; there is no denylist, they miss the pattern.
for tag in "" latest edge dev nightly v1 1.2 main-20261225 MAIN; do
  expect_fail "tag-${tag:-empty}" "$standalone" "router.epp.image is not pinned" \
    "${gate[@]}" --set-string "router.epp.image.tag=$tag"
done

# The coordinator image is gated only when the coordinator is enabled.
coord=(--set router.coordinator.enabled=true --set router.proxy.mode=service
  --set router.proxy.failOpen=false --set router.callerAuth.secretName=caller-auth
  --set 'router.epp.flags.allow-experimental-plugins=true')
expect_fail coordinator-unpinned "$standalone" "router.coordinator.image is not pinned" \
  "${gate[@]}" --set router.epp.image.tag=v1.2.3 "${coord[@]}"
expect_ok coordinator-pinned "$standalone" "llm-d-router-coordinator:v1.2.3" \
  "${gate[@]}" --set router.epp.image.tag=v1.2.3 "${coord[@]}" \
  --set router.coordinator.image.tag=v1.2.3
expect_ok coordinator-disabled "$standalone" "llm-d-router-endpoint-picker:v1.2.3" \
  "${gate[@]}" --set router.epp.image.tag=v1.2.3

# Values must not redirect the gate to an image the chart does not deploy.
# An injected router.linked.image block does not make the standalone or
# gateway chart deploy the linked image, so the EPP image is still checked.
expect_fail linked-block-standalone "$standalone" "router.epp.image is not pinned" \
  "${gate[@]}" --set router.linked.image.tag=v1.2.3
expect_fail linked-block-gateway "$gateway" "router.epp.image is not pinned" \
  "${gate[@]}" --set router.linked.image.tag=v1.2.3
# router.chartKind is a values marker, so setting it to linked must not skip
# the coordinator check in a chart that deploys the coordinator. The extra
# values are the ones that marker makes the coordinator validation require.
coord_spoof=("${coord[@]}" --set router.chartKind=linked
  --set router.coordinator.config.gateway.address=http://my-gateway
  --set router.inferencePool.failureMode=FailClose
  --set router.coordinator.secureServing=false)
expect_fail chartkind-spoof-standalone "$standalone" \
  "router.coordinator.image is not pinned" \
  "${gate[@]}" --set router.epp.image.tag=v1.2.3 "${coord_spoof[@]}"
expect_fail chartkind-spoof-gateway "$gateway" \
  "router.coordinator.image is not pinned" \
  "${gate[@]}" --set router.epp.image.tag=v1.2.3 "${coord_spoof[@]}" \
  --set httpRoute.create=true
# The linked chart checks its own image even when chartKind says otherwise.
expect_fail chartkind-spoof-linked "$linked" "router.linked.image is not pinned" \
  "${gate[@]}" --set router.chartKind=standalone --set router.epp.image.tag=v1.2.3

# A non-boolean gate value fails instead of being read as truthy or falsy.
expect_fail gate-non-bool "$standalone" "router.requirePinnedImages must be a boolean" \
  --set-string router.requirePinnedImages=yes

if ((failures > 0)); then
  echo "$failures case(s) failed"
  exit 1
fi
echo "all pinned-image gate cases passed"
