# WEFT-12: Remove legacy authentication modes

## Changed
- Kit JWT: removed HS256/shared-secret key support and legacy environment mode handling.
- Kit HTTP/gRPC/service clients: removed shared-header auth fields and forwarding; retained certificate identity and dev allow paths.
- Ready services, example, deploy config, and saas-chat port: removed legacy variables and migrated the chat port to Ed25519 and `ServicesOnly`.
- Documentation: recorded the removal in ADR 0009 and updated security, compatibility, and configuration docs.

## Decisions
- Removed both legacy modes with no compatibility shim, as decided by issue #12 (ADR 0009).
- Production remains certificate-based; `APP_ENV=local|test` may use the dev certificate-free allow path.

## Questions for the owner
- None.

## Verification (literal output)
- `go test ./kit/...` passed.
- `go test ./ports/saas-chat ./services/... ./examples/orders` passed.
- Workspace module build: `bash scripts/modules.sh | while read m; do go build ./"$m"/... || exit; done` passed.
- Legacy-string grep passed except permitted occurrences in ADR and CHANGELOG.
- `make check` passed: GATE PASSED (gate stamp written for tree 41f16000c866).

## Not verified
- None.
