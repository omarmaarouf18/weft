# Security policy

## Reporting a vulnerability

Report vulnerabilities privately through GitHub's private vulnerability reporting (Security tab →
"Report a vulnerability"), not in a public issue. Include steps to reproduce and the version or
commit.

## Supported versions

| Version | Security fixes |
|---|---|
| Latest v1 minor release | Yes |
| Older v1 minor releases | No: upgrade to the latest v1 minor, which is safe by the compatibility policy |
| Last v1 minor after `v2.0.0` ships | Security and data-loss fixes for 12 months |
| Pre-releases (`-rc`, `-beta`) and `v0.x` | No |

The details, and how fixes reach the maintenance branch `release/v1`, are in
[docs/COMPATIBILITY.md, section 6](docs/COMPATIBILITY.md#6-supported-versions-upgrades-and-backports).

## What happens after a report

| Step | Within |
|---|---|
| Acknowledge the report | 3 working days |
| Confirm or reject it, with a severity (CVSS) | 10 working days |
| Release a fix for a confirmed critical or high issue | 30 days |
| Release a fix for a confirmed medium or low issue | the next minor release, or 90 days |

The reporter is kept informed at each step and credited in the advisory unless they ask not to be.

## Advisories and CVEs

A confirmed vulnerability is handled in a GitHub security advisory on this repository: the fix is
prepared in the advisory's private fork, a CVE is requested through GitHub, and the advisory is
published together with the fixed release. The fixed release's CHANGELOG entry names the advisory.
Published advisories reach the GitHub Advisory Database, which the Go vulnerability database
imports, so `govulncheck` can flag the affected versions.

## Security model and supply chain

The security model (trust boundaries, fail-closed rules, token lifecycle, transport policy) is in
[docs/SECURITY.md](docs/SECURITY.md), and each threat with its control and test in
[docs/THREAT_MODEL.md](docs/THREAT_MODEL.md).

Supply chain: Go modules are pinned by `go.sum`; gate tools by `tools/versions.env`; GitHub Actions by
full commit SHA. CI runs gosec, govulncheck and gitleaks on every push; images carry build
provenance. Dependabot opens dependency and security updates against `dev`.
