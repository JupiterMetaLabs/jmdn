# Getting Started — Running a JMDN Node

> **Prefer Docker?** See **[DOCKER.md](./DOCKER.md)** for the container-based deployment guide — the recommended path for production nodes.
>
> This guide walks you through setting up and running a JMDN node from source on Linux or Raspberry Pi.
> Estimated time: **10–30 minutes** on a clean machine.

---

## Prerequisites

Before you begin, ensure your machine meets the following requirements.

### System Requirements

| Requirement | Minimum |
|---|---|
| **OS** | Ubuntu 20.04+, Debian 11+, Raspberry Pi OS (64-bit) |
| **Architecture** | x86_64 or ARM64 |
| **RAM** | 2 GB |
| **Disk** | 10 GB free |
| **Network** | Internet access |

### Software Requirements

| Tool | Version | Notes |
|---|---|---|
| **Git** | Any | Required to clone the repo |
| **Go** | Version in `go.mod` | Installed by `setup_dependencies.sh` |
| **GCC** | Any | Required for CGO build (`gcc` package) |
| **PostgreSQL** | 15+ | Installed by `setup_dependencies.sh`; holds ThebeDB's SQL projection |
| **Yggdrasil** | Latest | Installed automatically |
| **Redis** | 5+ | Installed by `setup_dependencies.sh`; account sync queue |

---

## Step 1 — Install Git

```bash
# Ubuntu / Debian
sudo apt update && sudo apt install -y git curl

# CentOS / RHEL
sudo yum install -y git curl

# macOS (development only)
brew install git
```

---

## Step 2 — Clone the Repository

```bash
git clone https://github.com/JupiterMetaLabs/jmdn.git
cd jmdn
```

To run a specific release:

```bash
git checkout v3.0.0-beta.8  # replace with target version
```

---

## Step 3 — Install Dependencies

Run the unified setup script with `--all`. This installs Go, Yggdrasil, the Solidity compiler, PostgreSQL and Redis. The script needs at least one flag: run with no arguments it prints its usage and exits with status 1. Add a `--storage-*` flag (below) to choose how PostgreSQL and Redis run; without one, `--all` sets them up in Docker.

```bash
sudo ./Scripts/setup_dependencies.sh --all --storage-local
```

> **Note:** After Go is installed, restart your shell or run `source ~/.bashrc` (or `~/.zshrc`) to update your `PATH`.

To install dependencies individually:

```bash
sudo ./Scripts/setup_dependencies.sh --go
sudo ./Scripts/setup_dependencies.sh --yggdrasil
sudo ./Scripts/setup_dependencies.sh --solidity
sudo ./Scripts/setup_dependencies.sh --storage-local
```

Choose how PostgreSQL and Redis are installed with `--storage-local` (native
services), `--storage-docker` (containers via compose) or `--storage-none`
(you provide them). Redis is installed only through these `--storage-*` flags
(or `--all`); the script accepts `--redis` but it does nothing.

> **Redis password:** the installer writes it straight into `database.redis.password` in `/etc/jmdn/jmdn.yaml`, and the same value into `REDIS_PASSWORD` in the compose `.env` that the Redis container reads. There is no `redis.env` and nothing to source: the node picks the password up from its own config whether you start it via `start_jmdn_wrapper.sh` or run the binary directly. Re-running the installer reuses the existing value — from `jmdn.yaml` first, then the compose `.env` — and only generates a new one when neither holds a password, so it never rotates silently. `jmdn.yaml` must already exist (copy `jmdn_default.yaml` to `/etc/jmdn/jmdn.yaml` first) or the installer stops and tells you to.

---

## Step 4 — Build the Binary

```bash
./Scripts/build.sh
```

This compiles the `jmdn` binary into your current directory with version metadata embedded (commit, branch, tag, build time).

To verify the build:

```bash
./jmdn --version
```

---

## Step 5 — Configure Your Node

Copy the default template and manually inject your Node Alias and secrets:

```bash
sudo mkdir -p /etc/jmdn
sudo cp jmdn_default.yaml /etc/jmdn/jmdn.yaml
sudo nano /etc/jmdn/jmdn.yaml
```

*(Note: The legacy `setup_config.sh` tool is deprecated as it lacks automated secrets injection).*

