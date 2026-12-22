# Outside trial

A trial answers one question: does weft hold up where nobody who built it has any influence? Somebody else
puts it in production, on their servers, with their database and their code. The only thing we have in common
is weft. It is stage 6 of [METHODOLOGY.md](METHODOLOGY.md), and the parts the trial used become **Proven**
when it passes.

This page is for the tester. Everything you need is public: these docs and `go doc`. **If you have to ask us
how something works, that is already a finding**, so please file it; the answer goes into the docs, not into a
private message.

> Numbers marked † are suggestions. Agree on the final ones before the trial starts, then do not move them.

## Who can run one

Either of these, and they count the same:

- a developer who works in Go; or
- somebody who builds with an AI agent **and can review what it produces**: read a diff, say why it is right
  or wrong, and reject it.

What matters is judgement, because the result depends on telling "weft is broken" from "I misread the page".
As a check before starting, the tester should be able to answer these from the docs: what the service does
while its database is down, who may call it once mutual TLS is on, and how to go back to the old version.

If an agent does the work: give it the public docs and nothing else from us, review every change yourself,
and keep the list of things it asked or guessed wrong. A wrong guess usually means a page is unclear.
Reproduce a problem yourself before you file it.

## What has to be different from us

| | We use | A trial uses |
|---|---|---|
| Code | our services | a service of the tester's own, doing real work |
| Servers | our provider | another provider or their own hardware |
| Data | Redis 7 and MongoDB 7 | their own database, another kind if they have one |
| Hands | us | the tester; weft's maintainers write nothing and have no access |

The service should be real but **not critical**: an hour of downtime must be acceptable. Keep the original
deployable for the whole trial. Rolling back is always your decision, and you need no reason. Roll back at
once if data is lost, a request gets past a permission check, or errors reach your users.

## The steps

### 1. Agree (day 0)

Write down: the service, the weft version (a tag, never a branch), the parts of weft you expect to use, the
environment, and the criteria below. The environment should be in
[Supported platforms](COMPATIBILITY.md#supported-platforms); if it is not, the trial also decides whether it
gets added.

### 2. Install the measuring tool

```sh
go install github.com/omarmaarouf18/weft/tools/weft@<version>
weft trial smoke -h
```

(If that version answers with a usage line that has no `trial`, install the tool alone from `@dev`.)

**It sends nothing to anybody.** It connects only to the addresses you pass and writes local files. The
report has no addresses, paths, tokens or host names in it, and sharing it is your choice. weft itself has
no telemetry either.

### 3. Measure before

Describe the load once and use the same file for both sides. `reads.json`:

```json
{"name": "reads", "rate": 200, "duration": "60s", "warmup": "10s",
 "requests": [{"path": "/links/abc", "weight": 3}, {"path": "/links/xyz"}]}
```

`rate` is requests per second: about your real peak. `name` appears in the report, so keep it neutral. For
requests that need a token, put `"role": "user"` on them and pass `-fixtures` with
`{"tokens": {"user": ["..."]}}`.

Run it against a copy of the service on the **same kind of server** as production, never against production
itself, and from another machine in the same network:

```sh
weft trial smoke -url http://10.0.0.5:8080 -scenario reads.json      # every request once
weft trial run   -url http://10.0.0.5:8080 -scenario reads.json -out results/original -repeat 5
```

For a new service with no original, write the smallest version of it without weft and measure that.

### 4. Move the service to weft

Follow [Move an existing service onto weft](getting-started.md#8-move-an-existing-service-onto-weft). Note
the time it takes and everything the docs did not tell you. Do not change what the service does.

### 5. Measure after

The same file, server, database and load machine; only the service differs. `-ca`, `-cert` and `-key` are for
a listener with mutual TLS.

```sh
weft trial run    -url http://10.0.0.5:8080 -scenario reads.json -out results/weft -repeat 5
weft trial report -base results/original -new results/weft
```

A result of `NOT PROVEN` means the numbers cannot answer yet, and says why. Usually the server is too noisy:
use a longer `duration` or more repeats.

### 6. Run it in production for 30 days†

Record the service while it runs. From cron, which survives reboots:

```
* * * * * /usr/local/bin/weft trial watch -once -process links -out /var/lib/trial/watch.csv
```

`-process` is the name of the executable. Add `-url` with the readiness address to record availability too
(outside dev it needs `-ca`, `-cert`, `-key` and usually `-server-name`; see
[OPERATIONS.md](OPERATIONS.md#admin_port-and-the-network)). Run it as the service's user or root to count open
files. In Kubernetes, or without `/proc`, export the same columns from your monitoring instead:
`time,started,rss_bytes,threads,open_files,ready`, with the time in RFC 3339 and the start of the process in
Unix seconds.

During the 30 days, do each of these once, in production:

- **upgrade** to a newer weft version, from the docs alone;
- **roll back** to the previous version, and check that no data is lost;
- **restart** the service while it serves traffic.

### 7. Report

```sh
weft trial report -base results/original -new results/weft -watch watch.csv -binary ./links -out report.md
```

Read it, fill in the empty sections, and share it if you are willing: as a "Trial finding" issue, or privately
with whoever asked you to run the trial.

## The criteria

| Criterion | Passes when | Checked by |
|---|---|---|
| Latency | p99 is at most 10%† slower than the original, or 1 ms† for a service so fast that 10% is nothing | `weft trial report` |
| Failed requests | the failed share rises by at most 0.1 percentage points† under the same load | `weft trial report` |
| Memory | grows at most 10%† within the longest run without a restart, which lasts at least 7 days† | `weft trial report` |
| Time | 30 days† in production, watched for 95%† of it | `weft trial report` |
| Installation | done from the docs; weft's maintainers changed nothing in the tester's code | the tester |
| Upgrade and rollback | the tester did both, and no data was lost | the tester |
| Findings of class *weft* | none that loses data, breaks a security check or takes the service down; every other one is fixed or has an accepted workaround | the owner, from the issues |

**Passed:** every row holds. The packages the tester's code imports, and the drivers and services it ran,
become Proven on that environment. `kit/service` also runs `kit/config`, `kit/httpx`, `kit/logx`, `kit/obs`
and `kit/tlsx` for every service, so those count with it. Nothing else does, even if it was linked in.

**Failed:** we fix weft and release it, and the trial continues on the new version. The 30 days start again
only if the fix touches something the trial used†.

## What a finding is

Every problem gets one class. The test decides, not the opinion of whoever built or broke it.

| Class | The test | What happens |
|---|---|---|
| **weft** | A small service that does what the docs say shows the same problem | Fixed in weft, with a test that fails without the fix |
| **docs** | The code does what we intended, but the page is missing, wrong, or can be read another way | The page is fixed, or the API if no page could make it clear |
| **environment** | It appears without weft too, or only on something outside Supported platforms | Either we support that environment and add it to CI, or we write down that we do not |
| **own code** | The page was clear and the service did something else | Nothing changes, unless a second person makes the same mistake: then it is **docs** |

When it is unclear, start from **docs**: a competent person who followed the page and got it wrong is evidence
about the page.

File each finding with the "Trial finding" form. A security problem goes through
[SECURITY.md](../SECURITY.md) instead, never into a public issue.
