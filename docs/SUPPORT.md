# Reporting a problem, and what happens to it

weft cannot be tried on every server in advance. The outside trial covers one environment we do not control;
people who use weft after that cover the rest. When something breaks on yours, the goal is not to fix your
server but to fix weft **for everybody whose case is like yours**, and to ship that in a release.

## Where to report

| What | Where |
|---|---|
| Something does not work as documented | [Bug report](https://github.com/omarmaarouf18/weft/issues/new?template=bug.yml) |
| A problem during an outside trial | [Trial finding](https://github.com/omarmaarouf18/weft/issues/new?template=trial-finding.yml) |
| Anything that could be a vulnerability | Privately: [SECURITY.md](../SECURITY.md), which has its own deadlines |

Say which weft version, what you did, what you expected, what happened, and your environment (Go, Linux and
CPU, container or not, database and broker with versions). Remove secrets, addresses and customer data. The
output of `<service> -check-env` never contains a value, so it is safe to paste.

## What happens to a report

| Step | What we do | It is done when |
|---|---|---|
| 1. Reproduce | On the environment you describe, or as close as a container gets | We see it, or we ask you for the one thing we are missing |
| 2. Classify | weft, docs, environment or own code, by the tests in [OUTSIDE_TRIAL.md](OUTSIDE_TRIAL.md#what-a-finding-is) | The class and the reason are in the issue |
| 3. Generalise | Find the cause, then ask who else has it: other versions, other drivers, other providers | The issue names every case the fix has to cover |
| 4. Fix | At the cause, in the kit or the driver. Never a special case for one server or one customer | A test fails without the fix. If the cause was the environment, that environment is now in CI |
| 5. Release | See below | The changelog says what broke and where |
| 6. Confirm | You upgrade and check it on your server | You say it is gone, and the issue closes |
| 7. Learn | Update [Supported platforms](COMPATIBILITY.md#supported-platforms) and, if the bug was serious, the part's [level](METHODOLOGY.md#levels) | The written limits match what we now know |

A problem we decide not to fix still gets an answer: the limit is written in the docs, with the workaround if
there is one, and the issue closes with a link to it.

## Which release carries the fix

| The fix | Goes into |
|---|---|
| Restores documented behaviour, adds nothing | a **patch**: `v1.N.(P+1)`. Upgrading is `go get` and a rebuild |
| Loses data, takes the service down, or is a vulnerability | a patch of its own, as soon as the fix has passed the gate |
| Needs a new option, function or setting | the next **minor**: `v1.(N+1).0`, with a workaround in the issue until then |
| Would break somebody else | not in v1, except as [COMPATIBILITY.md](COMPATIBILITY.md#4-exceptions) allows |

Only the newest minor release gets fixes, because upgrading inside v1 is safe
([Supported versions](COMPATIBILITY.md#6-supported-versions-upgrades-and-backports)).

Two limits today: weft is maintained by one person, so ordinary bugs have **no promised response time**. And
the release scripts cut a patch only from `dev`; a patch that leaves unreleased features out needs the
`release/v1` branch, which is not automated yet (#29).
