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
  `idx_accounts_address_lower` if it is still there. Let a CONCURRENTLY build
  finish before restarting jmdn: while it runs, startup waits on its lock and
  fails on the lock timeout below.)
- **A failed CONCURRENTLY build is handled at startup.** It leaves an INVALID
  index under the name, which `IF NOT EXISTS` would skip. The startup migration
  now drops an invalid `idx_accounts_address_lower_leaf` or `idx_accounts_nonce`
  first and rebuilds it (a normal, write-blocking build, as on a first boot),
  and drops `idx_accounts_address_lower` only once the new index exists and is
  valid. Nothing to do by hand; Postgres logs `jmdn migration: dropping invalid
  index ...` as a WARNING when it happens.
- **Startup lock timeout (30 s).** The startup migration runs as one
  transaction with `SET LOCAL lock_timeout = '30s'`. If another session holds a
  lock on a jmdn table (an open or idle-in-transaction session, a long query, a
  backup, a CONCURRENTLY build still running), the migration fails after 30 s
  instead of hanging, the whole migration is rolled back (no schema change is
  applied), and jmdn exits with `FATAL thebedb: db init failed: ... lock timeout`
  followed by a `FATAL thebedb: the startup schema migration waited ...` hint.
  systemd restarts it (exit 1), so it keeps retrying until the lock is free.
  To find the session holding the lock, run in `psql` on the node's database:
  ```sql
  SELECT l.relation::regclass, l.mode, a.pid, a.state, a.xact_start, a.query
    FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
   WHERE l.relation IS NOT NULL AND a.datname = current_database() AND a.pid <> pg_backend_pid();
  ```
  Let it finish, or end it with `SELECT pg_terminate_backend(pid)` using the
  `pid` from that query; jmdn then starts on its next restart. Only lock waits
  are bounded: the index build itself may take longer than 30 s.
- Default total is 24 connections per node (was 10). Check `max_connections`
  on any Postgres shared by several nodes.

## Not covered here

- **Consensus apply is not split from JSON-RPC** (both on `read`). Most DB_OPs
  helpers call `getHandle(nil)` and ignore their connection argument, so routing
  apply separately means making those honor `conn` first.
- Contract-state reads (cassata) stay on the write pool's `*sql.DB`.
- FastSync items from the RCA: session admission control, context in
  `AccountNonceIterator`, retry backoff/jitter (JMDN-FastSync repo).