The node reads `jmdn.yaml` from `/etc/jmdn/` first, then the working directory. Set the PostgreSQL connection in `thebe.sql_dsn` (or the `THEBE_SQL_DSN` environment variable). Any other key can be overridden with a `JMDN_`-prefixed environment variable (for example `JMDN_PORTS_API=8090`).

For all available options, see `jmdn_default.yaml` and `config/settings/`, or run:

```bash
./jmdn --help
```

---

## Step 6 — Install and Start Services

Install the binary and register the `jmdn` service. `--mode local` uses native
PostgreSQL and Redis services; `--mode docker` runs them with Docker Compose.
Without a flag the script asks.

```bash
sudo ./Scripts/install_services.sh --mode local
```

On systemd hosts with `needrestart` (Ubuntu, Debian) this also installs a needrestart override so the daily unattended upgrade does not restart jmdn and its databases; see [Automatic restarts after package upgrades](#automatic-restarts-after-package-upgrades).

> Before opening firewall rules, review **[PORTS.md](./PORTS.md)** for the full security posture of each port and recommended cloud firewall rules.

### Optional (recommended) — Bootstrap from a chain snapshot

Skip this and a fresh node starts from genesis with an empty store. It pulls
missing blocks from peers only when both `fastsync.enabled` and
`fastsync.enable_catchup` are true in `jmdn.yaml` (`fastsync.enabled` is false
in `jmdn_default.yaml`), and that catch-up always starts from the node's own
local tip. `fastsync.catch_up_from_block` does not change where catch-up starts;
the node only logs it. For anything other than a throwaway dev node, load the
pre-built snapshot instead, same as the Docker path does with `jmdn-bootstrap`:

```bash
sudo SNAPSHOT_SHA256=<published archive sha256> ./Scripts/bootstrap_sync.sh
```

`SNAPSHOT_SHA256` is the SHA-256 of the full snapshot archive, published by
JupiterMeta separately from the bucket. The script refuses to install a
snapshot that does not match it, and installs only the `storage/` and `DB/`
chain-data directories from the archive.

Requires `curl`, `wget`, `awk`, `md5sum`, `sha256sum`, `tar`, `python3` on `PATH` — install
any that are missing (`sudo apt install -y wget python3`, most are already
present on a stock Ubuntu/Debian image). Downloads and verifies the chain
snapshot into `/opt/jmdn`, the data directory `install_services.sh` uses. Takes 10–30 minutes depending on bandwidth; safe to re-run — it
skips immediately if `/opt/jmdn/.bootstrapped` already exists.

> **Ownership note:** the script chowns the extracted `storage/` and `DB/`
> directories to `JMDN_UID` (default `3322`, the Docker image's `jmdn` user).
> On bare metal with the default `SERVICE_USER=root` this has no effect. If
> the node runs as a non-root user, pass that user's uid:
> ```bash
> sudo SNAPSHOT_SHA256=<sha256> JMDN_UID=$(id -u jmdn) ./Scripts/bootstrap_sync.sh
> ```

To force a fresh snapshot later (e.g. after a long time offline):

```bash
sudo rm /opt/jmdn/.bootstrapped
sudo SNAPSHOT_SHA256=<sha256> ./Scripts/bootstrap_sync.sh
```

A snapshot older than the node's last checkpoint will not boot:
`checkpoint.floor_file` (default `/opt/jmdn/checkpoint-floor.json`) remembers
the highest checkpoint and the boot check treats an older store as a rollback.
`bootstrap_sync.sh` deletes the floor when it installs a snapshot (set
`CHECKPOINT_FLOOR_FILE` if you moved it). After any other deliberate restore,
delete that file (and lower `checkpoint.min_seq` if you set it) before starting
the node.

### Chain-head checkpoints

Every node signs a chain-head checkpoint of its own canonical log once per
committee epoch with its own BLS key. Each boot checks the log written since
the floor checkpoint against the latest one, so boot time does not grow with
the log. Nodes that keep the whole log then re-check it from the start in the
background (`checkpoint.background_full_verify`, default on) and log an error
on any mismatch. Nothing needs to be configured. Two optional hardening steps:

- `checkpoint.signer_bls_pub` pins the key in `/etc/jmdn/jmdn.yaml` (the boot
  log prints the value in use as `signer_bls_pub`). With it set, replacing the
  key file on the data volume does not let a forged checkpoint through.
- `checkpoint.min_seq`: after each restart the log prints `checkpoint_seq`.
  Copying it into the sequencer's config makes the floor survive a
  whole-volume restore, which rolls the floor file back with the store. Set it
  only on a node that signs checkpoints; on any other node it stops the boot.

Every node checks only its own checkpoints. A node restored from another node's
snapshot (with no floor file) logs a warning and skips the check until it signs
a checkpoint of its own.

### Light nodes

`storage.profile: light` keeps about `storage.light_keep_blocks` blocks
(default 10000, minimum 1000) of canonical log and deletes older entries every
`storage.prune_interval`. It cuts only below a checkpoint the node signed and
verified, so the kept log still verifies at boot; kept entries are never
rewritten. It is refused on the sequencer and needs `checkpoint.enabled` and
`checkpoint.floor_file`. It does not prune the SQL data (blocks,
transactions, proofs, accounts). Full nodes and the sequencer keep the whole
log.

#### Rotating the signing key

Existing checkpoints are signed with the old key, so the first boot with the new
key fails the check. To rotate:

1. Stop the node, install the new key, and set `checkpoint.boot_fail_closed:
   false`. If `checkpoint.signer_bls_pub` is set, change it to the new public key.
2. Start the node. The boot logs the verification failure and continues.
3. Wait for `[checkpoint] committee-signed chain-head checkpoint stored` in the
   log: a checkpoint signed with the new key now exists.
4. Set `checkpoint.boot_fail_closed: true` again. The next boot verifies the new
   checkpoint.

Do not pin `signer_bls_pub` to the old key instead: the node boots, but every new
checkpoint is refused.

Start the services:

```bash
sudo systemctl start jmdn
```

Enable them to start automatically on reboot:

```bash
sudo systemctl enable jmdn
```

---

## Step 7 — Verify the Node is Running

```bash
# Check service status
sudo systemctl status jmdn

# Follow live logs
sudo journalctl -u jmdn -f
```

A healthy node will log peer connections and block synchronisation activity within a few seconds of starting.

---

## Manual Run (Development)

To run the node directly without systemd — useful for local development or debugging:

```bash
./jmdn
```

> **Important:** PostgreSQL must be reachable at `thebe.sql_dsn` before
> starting `jmdn`. ThebeDB's KV store is embedded and needs no separate service.

---

## Updating an Existing Node

To update a running node to the latest code, use the deploy script (Ansible calls this automatically in production):

```bash
sudo ./Scripts/deploy.sh
```

This script builds a new binary, performs an atomic swap, updates the systemd unit to this release's template (`install_services.sh --unit-only`), restarts the service, and automatically rolls back to the previous version if the health check fails. One exception: if jmdn exits 65 because the node's store diverged, the script stops the service and does **not** roll back, because the previous version would write to the diverged store; rebuild the node instead ([docs/block-apply-halt.md](./docs/block-apply-halt.md), "Store diverged"). Automatic rollback is done on systemd only: on launchd, OpenRC and FreeBSD rc.d a failed start stops the service and the script prints what to check. On systemd it also installs or updates the needrestart override (next section).

---

## Automatic restarts after package upgrades

On Ubuntu and Debian, `unattended-upgrades` installs package updates every day, and `needrestart` then restarts every service that still uses an upgraded library. All nodes upgrade in the same morning window, so jmdn, PostgreSQL and Redis restart on many nodes within minutes of each other; on 2026-12-09 this restarted jmdn on most validators and the sequencer of one network at nearly the same time.

`Scripts/install_services.sh` (full install) and `Scripts/deploy.sh` therefore install, on systemd hosts that have needrestart, `/etc/needrestart/conf.d/50-jmdn-no-autorestart.conf` (0644, root:root). It sets needrestart's `override_rc` to `0` for `jmdn.service`, `orchestrator.service` (the sequencer's orchestrator unit; `jmdt-orchestrator.service` matches too), `postgresql.service` / `postgresql@*.service` and `redis.service` / `redis-server.service`: needrestart never restarts them and lists them as deferred instead. Packages are still upgraded; only the restart is left to you. Nothing is installed where needrestart is not (no `/etc/needrestart`), and the scripts never restart a service to apply it. The managed fleet gets the same file from jmdt-ops.

Run it on its own (for example on a node installed before this release):

```bash
sudo ./Scripts/setup_needrestart.sh          # install or update; restarts nothing
./Scripts/setup_needrestart.sh --check       # read-only: 0 present, 10 absent, 11 differs, 3 skipped (no needrestart, or opted out)
```

**Restarting after upgrades, in a controlled way.** See what is pending, then restart jmdn yourself, one node at a time, and wait for each node to be back in sync before the next:

```bash
sudo needrestart -r l                 # list mode: shows pending restarts, including the deferred ones; restarts nothing
sudo systemctl restart jmdn
sudo journalctl -u jmdn -f            # wait for block sync before moving to the next node
```

Restart PostgreSQL or Redis only with jmdn stopped (`sudo systemctl stop jmdn`, restart the database, `sudo systemctl start jmdn`). A pending kernel upgrade still needs a reboot, which you also schedule yourself.

**Removing it (opting out).** Delete the file, and run the scripts with `JMDN_NEEDRESTART_OVERRIDE=0` (also `false`, `no`, `off`) so they do not put it back. `sudo` drops variables from your shell, so set it on the `sudo` line, on every deploy:

```bash
sudo rm /etc/needrestart/conf.d/50-jmdn-no-autorestart.conf
sudo JMDN_NEEDRESTART_OVERRIDE=0 ./Scripts/deploy.sh
```

With the opt-out set, an existing file is left in place (the scripts never delete it). Edits to the file's comments are kept; edits to its four override lines are reverted at the next install or deploy.

The file installed by v3.0.0-beta.8 named only `jmdt-orchestrator.service`, which is not the orchestrator's unit (`orchestrator.service`), so needrestart could still restart the orchestrator on a sequencer. `./Scripts/setup_needrestart.sh --check` reports such a file as `differs: content` (exit 11); the next `deploy.sh`, `install_services.sh` or `sudo ./Scripts/setup_needrestart.sh` replaces it. Nothing is restarted.

---

## Troubleshooting

### Service fails to start

```bash
sudo journalctl -u jmdn -n 100 --no-pager
```

Check for: missing config file, PostgreSQL not reachable, or port conflicts.

### PostgreSQL connection errors

Check that PostgreSQL is running and that `thebe.sql_dsn` matches it:

```bash
sudo systemctl status postgresql
psql "<your thebe.sql_dsn>" -c 'select 1'
```

The default DSN uses `sslmode=require`. For a local database without TLS,
set `sslmode=disable` in the DSN.

### Postgres disk keeps growing (replication slots)

ThebeDB CDC (on by default) reads Postgres through the replication slot `thebe_eventlog`, and Postgres keeps the WAL the slot has not consumed. `Scripts/setup_postgres.sh` caps that at 2 GB (`max_slot_wal_keep_size`); past the cap Postgres invalidates the slot and CDC stops until it is recovered. jmdn logs a warning at boot when the CDC slot is inactive, lagging or invalidated, for any other slot nothing reads, and for an unlimited cap. Check as the Postgres superuser:

```bash
sudo -u postgres psql -d jmdn -c "select slot_name, active, wal_status from pg_replication_slots;" -c "show max_slot_wal_keep_size;"
```

Drop only a slot nothing uses (`select pg_drop_replication_slot('<name>');`), never `thebe_eventlog` on a node running CDC.

### Minimal logs on Raspberry Pi

If console logging is turned off (`logging.console.enabled: false` in `jmdn.yaml`), logs are still available via journald:

```bash
sudo journalctl -u jmdn -f
```

To enable console logs, set `logging.console.enabled: true` in `/etc/jmdn/jmdn.yaml` (or `JMDN_LOGGING_CONSOLE_ENABLED=true`) and restart the service.

### Go not found after installation

```bash
export PATH="/usr/local/go/bin:${PATH}"
```

Add this line to your `~/.bashrc` or `~/.zshrc` for persistence.

---

## Common Commands

| Command | Description |
|---|---|
| `sudo systemctl restart jmdn` | Restart the node |
| `sudo systemctl stop jmdn` | Stop the node |
| `sudo journalctl -u jmdn -f` | Follow live logs |
| `sudo journalctl -u jmdn -n 50 --no-pager` | View last 50 log lines |
| `./jmdn --version` | Check running binary version |

---

*For architecture and protocol documentation, see [README.md](./README.md).*
