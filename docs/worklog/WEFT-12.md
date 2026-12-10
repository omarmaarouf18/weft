# WEFT-12: Remove legacy authentication modes

## Changed
- `kit/auth/jwt`: removed `SharedSecret` and the `JWT_ALGORITHM=HS256` / `JWT_SECRET` path. Every key set accepts EdDSA only.
- `kit/auth`: removed `GatewayOnly`, `InternalOnly`, the header constants, `ServiceOptions.InternalToken` and `GatewayOptions.Secret`. `ServiceOptions.RequireCertificate` is replaced by `AllowWithoutCertificate`, so the zero value refuses callers without a certificate (401).
- `kit/grpcx`, `kit/svcclient`, `kit/service`: removed the internal-token options and `Config.InternalToken` / `Config.GatewaySecret`. `Service.ServicesOnly` lets callers without a certificate through only in dev. `LoadConfig` refuses `JWT_SECRET`, `GATEWAY_SECRET`, `INTERNAL_SERVICE_TOKEN` (and their `_FILE` forms) and `JWT_ALGORITHM` other than `EdDSA`, in dev too.
- `services/gateway`: still strips `X-Internal-Token` and `X-Gateway-Secret` from client requests, for backends not on weft yet. No longer adds a gateway secret.
- `services/auth`, `services/notification`, `examples/orders`, `deploy/`: dropped the removed variables and headers.
- `ports/saas-chat`: builds against Ed25519 tokens. Each internal and admin route allows exactly one of saas-core's real certificate names: `reviewer-console` on `/chat/admin/*`, `user-service` on `broadcast-location` and `overview-stats`, `auth-service` on `admin-audit` (`TestCallerCertificates`). `api-gateway` and every other certificate get 403.
- `ports/saas-chat/staging`: the overlay verifies with `JWT_PUBLIC_KEYS`, blanks the `JWT_SECRET` and `INTERNAL_SERVICE_TOKEN` the base file passes, drops `JWT_ALGORITHM: HS256` and sets `GATEWAY_IDENTITY=api-gateway`. `docs/ports/saas-chat.md` lists what saas-core must change.
- Docs: ADR 0010 (amends 0006 and 0007, both marked), ADR index, AGENTS.md rules 4 and 5, SECURITY.md, COMPATIBILITY.md (the env-var and HTTP sections, the 2.5 box, section 8), configuration.md, DEPENDENCIES.md, README.md.

## Decisions
- Both legacy modes are removed with no shim or deprecation period, as the owner decided on #12 (2026-12-07). See [ADR 0010](../adr/0010-remove-legacy-auth-modes.md).
- The dev path for callers without a certificate is explicit and gated on `config.Env.Dev()`: `Service.ServicesOnly` sets `AllowWithoutCertificate` only in dev, and `auth.ServiceOptions` fails closed when built by hand.
- Removed variables stop a service at start-up rather than being ignored. Because of that check, the names `JWT_SECRET`, `GATEWAY_SECRET` and `INTERNAL_SERVICE_TOKEN` remain in `kit/service/config.go` and its test, besides the ADRs and docs that record the removal. The issue's acceptance grep therefore also matches those two files, on purpose.
- The ADR is 0010 because #10's ADR (PR 75) is 0009.

## Questions for the owner
- None open. The owner asked (2026-12-10) to replace saas-core's chat-service with the port; the saas-core side (Ed25519 issuer, `chat-service` certificate accepted on the four routes the port calls) is a separate saas-core branch.

## Commits
- `844d0c0 feat(WEFT-12): remove legacy authentication modes`: the removal.
- `be4344f fix(WEFT-12)!`: the review fixes (fail-closed `ServicesOnly`, start-up refusal of removed variables, gateway stripping, tests, docs). It carries the `BREAKING CHANGE` footer for both commits.
- `fix(WEFT-12): ...`: the port's per-route certificate names and the Ed25519 staging overlay.

## Verification (literal output)
Every module (`bash scripts/modules.sh`), `go vet ./... && go test -race ./...`, failures printed:
```text
done
```

`make check` for this commit's tree is pasted in the pull request: this file cannot contain the stamp of the tree it belongs to.

## Not verified
- The saas-chat staging deployment was not run here (`run.sh` needs Docker and the saas-core branch).
