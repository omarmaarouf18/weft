# Security policy

## Reporting a vulnerability

Report it privately through GitHub's private vulnerability reporting (the repository's Security tab →
"Report a vulnerability"), not in a public issue, a discussion or a pull request. Include the version or
commit, what you did, what you expected and what happened, and the impact you see. A proof of concept
helps; do not test against deployments you do not own.

## What to expect

| Step | Within |
|---|---|
| We acknowledge your report | 3 days |
| We tell you whether we consider it a vulnerability, and how severe | 7 days |
| A critical issue is fixed and released | 30 days |
| Other severities | the next scheduled release; we tell you when |

The clock starts when the report reaches us. If we cannot keep a date we say so before it passes and
give a new one. If we decide a report is not a vulnerability we explain why, and you may still
disclose it.

## Supported versions

| Version | Receives security fixes |
|---|---|
| The latest v1 minor release (`v1.N`) | yes |
| Older v1 minor releases | no: upgrading inside v1 is safe by definition ([compatibility policy](docs/COMPATIBILITY.md#6-supported-versions-upgrades-and-backports)) |
| `v0.x` | no |
| After `v2.0.0`: the last v1 minor | security and data-loss fixes for 12 months |

A fix lands on `dev` and, from `v1.0.0`, is cherry-picked onto `release/v1` and tagged as a patch
release, so you can take it without waiting for new features.

## How we handle a report

1. We reproduce it and open a private GitHub security advisory for it. Everything about it stays in
   the advisory until it is released.
2. We prepare the fix in the advisory's private fork, with a test that fails without it.
3. We release a patch for the supported version and publish the advisory. We request a CVE through
   GitHub for any confirmed vulnerability, and name the affected and fixed versions.
4. We credit you in the advisory and the changelog unless you prefer not to be named.

We ask you to keep the details private until the advisory is published, or until 90 days after your
report if we have not released a fix by then.

## Scope

In scope: the `kit` and driver modules, the ready services (`gateway`, `auth`, `notification`), the
`weft` command line and the generated service skeleton, and the images published from this repository.

Out of scope: a vulnerability in a service built on weft (report it to that project), a deployment
that does not follow the [production checklist](docs/OPERATIONS.md#production-checklist), and anything
that needs access the threat model already assumes an attacker does not have
([docs/THREAT_MODEL.md](docs/THREAT_MODEL.md), "What the deployment provides").

## What weft already does

The security model (trust boundaries, fail-closed rules, token lifecycle, transport policy) is in
[docs/SECURITY.md](docs/SECURITY.md) and the reviewable threat list, with the test that proves each
control, is in [docs/THREAT_MODEL.md](docs/THREAT_MODEL.md).

Supply chain: Go modules are pinned by `go.sum`; gate tools by `tools/versions.env`; GitHub Actions by
full commit SHA. CI runs gosec, govulncheck and gitleaks on every push, and CodeQL on every push, pull request and weekly; images carry build provenance.
