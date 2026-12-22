#!/usr/bin/env bash
# Measures saas-core's staging stack: latency, throughput, memory and CPU per container, start-up
# time, image size and code size. Run it once on the ORIGINAL services to get the baseline, then
# again with the rewritten services swapped in, on the same machine, and compare.
#
#   bash bench/saas-core/run.sh baseline            # original saas-core services
#   bash bench/saas-core/run.sh weft                # with the overlays in $OVERLAYS swapped in
#   bash bench/saas-core/run.sh compare             # results/baseline against results/weft
#
# Env:
#   SAAS_CORE   saas-core checkout (default ~/Projects/saas-core/core)
#   OVERLAYS    compose files that swap rewritten services in, space separated
#               (default: the saas-chat port overlay)
#   SCENARIOS   scenarios to run (default: all of bench/saas-core/scenarios/*.json)
#   REPEATS     times each scenario runs; the median run is what compare uses (default 3)
#   BENCH_CPUS  cpus per Go service container (default 1)
#   OUT         results directory (default ./bench-results)
#   SMOKE_ONLY=1  seed and check that every scenario request answers 2xx, then stop
#
# Needs Docker with Compose >= 2.24.4, Go and python3. Close other heavy programs first, and do
# not compare runs taken on different machines or with different BENCH_CPUS.
set -euo pipefail

MODE="${1:?usage: run.sh baseline|weft|compare}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WEFT_DIR="$(cd "$HERE/../.." && pwd)"
SAAS_CORE="${SAAS_CORE:-$HOME/Projects/saas-core/core}"
STAGING_DIR="$SAAS_CORE/infrastructure/staging"
BASE="$STAGING_DIR/docker-compose.staging.yml"
ENV_FILE="$STAGING_DIR/.env.staging"
OVERLAYS="${OVERLAYS:-$WEFT_DIR/ports/saas-chat/staging/docker-compose.weft.yml}"
REPEATS="${REPEATS:-3}"
OUT="${OUT:-$PWD/bench-results}"
export WEFT_DIR BENCH_CPUS="${BENCH_CPUS:-1}"
# Enough users that saturation does not run into the services' own per-user limits.
export BENCH_CUSTOMERS_PER_TENANT="${BENCH_CUSTOMERS_PER_TENANT:-50}"

die() { echo "run.sh: $*" >&2; exit 1; }
LOADGEN="$HERE/loadgen"
lg() { (cd "$LOADGEN" && GOWORK=off go run . "$@"); }

if [ "$MODE" = compare ]; then
  [ -d "$OUT/baseline" ] && [ -d "$OUT/weft" ] || die "need $OUT/baseline and $OUT/weft; run both modes first"
  lg compare -base "$OUT/baseline/scenarios" -new "$OUT/weft/scenarios"
  echo
  echo "resources (peak memory MiB / mean CPU %) per scenario and container:"
  python3 - "$OUT/baseline/resources.json" "$OUT/weft/resources.json" <<'PY'
import json, sys
a, b = (json.load(open(p)) for p in sys.argv[1:3])
print("| scenario | container | original MiB | rewrite MiB | original CPU% | rewrite CPU% |\n|---|---|---:|---:|---:|---:|")
for scen in sorted(set(a) & set(b)):
    for c in sorted(set(a[scen]) & set(b[scen])):
        x, y = a[scen][c], b[scen][c]
        print(f"| {scen} | {c} | {x['mem_peak_mib']} | {y['mem_peak_mib']} | {x['cpu_mean_pct']} | {y['cpu_mean_pct']} |")
PY
  exit 0
fi
[ "$MODE" = baseline ] || [ "$MODE" = weft ] || die "mode must be baseline, weft or compare"

command -v docker >/dev/null || die "docker is required"
command -v go >/dev/null || die "go is required"
command -v python3 >/dev/null || die "python3 is required"
[ -f "$BASE" ] || die "saas-core staging compose not found at $BASE (set SAAS_CORE)"
docker compose version --short | awk -F. '{ if ($1 < 2 || ($1 == 2 && $2 < 24)) exit 1 }' || die "Docker Compose >= 2.24.4 is required"

RUN="$OUT/$MODE"; mkdir -p "$RUN/scenarios"
# The load generator plays many client addresses; the edge must believe its X-Forwarded-For, or the
# gateway's per-address limit is what gets measured. Only this benchmark's copy of the file trusts it.
export BENCH_CADDYFILE="$RUN/Caddyfile"
awk '!done && /^\{/ { print; print "    servers {\n        trusted_proxies static private_ranges\n    }"; done=1; next } 1' \
  "$STAGING_DIR/Caddyfile" > "$BENCH_CADDYFILE"
grep -q trusted_proxies "$BENCH_CADDYFILE" || die "could not add trusted_proxies to the staging Caddyfile"
files=(-f "$BASE")
if [ "$MODE" = weft ]; then for o in $OVERLAYS; do [ -f "$o" ] || die "overlay not found: $o"; files+=(-f "$o"); done; fi
files+=(-f "$HERE/docker-compose.limits.yml")
compose() { docker compose "${files[@]}" --env-file "$ENV_FILE" "$@"; }

