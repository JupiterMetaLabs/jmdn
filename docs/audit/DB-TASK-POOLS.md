# Task-wise DB connection pools + account query indexes (v3base)

Follow-up to *RCA: sequencer accountsdb pool exhaustion* (prod `a7c1630`, ImmuDB).
On v3base the 30-slot ImmuDB pool is gone, but every reader still shared one
10-connection Postgres pool, and the account queries scanned the whole table.

## What was wrong on v3base (measured, 200k accounts, Postgres 16)

| Query | Before | After | Used by |
|---|---|---|---|
| `GetAccount` — `WHERE LOWER(address) = LOWER($1)` | Parallel Seq Scan, 112 ms | Index Only Scan, 0.05 ms | JSON-RPC, block apply |
| Listing page — `ORDER BY LOWER(address) LIMIT 3000 OFFSET 150000` | full sort + skip, 343 ms | keyset index range, 7 ms | state fingerprint (every block), FastSync AccountSync |
| `GetAccountsByNonces` — `nonce = ANY($1)` | Parallel Seq Scan, 28 ms | Index Scan, 0.1 ms | FastSync AccountSync pages |

The address primary key could not serve `LOWER(address)`, and `nonce` had no
index. Cost grows linearly with the table (the listing quadratically).

## Changes

1. **Indexes** (startup DDL, `thebeprofile/schema.go`):
   `idx_accounts_address_lower ON accounts(LOWER(address), address)` and
   `idx_accounts_nonce ON accounts(nonce)`.
2. **Keyset pagination.** `ListAccountsAfter` (reader → backend → store) pages
   by `LOWER(address) > LOWER($cursor)`. Used by the FastSync account iterator and
   by `ListAccountsPaginatedFrom` (the P2.5 fingerprint scan). Same order as the
   old OFFSET listing (test `TestAccounts_KeysetEqualsOffsetOrder`), so the
   fingerprint value is unchanged; it cannot repeat a row under concurrent inserts.
3. **Task-wise pools** (`DB_OPs/task_pools.go`). Each task has its own `*sql.DB`:

   | Task | Config / env | Default | Carries |
   |---|---|---|---|
   | write | `thebe.pools.write` / `JMDN_THEBE_POOLS_WRITE` | 10 | ThebeDB engine: 2PC writes, outbox, contract (cassata) reads |
   | read | `thebe.pools.read` / `JMDN_THEBE_POOLS_READ` | 10 | process handle: JSON-RPC, block apply, explorer, CLI |
   | sync | `thebe.pools.sync` / `JMDN_THEBE_POOLS_SYNC` | 4 | serving peers: FastSync account/block/header iterators, ThebeSync provider |

   Paths opt in with `DB_OPs.TaskConn(DB_OPs.TaskSync)`; an unregistered task
   falls back to the process handle. `PG_MAX_OPEN_CONNS` no longer applies.
   Boot warns when the total exceeds `max_connections - superuser_reserved`.
4. **Metrics:** `jmdn_db_task_pool_{max_open,open,in_use,idle,wait_total,wait_seconds_total}{task}`.
   Alert on `in_use / max_open > 0.8` for `read` and on `wait_seconds_total` growth.

