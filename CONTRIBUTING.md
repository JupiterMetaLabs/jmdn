# Contributing to JMDN

Thank you for your interest in contributing to the JMDT Decentralized Node.

## Getting Started

```bash
git clone https://github.com/JupiterMetaLabs/jmdn.git
cd jmdn
sudo ./Scripts/setup_dependencies.sh
make build
```

For detailed setup instructions, see [GETTING_STARTED.md](./GETTING_STARTED.md).

## Development Workflow

All development targets the `main` branch.

1. Create a feature branch: `git checkout -b feat/your-change`
2. Make your changes
3. Run quality checks locally before pushing:
   ```bash
   make fmt-check    # formatting
   make lint         # linting
   make build        # compilation
   ```
4. Push and open a pull request against `main`

## Commit Messages

Follow [Conventional Commits](https://www.conventionalcommits.org/):

```
feat(component): add new capability
fix(component): resolve specific issue
chore(ci): update pipeline configuration
docs: update architecture documentation
style: formatting changes only
```

## Pull Requests

All PRs must pass CI checks before merging:

- **CI / Quality Gate** — build, lint, format check (`ci.yml`)
- **SonarQube / SonarQube Analysis** — static analysis and quality gate (`sonarqube.yml`). This job is currently switched off (`if: false`) while the SonarQube service is unavailable, so it does not run or block merges until it is re-enabled.

PRs require at least one approving review from a maintainer. See `.golangci.yml` for active linter rules.

## Logging and metrics

CI enforces two checks on logging (`ci.yml`):

- **Telemetry conventions** (`.golangci-telemetry.yml`, new code only): blocks new zerolog or zap imports, new zerolog calls, and new `fmt.Print*` and `fmt.Fprint*` calls. Terminal output that is meant to be there needs an explicit exemption on the line: `//nolint:forbidigo // CLI output: <reason>` (for `fmt.Fprint*`, say what the writer is, such as stderr, a buffer or a hash). Run it locally with `make telemetry-lint`; `make telemetry-backlog` counts what is left across the whole tree.
- **Hot-path logging** (`tools/hotpathlog`): blocks `Info` calls inside pubsub and stream message handlers and inside functions marked `//jmdn:hotpath`. A bounded-rate exception needs a reason: `//hotpath:ok <reason>`.

Rules to follow:

- **Log levels:** `debug` for per-message detail, normally off; `info` for lifecycle and infrequent state changes; `warn` for degraded but continuing, including security denials; `error` when a requested local operation failed; `critical` for an invariant violation or imminent shutdown.
- **Signal budgets:** log fields are unbounded (a transaction hash in a log line is fine); span attributes are sampled; metric labels are a declared, bounded set of values that always includes `other`. Use the same key names across signals, but never copy log fields into spans or labels wholesale, since a log field can hold a secret or a large payload.
- **Never a metric label:** peer, node or client ID; transaction or block hash; account or contract address; signature or public key; request or trace ID; remote address; block height, round, slot or epoch; free-form error or message text. No per-peer metrics of any kind. Network identity (environment, network name, chain ID, node alias) is a resource attribute, not a label.
- **Context:** pass the caller's context into log calls; do not use `context.Background()` where a context is in scope. Lint cannot catch this yet, so reviewers check it.
- **Metric names:** dotted OpenTelemetry names; the Prometheus form uses underscores, with `_total` on counters and a unit suffix for real units.

## Releases

Branching model and release process are documented in [RELEASING.md](./RELEASING.md).

## Security

If you discover a security vulnerability, **do not open a public issue**. Follow the process in [SECURITY.md](./SECURITY.md).

## License

By contributing, you agree that your contributions will be licensed under the [Apache License 2.0](./LICENSE).
