# 0008: The v1 compatibility policy

- Status: accepted (#12 is decided in [ADR 0010](0010-remove-legacy-auth-modes.md); one part of #27,
  when the Go floor may be raised, is still open in [COMPATIBILITY](../COMPATIBILITY.md) section 3)
- Date: 2026-12-07

## Context
The goal of v1.0.0 is that a production project adopts weft once and does not change its code later.
"v1.x never breaks you" is only a promise if it says what it covers and how a change is judged. Until
now the only rule was AGENTS.md rule 15: a breaking change to an exported API needs a minor bump
before v1. That rule covers Go signatures only, while what a consumer depends on also includes
environment variables, the HTTP API of the ready services, event payloads, token claims, the data
in Redis and MongoDB, file formats, metrics and log fields. Several of those are shared between
instances of different versions during a rolling upgrade, so a break there is an outage, not a
compile error.

## Decision
`docs/COMPATIBILITY.md` is the rulebook. In summary:

1. From v1.0.0, semantic versioning covers the Go API of `kit` and each driver, the environment
   variables, the HTTP API and the gateway behaviour of the ready services, event topics and payloads,
   token claims and key formats, Redis key layouts and other persisted data, file formats, metric
   names and documented log fields, and the `weft` command line. Each has a written rule, an example
   of a breaking and a non-breaking change, and the place where a deprecation is announced.
2. Tightening counts as breaking, as does adding a method to an interface that drivers implement.
3. A release MUST read everything an earlier v1 release wrote, and a new representation is written
   only one minor release after the first release that can read it. Adjacent v1 releases run side by
   side during a rolling upgrade.
4. Deprecation is a `Deprecated:` notice (or the equivalent for its surface) with a replacement in the
   same release (unless the item is unsafe and has no successor), kept for at least one minor release; removal happens only in the next major version.
5. The only exceptions are a security fix that cannot be made compatibly (CHANGELOG "Security") and a
   bug against the documentation.
6. The latest v1 minor receives all fixes; after v2, the last v1 minor receives security and
   data-loss fixes for 12 months. A `release/v1` branch carries backports, which land on `dev` first.
7. Not covered: unexported and `internal` code, `Experimental:` identifiers, examples, ports and
   generated code, dev-only behaviour (`APP_ENV=local|test`), message texts, performance, images'
   base layers, transitive dependencies and pre-releases.

Two items stayed open on purpose and are marked in the policy: the fate of the legacy auth modes
(#12) and the Go version floor (#27). Both MUST be decided before v1.0.0, because removing a
legacy mode afterwards is a breaking change, and the Go floor afterwards is governed by whatever #27
decides. #12 is decided: the legacy modes are removed ([ADR 0010](0010-remove-legacy-auth-modes.md)).
For #27 the floor itself is decided and tested in CI (`go 1.26.0`, "Go floor" job); whether a raise
of the floor may ship in a minor release is still marked PENDING OWNER DECISION in
[COMPATIBILITY](../COMPATIBILITY.md) section 3.

## Consequences
- AGENTS.md rule 15, CONTRIBUTING.md and WORKFLOW.md point at the policy; "breaking in a minor" is
  a v0.x rule only.
- The CHANGELOG gains the headings Deprecated and Security from v1.0.0.
- Follow-up work this policy depends on: the capability-interface extension mechanism (#10), the
  compatibility check in CI (#13), the frozen contracts (#16 to #22), multi-module tagging (#24), the
  upgrade path of generated code (#54) and release automation for `release/v1` (#29).
- The policy costs freedom: a design mistake in a covered surface lives until v2, or is fixed by an
  addition plus a deprecation. That is the intended trade for the projects that build on weft.