Isolation test (`TestTaskPools_SyncLoadCannotStarveReads`, real Postgres):
12 concurrent 200 ms sync scans on a sync budget of 2 → sync never exceeds 2;
RPC reads on the read pool: 0 waits, p99 ≈ 8 ms. Same load on one shared pool
of 5 (today's shape): RPC p99 ≈ 1.0 s.

## Rollout

Not a consensus change; nodes can upgrade one at a time.

- **First boot builds the two indexes** and blocks the node's startup while it
  does: about 19 s for 4.46M accounts on a 2-core sandbox. To avoid that on a large
  node, create them beforehand without blocking writes:
  ```sql
  CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_accounts_address_lower_leaf ON accounts(LOWER(address), address) INCLUDE (balance_wei, tx_nonce, tx_count_sent);
  CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_accounts_nonce ON accounts(nonce);
  ```
  (Startup then skips them via `IF NOT EXISTS`, and drops the older
  `idx_accounts_address_lower` if it is still there.)
  Let a CONCURRENTLY build finish before you upgrade or restart jmdn. If jmdn
  starts while an index build (`CREATE INDEX`, `REINDEX`, CONCURRENTLY or not)
  runs on one of its tables, the startup migration finds it
  (`pg_stat_progress_create_index`, matched through the build's table lock in
  `pg_locks`, so it works for a role that is not a superuser too) and stops at
  once, without waiting for that table's lock: waiting would deadlock with a
  CONCURRENTLY build, and Postgres would cancel the build (SQLSTATE 40P01),
  leaving an INVALID index for startup to rebuild with writes blocked. The
  attempt fails with SQLSTATE 55P03 and
  `jmdn migration: a CREATE INDEX (or REINDEX) is in progress on table <table> (pid <pid>); not waiting for its lock`,
  applies no schema change, and is retried as described below (10 s, 20 s,
  40 s, then every 60 s); jmdn starts at the first attempt after the build is
  done. Two gaps remain: a build that starts in the moment between that check
  and the lock can still deadlock with the migration (Postgres cancels one of
  the two: a cancelled attempt is retried, a cancelled build leaves an INVALID
  index, see the next item); and a jmdn binary without this check (any
  release before it) waits for the lock with no bound and can get the build
  cancelled the same way. A deploy that times out and rolls back can also end
  the build: see *Deploy tools* below.
- **A failed CONCURRENTLY build is handled at startup.** It leaves an INVALID
  index under the name, which `IF NOT EXISTS` would skip. The startup migration
  now drops an invalid `idx_accounts_address_lower_leaf` or `idx_accounts_nonce`
  first and rebuilds it (a normal, write-blocking build, as on a first boot),
  and drops `idx_accounts_address_lower` only once the new index exists and is
  valid. Nothing to do by hand; Postgres logs `jmdn migration: dropping invalid
  index ...` as a WARNING when it happens.
- **Startup lock timeout (30 s), retried in-process.** The startup migration
  runs as one transaction. It starts with `SET LOCAL lock_timeout = '30s'` and
  then takes every table lock it needs, before any other work: `ACCESS
  EXCLUSIVE` on `accounts`, `blocks`, `snapshots`, `transactions`, `zk_proofs`
  and `l1_finality` (it drops and recreates indexes, triggers and rules there
  anyway), and `SHARE` on `contract_receipts` and `contracts` (readers are not
  blocked there). Tables that do not exist yet (a fresh install) are skipped.
  If another session holds a lock on one of these tables (an open or
  idle-in-transaction session that read it, a long query, a backup such as
  `pg_dump`, an autovacuum), the lock wait fails after 30 s with SQLSTATE
  55P03, before any index is built, and the whole migration is rolled back
  (an index build on the table is not waited for at all; the attempt fails
  at once, as described in the first item): no schema change is applied, and
  next to no WAL is written (measured on PG 16 with 200k accounts: a blocked
  attempt wrote 0 to 168 bytes; before the locks were taken up front, each
  blocked attempt rebuilt the covering index first and wrote about 25 MB,
  roughly 600 MB at 4.5M accounts, all held by the CDC slot while jmdn is
  down).
  jmdn does **not** exit. It logs
  `WARN thebedb: db init attempt N failed on a table lock, retrying in ...: <error>; sessions holding a conflicting lock: ...`
  followed by a `WARN thebedb:` hint, and runs the ThebeDB startup again in the
  same process after 10 s, 20 s, 40 s, then every 60 s, with no cap, until the
  lock is free (a deadlock with another session, SQLSTATE 40P01, is retried the
  same way). Every other startup error still exits as before. While it waits,
  the node joins no network and serves no RPC (both start after this step).
  *Who blocks it.* After each failed attempt jmdn runs one catalog query
  (`pg_locks` joined to `pg_stat_activity`; the attempt's own session has
  rolled back by then, so there is no waiter for `pg_blocking_pids()` to ask
  about) and lists, on the same line, up to 5 sessions holding a lock the
  migration's LOCK block conflicts with (any lock on the six ACCESS EXCLUSIVE
  tables, a lock stronger than SHARE on `contract_receipts` / `contracts`),
  oldest transaction first, as
  `pid=... user="..." app="<application_name>" client=... state="idle in transaction" xact_age=12m3s locks="accounts AccessShareLock" query_kind="<first keyword of its query, e.g. SELECT or COPY>"`
  (`and N more` if there are more; `none found now` if the holder ended
  meanwhile). jmdn's role sees the state, transaction age, client address and
  query of another role's session only if it is a superuser or a member of
  `pg_read_all_stats`; otherwise those are left out and the query reads
  `<insufficient privilege>`. pid, user, application name and locks always
  show.
  *Stuck start.* From the 5th failure in a row on (about 280 s after the start
  when every attempt waits its full 30 s; about 130 s when every attempt fails
  at once on a running index build) each retry is logged at **ERROR** instead,
  with the same detail and a `startup stuck for <duration>:` prefix
  (`ERROR thebedb: startup stuck for 4m40s: db init attempt 5 failed on a table lock, ...`;
  in the JSON log, `"level":"error"`,
  `thebedb: startup stuck: db init keeps failing on a table lock ...`, with
  `attempt`, `blocked_for` and `lock_holders` fields). jmdn still retries; the
  ERROR is what a journald or log alert should catch. With a metrics port set,
  `jmdn_startup_db_lock_failures` counts the failures in a row (the metrics
  server starts before this step; see [docs/metrics.md](../metrics.md)):
  alert on `jmdn_startup_db_lock_failures >= 5`.
  By install mode:
  - *Local systemd unit* (Postgres is a host service): the unit stays
    `active (running)`; `systemctl stop jmdn` ends the wait with the normal
    shutdown.
  - *Docker-mode systemd unit* (Postgres in Docker Compose, jmdn on the host):
    as above. This is why jmdn no longer exits: the unit's `ExecStopPost`
    runs `docker compose stop` on every exit, which stopped Postgres and ended
    every session, the lock holder included (a running `pg_dump` failed, and an
    operator's CREATE INDEX CONCURRENTLY was aborted, leaving an INVALID index
    that the next start rebuilt write-blocking). This protects the lock holder
    only while nothing else stops or restarts jmdn: a manual
    `systemctl restart` or `stop` runs `ExecStopPost` too, and so does a
    deploy tool's rollback (*Deploy tools* below).
  - *jmdn in Docker Compose*: the container stays up; its health check reports
    unhealthy once `start_period` (300 s) has passed while it waits. Docker
    does not restart a container for being unhealthy.

  *Deploy tools.* jmdn's own retry keeps the lock holder alive only while
  jmdn keeps running. A deploy tool that gives up on a node still waiting on
  a lock acts on its own:
  - *jmdt-ops v3 deploy (managed fleet).* Its health gate (`wait_boot.sh`)
    waits `jmdn_v3_boot_timeout_s` (180 s) for `boot verification passed`.
    A node waiting on a lock logs only the WARN and ERROR lines above,
    which match none of its failure patterns (`FATAL`, `"level":"fatal"`,
    ...), so the gate reports TIMEOUT, and the deploy's rescue
    restores `jmdn.bak` and restarts the unit on the previous binary. In
    docker mode that restart runs `ExecStopPost` (`docker compose stop`):
    Postgres stops and the lock holder ends (a `pg_dump` fails, a
    CONCURRENTLY build is cancelled and leaves an INVALID index). In local
    mode Postgres keeps running, but a previous binary without this change
    runs its migration with no lock timeout and no index-build check: it
    waits on the same lock without a bound (and, with a CONCURRENTLY build
    running, can deadlock with it and get it cancelled), so the rollback's
    own gate times out too (a previous binary with this change retries the
    same way, and its gate times out the same way).
  - *`Scripts/deploy.sh` (systemd).* It waits up to `STORE_OPEN_TIMEOUT`
    (300 s) for `thebedb: db init OK`; if jmdn is still running without it,
    it warns and keeps the new binary (no rollback), and jmdn keeps retrying.
  - *`Scripts/docker-deploy.sh`.* It polls the container's health for up to
    about 6.5 minutes. The waiting container turns unhealthy once
    `start_period` (300 s) and three failed checks have passed, and the script
    then rolls back to the previous image (`docker compose up -d jmdn`;
    Postgres is not stopped). A previous image without this change waits on
    the lock without a bound, as above.
  - *`Scripts/jmdn_v3base_node_bootstrap.sh`, step 10.* It gives up after
    3 minutes ("no boot verification result") and exits; jmdn keeps running
    and retrying.

  **Before an upgrade or a fleet deploy, clear the lock holders on the node.**
  Let backups (`pg_dump`) and `CREATE INDEX CONCURRENTLY` / `REINDEX` builds
  finish, and do not start one, or a long transaction on a jmdn table, until
  the deploy has passed. End long-running and idle-in-transaction sessions on
  the jmdn tables. Check first with the first query below (it should list
  nothing, or only an ordinary `autovacuum worker`, which gives way by itself)
  and with
  `SELECT pid, datname, relid::regclass, command, phase FROM pg_stat_progress_create_index;`
  (it should list no build in the node's database).

  To find the session holding the lock, run in `psql` on the node's database.
  This lists the sessions holding locks on the jmdn tables, leaving out jmdn's
  own migration session (recognised by its query text) and your own:
  ```sql
  SELECT DISTINCT a.pid, a.backend_type, a.state, a.xact_start, left(a.query, 120) AS query
    FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid JOIN pg_class c ON c.oid = l.relation
   WHERE l.granted AND a.datname = current_database() AND a.pid <> pg_backend_pid()
     AND c.relname IN ('accounts','blocks','snapshots','transactions','zk_proofs','l1_finality','contract_receipts','contracts')
     AND a.query NOT LIKE '%JMDN PostgreSQL Projection Schema%';
  ```
  While an attempt is waiting (up to 30 s of each cycle), this one shows only
  the sessions that block it:
  ```sql
  SELECT b.pid, b.backend_type, b.state, b.xact_start, left(b.query, 120) AS query
    FROM pg_stat_activity w
    CROSS JOIN LATERAL unnest(pg_blocking_pids(w.pid)) AS bp(pid)
    JOIN pg_stat_activity b ON b.pid = bp.pid
   WHERE w.datname = current_database() AND w.wait_event_type = 'Lock'
     AND w.query LIKE '%JMDN PostgreSQL Projection Schema%';
  ```
  Let it finish, or end it with `SELECT pg_terminate_backend(pid)` using the
  `pid` from that query; jmdn then starts at its next attempt. Do not end an
  `autovacuum worker` whose query ends in `(to prevent wraparound)`: it starts
  again at once; let it finish (an ordinary autovacuum gives way by itself).
  Do not end a `CREATE INDEX CONCURRENTLY` or `REINDEX` either: it leaves an
  INVALID index behind (rebuilt by startup, with writes blocked, if it is one
  of jmdn's). When the WARN says `a CREATE INDEX (or REINDEX) is in progress
  on table ...`, the attempt did not wait at all: follow the build with
  `SELECT pid, datname, relid::regclass, command, phase, blocks_done, blocks_total FROM pg_stat_progress_create_index;`
  (`relid` shows only to a superuser, a member of `pg_read_all_stats` or the
  build's own role) and let it finish; jmdn starts at its next attempt after
  that.
  Only lock waits are bounded, each on its own: the index build itself may take
  longer than 30 s.
  If `lock_timeout` is also set for the database role or the database
  (`SHOW lock_timeout` in a plain session), the other ThebeDB startup steps can
  fail the same way. They are retried too, and the hint then names "a ThebeDB
  startup step other than the schema migration" instead of claiming a
  rollback of the migration; remove that setting
  (`ALTER ROLE ... RESET lock_timeout`).
  **Not bounded: ThebeDB's own startup steps.** `thebedb.New` runs
  `InitSchema` (`CREATE TABLE IF NOT EXISTS` on its own tables
  `__sys_projection_state`, `__sys_quarantine`, `projection_state`) before
  the migration and the divergence reads (`SELECT`s on `__sys_quarantine` and
  `__sys_projection_state`) after it. Each runs on the pool with no
  `lock_timeout`, and ThebeDB v0.2.0 offers no way to set one on them short of
  a pool-wide setting, which jmdn does not use (it would bound every query
  of the node). On a database already set up, `InitSchema` takes no lock on
  those tables (only ACCESS SHARE on the schema; checked on PG 16 by
  `TestThebeInitSchemaDoesNotWaitOnTableLocks_PG`), so it can wait only
  behind a `DROP SCHEMA` / `ALTER SCHEMA`, or on a first boot behind another
  session creating the same table. The divergence reads wait only behind an
  ACCESS EXCLUSIVE lock on those two tables (`VACUUM FULL`, `TRUNCATE`,
  `ALTER TABLE`). Only ThebeDB uses these tables, so neither is expected; if
  one happens, startup hangs silently after `thebedb: sql engine OK`, with no
  WARN and no retry, and the second query above does not show it (it looks
  for the migration's session): list the waiting session with
  `SELECT pid, wait_event_type, left(query, 80) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock';`
  and its blockers with `SELECT pg_blocking_pids(<that pid>);`.
- Default total is 24 connections per node (was 10). Check `max_connections`
  on any Postgres shared by several nodes.

## Not covered here

- **Consensus apply is not split from JSON-RPC** (both on `read`). Most DB_OPs
  helpers call `getHandle(nil)` and ignore their connection argument, so routing
  apply separately means making those honor `conn` first.
- Contract-state reads (cassata) stay on the write pool's `*sql.DB`.
- FastSync items from the RCA: session admission control, context in
  `AccountNonceIterator`, retry backoff/jitter (JMDN-FastSync repo).