bash "$SAAS_CORE/scripts/staging_up.sh" --env-only
[ -f "$SAAS_CORE/infrastructure/certs/ca.crt" ] || bash "$SAAS_CORE/infrastructure/certs/generate-certs.sh"
chmod 644 "$SAAS_CORE"/infrastructure/certs/*.key "$SAAS_CORE"/infrastructure/certs/*.crt 2>/dev/null || true

echo "=== [$MODE] starting the stack with production memory limits"
compose down -v --remove-orphans >/dev/null 2>&1 || true
compose config --quiet
compose up -d --build

set -a; source "$ENV_FILE"; set +a
HTTP="${STAGING_CADDY_HTTP_PORT:-8088}"
for _ in $(seq 1 90); do
  [ "$(curl -s -o /dev/null -w '%{http_code}' "http://localhost:$HTTP/health" || true)" = 200 ] && break
  sleep 2
done
[ "$(curl -s -o /dev/null -w '%{http_code}' "http://localhost:$HTTP/health" || true)" = 200 ] || { compose ps; die "the gateway never became ready"; }

export STAGING_GATEWAY_URL="http://localhost:$HTTP"
export STAGING_MONGO_URI="mongodb://${MONGO_INITDB_ROOT_USERNAME:-staging_root}:${MONGO_INITDB_ROOT_PASSWORD}@localhost:${STAGING_MONGO_PORT:-27018}/?authSource=admin"
export STAGING_REDIS_URI="redis://:${REDIS_PASSWORD}@localhost:${STAGING_REDIS_PORT:-6381}/0"
export STAGING_CERTS_DIR="$SAAS_CORE/infrastructure/certs"

# Seed through saas-core's own e2e seeders, injected with -overlay so its tree stays untouched.
FX="$RUN/fixtures.json"
OV="$(mktemp)"; trap 'rm -f "$OV"; [ -z "${SAMPLER:-}" ] || kill "$SAMPLER" 2>/dev/null || true' EXIT
printf '{"Replace":{"%s":"%s"}}' "$SAAS_CORE/tests/e2e/bench_seed_test.go" "$HERE/seed/bench_seed_test.go" > "$OV"
echo "=== [$MODE] seeding"
(cd "$SAAS_CORE/tests/e2e" && BENCH_FIXTURES="$FX" go test -overlay "$OV" -count=1 -run TestBenchSeed -v . | tail -3)

SCEN="${SCENARIOS:-$(ls "$HERE"/scenarios/*.json)}"
echo "=== [$MODE] smoke: every request must answer 2xx before anything is measured"
for s in $SCEN; do lg smoke -fixtures "$FX" -scenario "$s" || die "fix $s first"; done
[ "${SMOKE_ONLY:-0}" = 1 ] && { echo "smoke ok"; compose down -v --remove-orphans >/dev/null 2>&1; exit 0; }

: > "$RUN/stats.csv"; : > "$RUN/windows.csv"
python3 "$HERE/sampler.py" "$RUN/stats.csv" staging-saas & SAMPLER=$!
sleep 5   # idle samples before any load

for s in $SCEN; do
  name="$(basename "$s" .json)"
  for i in $(seq 1 "$REPEATS"); do
    echo "=== [$MODE] $name run $i/$REPEATS"
    t0=$(date +%s.%N)
    lg run -fixtures "$FX" -scenario "$s" -label "$MODE" -out "$RUN/scenarios/runs/$i"
    t1=$(date +%s.%N)
    echo "$name,$t0,$t1" >> "$RUN/windows.csv"
    sleep 5
  done
  # the median run by p95 is the one compare reads
  python3 - "$RUN/scenarios" "$name" "$REPEATS" <<'PY'
import json, shutil, sys
d, name, n = sys.argv[1], sys.argv[2], int(sys.argv[3])
runs = sorted(((json.load(open(f"{d}/runs/{i}/{name}.json"))["latency_ms"]["P95"], i) for i in range(1, n + 1)))
shutil.copy(f"{d}/runs/{runs[len(runs)//2][1]}/{name}.json", f"{d}/{name}.json")
PY
done
kill "$SAMPLER" 2>/dev/null || true; SAMPLER=
python3 "$HERE/summarize.py" "$RUN/stats.csv" "$RUN/windows.csv" > "$RUN/resources.json"

echo "=== [$MODE] start-up time after docker restart"
python3 "$HERE/startup.py" "$FX" 3 > "$RUN/startup.json" || echo "startup.py failed; see above"

echo "=== [$MODE] image sizes"
compose images --format json > "$RUN/images.json" 2>/dev/null || compose images > "$RUN/images.txt"

bash "$HERE/static.sh" "$RUN/code-size.md" || true
{
  echo "mode: $MODE"; echo "date: $(date -u +%FT%TZ)"
  echo "host: $(uname -srm), $(nproc) cpus, $(awk '/MemTotal/ {printf "%.1f GiB", $2/1048576}' /proc/meminfo)"
  echo "docker: $(docker version --format '{{.Server.Version}}')  compose: $(docker compose version --short)"
  echo "saas-core: $(git -C "$SAAS_CORE" rev-parse --short HEAD)  weft: $(git -C "$WEFT_DIR" rev-parse --short HEAD)"
  echo "BENCH_CPUS=$BENCH_CPUS REPEATS=$REPEATS overlays: $([ "$MODE" = weft ] && echo "$OVERLAYS" || echo none)"
} > "$RUN/environment.txt"

[ "${KEEP_UP:-0}" = 1 ] || compose down -v --remove-orphans >/dev/null 2>&1 || true
echo "=== [$MODE] done: $RUN"
