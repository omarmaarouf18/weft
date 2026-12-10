# WEFT-12: Remove legacy authentication modes

## Changed
- `kit/auth/jwt`: removed `SharedSecret` and the `JWT_ALGORITHM=HS256` / `JWT_SECRET` path. Every key set accepts EdDSA only.
- `kit/auth`: removed `GatewayOnly`, `InternalOnly`, the header constants, `ServiceOptions.InternalToken` and `GatewayOptions.Secret`. `ServiceOptions.RequireCertificate` is replaced by `AllowWithoutCertificate`, so the zero value refuses callers without a certificate (401).
- `kit/grpcx`, `kit/svcclient`, `kit/service`: removed the internal-token options and `Config.InternalToken` / `Config.GatewaySecret`. `Service.ServicesOnly` lets callers without a certificate through only in dev. `LoadConfig` refuses `JWT_SECRET`, `GATEWAY_SECRET`, `INTERNAL_SERVICE_TOKEN` (and their `_FILE` forms) and `JWT_ALGORITHM` other than `EdDSA`, in dev too.
- `services/gateway`: still strips `X-Internal-Token` and `X-Gateway-Secret` from client requests, for backends not on weft yet. No longer adds a gateway secret.
- `services/auth`, `services/notification`, `examples/orders`, `deploy/`: dropped the removed variables and headers.
- `ports/saas-chat`: builds against Ed25519 tokens and `s.ServicesOnly`. Its staging deployment is left as it was (see Questions).
- Docs: ADR 0010 (amends 0006 and 0007, both marked), ADR index, AGENTS.md rules 4 and 5, SECURITY.md, COMPATIBILITY.md (the env-var and HTTP sections, the 2.5 box, section 8), configuration.md, DEPENDENCIES.md, README.md.

## Decisions
- Both legacy modes are removed with no shim or deprecation period, as the owner decided on #12 (2026-12-07). See [ADR 0010](../adr/0010-remove-legacy-auth-modes.md).
- The dev path for callers without a certificate is explicit and gated on `config.Env.Dev()`: `Service.ServicesOnly` sets `AllowWithoutCertificate` only in dev, and `auth.ServiceOptions` fails closed when built by hand.
- Removed variables stop a service at start-up rather than being ignored. Because of that check, the names `JWT_SECRET`, `GATEWAY_SECRET` and `INTERNAL_SERVICE_TOKEN` remain in `kit/service/config.go` and its test, besides the ADRs and docs that record the removal. The issue's acceptance grep therefore also matches those two files, on purpose.
- The ADR is 0010 because #10's ADR (PR 75) is 0009.

## Questions for the owner
- `ports/saas-chat`: migrate the staging deployment properly (an Ed25519 issuer in saas-core and agreed certificate names instead of the guessed `saas-core` and `gateway`), or drop the port from the workspace for now? Work stopped on this point only. Until then its staging override still sets `JWT_ALGORITHM: HS256`, which now stops the port at start-up with a message naming it. Its allow list also lets the gateway's certificate reach `/chat/admin/*`.

## Commits
- `844d0c0 feat(WEFT-12): remove legacy authentication modes`: the removal.
- `fix(WEFT-12)!: ...`: the review fixes (fail-closed `ServicesOnly`, start-up refusal of removed variables, gateway stripping, tests, docs). It carries the `BREAKING CHANGE` footer for both commits.

## Verification (literal output)
Every module (`bash scripts/modules.sh`), `go vet ./... && go test -race ./...`, failures printed:
```text
done
```

`make check` for this commit's tree is pasted in the pull request: this file cannot contain the stamp of the tree it belongs to.

## Not verified
- The saas-chat staging deployment was not run (it needs saas-core).
