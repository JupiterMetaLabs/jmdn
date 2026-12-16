# jmdn telemetry conventions

This folder holds the rules that CI enforces on logging and metrics, and the records behind those checks.

| File | What it is |
|---|---|
| `README.md` | The conventions below. Code comments that cite "docs/telemetry §N" refer to the sections here. |
| `VALIDATION.md` | The test record for the telemetry convention gate in `ci.yml` (dated 2026-10-26). |
| `HOTPATH-INFO-SWEEP.md` | The sweep that took `tools/hotpathlog` to zero findings, so the hot-path logging check could start blocking. |
| `baseline.sh` | Prints the convention counts for a ref: `./docs/telemetry/baseline.sh origin/main`. Run it before and after a telemetry change and compare. |

The longer design documents that led to these rules were removed from the tree in December 2026. They are in the repository's git history if you need the reasoning behind a rule.

## What CI enforces

- **Telemetry convention gate** (`ci.yml`, config `.golangci-telemetry.yml`): blocks new zerolog or zap imports, new zerolog calls and new `fmt.Print*` in code a pull request changes. Existing violations are not touched. Run locally with `make telemetry-lint`; `make telemetry-backlog` counts what is left across the whole tree (also run nightly, for information only).
- **Hot-path logging** (`ci.yml`, `tools/hotpathlog`): blocks `Info` calls inside pubsub and stream message handlers and inside functions marked `//jmdn:hotpath`. A bounded-rate exception needs a reason: `//hotpath:ok <reason>`.

## Conventions

### §4.2 Three signal types, three cardinality budgets

| Signal | Budget |
|---|---|
| Log fields | Unbounded: a transaction hash in a log line is fine. |
| Span attributes | Medium, sampled. |
| Metric labels | A declared, bounded set of values that always includes `other`. |

Use the same key names across logs, spans and metrics, but never convert log fields to span attributes or labels wholesale: a log field can hold a secret or a large payload. An unexpected label value is recorded as `other`, and a label is never silently dropped from one observation.

### §8 Instrumentation

- **Metric names:** dotted OpenTelemetry names; the Prometheus form uses underscores, with `_total` on counters and a unit suffix for real units.
- **Never a metric label:** peer, node or client ID; transaction or block hash; account or contract address; signature or public key; request or trace ID; remote address; block height, round, slot or epoch; free-form error or message text. These go in logs instead.
- **Network identity** (environment, network name, chain ID, node alias) is a resource attribute, not a label.
- **Log levels:** `debug` for per-message detail, normally off; `info` for lifecycle and infrequent state changes; `warn` for degraded but continuing, including security denials; `error` when a requested local operation failed; `critical` for an invariant violation or imminent shutdown.

### §11 Not planned

- Per-peer metrics of any kind. Peer count is a gauge; per-peer detail belongs in logs.
