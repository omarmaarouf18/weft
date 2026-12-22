# saas-core benchmark harness

Measures the original saas-core services and their weft rewrite under the same traffic, on the same
machine and under the same limits, so the two can be compared with numbers. It is the tool behind
issue #39 (baseline) and #40 (saas-chat soak) for the whole saas-core rewrite.

The load generator is `weft trial` (`tools/weft/internal/trial`, standard library only), the same tool an outside
trial uses ([docs/OUTSIDE_TRIAL.md](../../docs/OUTSIDE_TRIAL.md)). The rest is shell and Python scripts, which are not
part of the gate.

## What it measures

| Number | How |
|---|---|
| Latency p50, p90, p95, p99, p99.9, max; throughput; errors by status | `weft trial run`, open loop (fixed rate, timed from when the request was due) and closed loop (saturation) |
| Memory and CPU per container, per scenario | `sampler.py` polls `docker stats`; `summarize.py` assigns samples to scenario windows |
| Memory and CPU per idle SSE connection | the `sse-idle` scenario holds 80 notification streams |
| Start-up time | `startup.py`: `docker restart` until the first 2xx for a route that needs that service |
| Image size | `docker compose images` |
| Lines of code, binary size, packages linked | `static.sh` (needs no Docker) |

## Fairness rules

1. Same machine, same Docker, nothing else heavy running. Never compare runs from different machines.
2. Both runs use `docker-compose.limits.yml`: production's `mem_limit` and `GOMEMLIMIT` per container, and
   `BENCH_CPUS` (default 1) per Go service. An out-of-memory kill is a result, not noise.
3. Same fixtures (seeded with saas-core's own e2e seeders), same scenarios, same `REPEATS`. The median run by
   p95 is the one reported.
4. 429 answers count as errors. If the edge rate limiter dominates a scenario, lower its rate or raise the
   limit for **both** runs; never for one.
5. Every scenario request is checked once with `weft trial smoke` before anything is measured, so a wrong path
   fails the run instead of producing a fast column of 404s.

## Running it

```sh
# 1. numbers that need no Docker (also what the plan quotes)
SAAS_CORE=~/Projects/saas-core/core bash bench/saas-core/static.sh

# 2. check the scenarios against the stack, measure nothing
SMOKE_ONLY=1 bash bench/saas-core/run.sh baseline

# 3. the baseline: the original services (do this BEFORE changing anything)
bash bench/saas-core/run.sh baseline

# 4. the rewrite: OVERLAYS lists compose files that swap rewritten services in
OVERLAYS="ports/saas-chat/staging/docker-compose.weft.yml" bash bench/saas-core/run.sh weft

# 5. the table
bash bench/saas-core/run.sh compare
```

Results land in `./bench-results/<mode>/`: `scenarios/*.json` (the median run of each scenario, the others
under `scenarios/runs/`), `resources.json`, `startup.json`, `images.json`, `code-size.md`,
`environment.txt` (machine, versions, commits) and the raw `stats.csv`.

Needs Docker with Compose 2.24.4 or newer, Go, python3 and a saas-core checkout (`SAAS_CORE`, default
`~/Projects/saas-core/core`).

## Scenarios

| File | Shape | Answers |
|---|---|---|
| `reads-open.json` | 100 requests/s for 60 s, mixed authenticated reads | latency at a comfortable load |
| `reads-saturate.json` | 64 workers, 30 s | the throughput ceiling under the same limits |
| `gateway-only.json` | `GET /health`, 64 workers | the cost of the edge alone |
| `sse-idle.json` | 80 idle notification streams, 60 s (the gateway lets 100 new streams a minute through per client address, the notification service 5 open per tenant) | memory per connection |

Add a scenario by dropping a JSON file in `scenarios/`: `requests` take `{lat}`, `{lon}` from the fixtures
and a `role` (`user`, `owner`, `employee`) whose tokens are used round-robin. Write endpoints are left out
until the read scenarios are stable, because they change the data the next run starts from.

## How the fixtures are made

`seed/bench_seed_test.go` is injected into saas-core's `tests/e2e` package with `go test -overlay`, so the
saas-core tree is never modified. It reuses the e2e suite's seeders and token minting (Ed25519 when
`JWT_SIGNING_KEYS` is set), creates `BENCH_TENANTS` tenants (default 20) with `BENCH_CUSTOMERS_PER_TENANT`
customers (default 10), two couriers, a service, a wallet and a subscription each, and writes
`fixtures.json` (tokens and variables; the file is mode 0600 and holds live staging tokens, so do not
commit it).

## Status

Verified here: the load generator (unit tests with `-race`, a run against a stub server, compare), `summarize.py`,
`static.sh`, and that the seed overlay compiles against saas-core's e2e package. **Not run yet:**
`run.sh` end to end against the staging stack (it needs Docker); the first run on a machine with Docker
starts with `SMOKE_ONLY=1`, and the scenario paths are checked against the real routes then.
