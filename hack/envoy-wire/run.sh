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
#
# Wire proof through a real Envoy with failure_mode_allow: a reachable
# processor error must be answered directly with the backend untouched,
# while a stream error (control) fails open to the backend.
set -euo pipefail
cd "$(dirname "$0")/../.."

ENVOY_IMAGE="${ENVOY_IMAGE:-docker.io/envoyproxy/envoy:distroless-v1.40.2}"
WORK="$(mktemp -d)"
cleanup() {
  docker rm -f envoy-wire >/dev/null 2>&1 || true
  kill "${HARNESS_PID:-}" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT

go build -o "$WORK/envoy-wire" ./hack/envoy-wire/
"$WORK/envoy-wire" >"$WORK/harness.log" 2>&1 &
HARNESS_PID=$!

docker run -d --name envoy-wire --network host \
  -v "$PWD/hack/envoy-wire/envoy.yaml:/etc/envoy/envoy.yaml:ro" \
  "$ENVOY_IMAGE" -c /etc/envoy/envoy.yaml --log-level warning

for _ in $(seq 1 60); do
  curl -sf http://127.0.0.1:19000/ready >/dev/null 2>&1 && break
  sleep 1
done
curl -sf http://127.0.0.1:19000/ready >/dev/null

hits() { curl -sf http://127.0.0.1:18080/hits; }
check() { # mode want_status want_hits_delta
  local before after status
  before="$(hits)"
  status="$(curl -s -o "$WORK/body" -w '%{http_code}' -H "x-wire-mode: $1" http://127.0.0.1:10000/v1/chat/completions)"
  after="$(hits)"
  echo "mode=$1 status=$status backend_hits_delta=$((after - before)) body=$(head -c 200 "$WORK/body")"
  [ "$status" = "$2" ] && [ "$((after - before))" = "$3" ] || {
    echo "FAIL mode=$1 want status=$2 hits_delta=$3"
    docker logs envoy-wire 2>&1 | tail -30
    cat "$WORK/harness.log"
    exit 1
  }
}

check error 500 0
check rate-limit 429 0
check stream-error 200 1
echo "envoy wire proof PASS: reachable errors answered directly, stream error fails open"
