#!/usr/bin/env bash
# scripts/otlp-test.sh — send the traces of a service to a real OpenTelemetry
# collector and find them in its output (`make otlp-test`; CI runs it too).
#
# Starts the collector pinned below in Docker, on a free local port, with an
# OTLP/HTTP receiver and a file exporter, runs services/e2e/tracing against it
# and removes it. The test for a collector that is down needs no Docker and is
# part of the normal tests (drivers/otlp, TestCollectorOutageDoesNotSlowRequests).
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
# shellcheck source=../tools/versions.env
. tools/versions.env
export GOTOOLCHAIN="${GOTOOLCHAIN:-go$GO_VERSION}"

IMAGE="otel/opentelemetry-collector:0.167.0@sha256:5aa3a4501ec3748a48ec7bc1558ce8803d8250f3f859cd8fbc789f3f771dac83"
CONFIG='
receivers: {otlp: {protocols: {http: {endpoint: "0.0.0.0:4318"}}}}
exporters: {file: {path: /out/traces.json, flush_interval: 100ms}}
service:
  telemetry: {metrics: {level: none}}
  pipelines: {traces: {receivers: [otlp], exporters: [file]}}
'

out="$(mktemp -d)"
id=""
cleanup() {
	[ -z "$id" ] || docker rm -f "$id" >/dev/null
	rm -rf "$out"
}
trap cleanup EXIT

# As the caller, so that the file is readable here; :z is for SELinux hosts.
id="$(docker run -d --user "$(id -u):$(id -g)" -p 127.0.0.1::4318 -v "$out:/out:z" \
	-e COLLECTOR_CONFIG="$CONFIG" "$IMAGE" --config=env:COLLECTOR_CONFIG)"
addr="$(docker port "$id" 4318/tcp | head -1)"

ready=""
for _ in $(seq 60); do
	if curl -fsS -o /dev/null -X POST -H 'Content-Type: application/json' -d '{}' "http://$addr/v1/traces" 2>/dev/null; then
		ready=1
		break
	fi
	sleep 0.5
done
[ -n "$ready" ] || { echo "the collector did not start:"; docker logs "$id"; exit 1; }

echo "collector: $IMAGE"
if ! TEST_OTLP_ENDPOINT="http://$addr" TEST_OTLP_FILE="$out/traces.json" \
	go test -race -count=1 -v -run TestSpansReachARealCollector ./services/e2e/tracing; then
	docker logs "$id"
	exit 1
fi
