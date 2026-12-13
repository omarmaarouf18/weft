# weft documentation

| Start here | |
|---|---|
| [Getting started](getting-started.md) | Generate, run and test a service; run the stack |

| Concepts | |
|---|---|
| [Architecture](ARCHITECTURE.md) | Layers, a service's life, rules, communication, observability |
| [Capabilities and drivers](drivers.md) | Bus, kv, pub/sub, rate limits; choosing, combining and writing drivers |
| [Security](SECURITY.md) | Trust boundaries, tokens, transport, fail-closed rules |
| [Threat model](THREAT_MODEL.md) | What weft defends against, per trust boundary: threats, controls, the test that proves each, and the gaps |

| Reference | |
|---|---|
| [Configuration](configuration.md) | Every environment variable: core, drivers, ready services |
| [Operations](OPERATIONS.md) | Ports, probes, metrics, logs, production checklist |
| [Compatibility](COMPATIBILITY.md) | What v1.x promises not to break, deprecation, supported versions |
| [Gateway behaviour](gateway.md) | What the gateway promises: routing, `/internal/` blocking, headers, rate limit, CORS, streaming |
| [Auth API](../services/auth/openapi.yaml) | Routes, status codes and error codes of the auth service (OpenAPI), frozen for v1.x |
| [Notification API](notification-api.md) | Routes, WebSocket frames and errors of the notification service (the spec: `services/notification/openapi.yaml`) |
| [Events](events.md) | Every topic and channel weft publishes or consumes: payloads, delivery, the additive-only rule |
| [Upgrading from v0.1.0](UPGRADING.md) | Every breaking change since v0.1.0, step by step |
| [Decisions](adr/README.md) | Why things are the way they are |
| [Brand](brand/WEFT_BRAND.md) | The logo, its construction, colours and the asset files |
| Package documentation | `go doc github.com/omarmaarouf18/weft/kit/<package>` |
| [Dependencies](DEPENDENCIES.md) | Every direct dependency: why, version policy, maintenance |

| Working on weft | |
|---|---|
| [Contributing](../CONTRIBUTING.md) | Setup and the commit path |
| [Workflow](WORKFLOW.md) | Branches, the gate, releases |
| [CI/CD and hooks](CI_CD_AND_HOOKS.md) | Stages, workflows, hooks |
