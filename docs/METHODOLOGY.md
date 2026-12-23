# How weft is developed, proven and supported

The one process every part of weft goes through, from an idea to a fix for a stranger's server. For each
stage it says what happens, **what must be true to move on**, and **who decides**. The mechanics of a stage
(commands, branches, workflows) stay in the page it links to.

> **Status: proposed.** The process follows the owner's decisions of 2026-12-22: a part is stable only when
> somebody outside the project runs it in production, on their own servers, database and code. The numbers
> marked † and the names of the levels are suggestions the owner has not decided yet. Merging this page
> accepts them; changing one later is an ordinary pull request.

**What weft promises, and what it does not.** No framework is guaranteed on every server. weft guarantees
*written limits*: these parts, at this level, on these environments. A problem inside the limits is ours to
fix. A problem outside them is a report that may widen the limits (stage 8).

## The stages

| # | Stage | To move on, this must be true | Who decides |
|---|---|---|---|
| 1 | **Need** | An issue names a real service that needs it and what it does today without it | Owner |
| 2 | **Design** | It breaks nothing in [COMPATIBILITY.md](COMPATIBILITY.md); a significant choice has an [ADR](adr/README.md) | Owner |
| 3 | **Build** | Code, tests and docs in one pull request; the gate passes ([WORKFLOW.md](WORKFLOW.md#the-gate-and-stamps)) | The gate, then a reviewer |
| 4 | **Merge** | CI is green on `dev`. The part is now **Tested** | Owner |
| 5 | **Candidate** | A release candidate runs 14 days in one of the owner's production projects ([rules](WORKFLOW.md#release-candidate-owner)). The parts it uses become **Field-tested** | Owner, on the recorded evidence |
| 6 | **Outside trial** | Somebody else runs it in production for 30 days† on their own everything, and the criteria pass ([OUTSIDE_TRIAL.md](OUTSIDE_TRIAL.md)). The parts **they** used become **Proven** | The tester reports; the owner decides on the report |
| 7 | **Stable release** | The go/no-go list holds ([WORKFLOW.md](WORKFLOW.md#gono-go-for-v100)); for `v1.0.0` it includes one passed outside trial (owner, 2026-12-23) | Owner |
| 8 | **Support** | A report from any environment ends in an answer: a fix for every similar case, or a documented limit ([SUPPORT.md](SUPPORT.md)) | Maintainer; the owner for a new environment |
| 9 | **Retirement** | A replacement exists and the part was deprecated for at least one minor release; it is removed only in the next major ([COMPATIBILITY.md](COMPATIBILITY.md#5-deprecation)) | Owner |

Three rules hold everywhere:

- **Evidence, not dates.** A stage ends because its condition is recorded somewhere a reader can open (a CI
  run, a report, an issue), not because time passed.
- **A failed stage goes back, not around.** A bug found in stage 5 or 6 is fixed in weft itself, released as
  the next candidate, and the clock of that stage starts again.
- **The person who built it does not prove it.** Stages 5 and 6 exist because our own projects share our
  habits: our stack, our provider, our way of writing services. A car tuned on one track wins on that track.

## Levels

A level belongs to **one part**, not to weft as a whole, and to **the environments it was earned on**.

| Level | What it took | Use it for |
|---|---|---|
| **Tested** | The gate and CI: unit, race, conformance and, where listed below, real-server tests | Experiments, staging |
| **Field-tested** | Production in at least one of the owner's projects for 14 days† without an unexplained finding | Your own projects, where you can fix what breaks |
| **Proven** | A passed outside trial that used this part | Client work, on an environment in [Supported platforms](COMPATIBILITY.md#supported-platforms) |

- **A level is not an API promise.** [COMPATIBILITY.md](COMPATIBILITY.md) says whether an upgrade can break
  your build; the level says how much the part has been through. That page already uses `Experimental:` for
  identifiers outside the API promise, and *beta* and *stable* are release channels, so the levels have
  names of their own.
- **New parts after `v1.0.0`** start with their API marked `Experimental:` and lose the mark when they become
  Field-tested†, so that an API nobody has used in production is not frozen.
- **A level can be lost.** A bug that loses data, lets a request past a security check, or takes the service
  down moves the part back one level†. It returns when the fix has run 14 days† where the bug was found.
- **One trial is one piece of evidence.** It proves a part on one more kind of environment, not on all of them.

## Where each part stands

No production run of any part has been recorded yet, so every part is **Tested** today.
`scripts/check-maturity.sh` (in the gate) fails when a package or service is missing here, and when a level
above Tested names no evidence.

| Part | API | Level | Evidence for the level | What its tests run against |
|---|---|---|---|---|
| `kit/service` | v1 | Tested | | in process, real TLS listeners |
| `kit/config` | v1 | Tested | | in process |
| `kit/httpx` | v1 | Tested | | in process |
| `kit/logx` | v1 | Tested | | in process |
| `kit/obs` | v1 | Tested | | in process |
| `kit/auth`, `kit/auth/jwt` | v1 | Tested | | in process |
| `kit/tlsx` | v1 | Tested | | in process, real handshakes |
| `kit/svcclient` | v1 | Tested | | in process |
| `kit/bus`, `kit/kv`, `kit/pubsub`, `kit/ratelimit` | v1 | Tested | | in memory; Redis through `drivers/redis` |
| `kit/ws` | v1 | Tested | | in process |
| `kit/storage` | Experimental (file format: v1) | Tested | | local files |
| `kit/redact`, `kit/passwordpolicy`, `kit/resilience` | Experimental | Tested | | in process |
| `kit/bus/bustest`, `kit/kv/kvtest`, `kit/pubsub/pubsubtest`, `kit/ratelimit/ratelimittest`, `kit/testutil` | v1 | Tested | | they are test code: production does not run them |
| `drivers/redis` | v1 | Tested | | Redis 7 in CI; 6.2 is documented, not tested |
| `drivers/mongo` | v1 | Tested | | MongoDB 7 in CI (more versions: #32) |
| `drivers/otlp` | v1 | Tested | | a recording server, not a real collector (#33) |
| `drivers/grpc`, `drivers/grpc/grpcx` | v1 | Tested | | in process |
| `services/gateway`, `services/auth`, `services/notification` | v1 | Tested | | the compose stack in CI (smoke test) |

To raise a level: a pull request that changes the row, links the evidence (the filled-in trial report or the
soak record) and names the environment, for example "Proven: Debian 13, Postgres 17, a VM of another
provider, report #NNN".

## Using weft in client work

The level says weft is ready. It does not say the client's server is, or that the client can live without
you. Before weft goes into work for somebody else:

1. **Only Proven parts**, on an environment in [Supported platforms](COMPATIBILITY.md#supported-platforms).
   Anything outside is either tried first, as a trial of its own, or declined.
2. **A pre-flight on the client's server, before anything is promised:** the service passes `-check-env`
   with the real settings, `weft trial run` measures it there ([how](OUTSIDE_TRIAL.md#3-measure-before)),
   and one deploy and one rollback are rehearsed.
3. **The client can carry on without you.** They hold the source and the exact dependencies (`go mod vendor`
   in their repository), the [license](../LICENSE) lets them use and change all of it, and they have the
   runbook. The test: a Go developer who has never met you deploys the service, fixes a small bug in it and
   rolls it back, from the documents alone. If they cannot, the project is not ready to hand over.
4. **The support period is in the contract**, with what happens after it.
