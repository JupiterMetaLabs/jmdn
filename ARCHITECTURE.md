# JMDN Architecture

JMDN is the JMDT network's peer-to-peer node. It discovers peers over libp2p,
forwards submitted transactions to the Mempool Routing Engine (MRE), runs
committee-based consensus (AVC) on blocks that Ordo, JML's block builder,
submits to it, validates and applies blocks, stores chain and account state in
ThebeDB, and serves Ethereum-compatible and node-management APIs.

The design of the whole network is described in the
[JMDT whitepaper v3.0](./docs/JMDT-WP.pdf). For setup see
[GETTING_STARTED.md](./GETTING_STARTED.md) and [DOCKER.md](./DOCKER.md). For ports see [PORTS.md](./PORTS.md).

## Block lifecycle

```mermaid
flowchart TB
    U(["Client / wallet"])
    F["RPC & APIs<br/>gETH facade · explorer"]
    R["MRE<br/>sharded mempool"]
    O["Ordo<br/>block builder"]
    A["Auspex<br/>STARK prover"]
    G["Block ingress<br/>gRPC · HTTP"]
    S["Sequencer<br/>AVC consensus"]
    B["Buddy committee<br/>up to 7 nodes"]
    T[("ThebeDB")]
    P["Peer nodes<br/>verify + apply"]
    C[["JMDTSettlement<br/>Ethereum L1"]]

    U -->|eth_sendRawTransaction| F
    F -->|checked tx| R
    R -->|pending txs| O
    O <-->|"block · proof"| A
    O -->|proven block| G
    O -->|"range commit<br/>3 of 4 attesters"| C
    G -->|accepted block| S
    S <-->|BLS votes| B
    S -->|finalised block| T
    S -->|block + certificate| P
    T -.->|state reads| F

    classDef jmdn stroke:#7fb0e8,stroke-width:2px
    classDef svc stroke:#e0b872,stroke-width:2px,stroke-dasharray:5 4
    classDef l1 stroke:#8fcf9f,stroke-width:2px
    class F,G,S,T,B,P jmdn
    class R,O,A svc
    class C l1
```

Blue boxes run inside a JMDN node, amber dashed boxes are JML services that run
outside it, and green is Ethereum mainnet. The dotted line is the read path.

1. Transactions arrive through the Ethereum JSON-RPC facade (`gETH/`) or the
   block API (`Block/`), pass the checks in `Security/`, and are forwarded over
   gRPC to the MRE, which places each one on a mempool shard. The node keeps no
   mempool of its own; the MRE client and its protos are in `Block/` and
   `Mempool/proto/`.
2. Ordo, an external service that was formerly called the Orchestrator, pulls
   pending transactions from the MRE, keeps each sender's nonces contiguous,
   attaches an Auspex proof and submits the block to a node through
   `BlockService.ProcessBlock` (gRPC) or `POST /api/process-block` (HTTP). The
   node rejects a block that has no transactions or is not marked `verified`,
   refuses a height that is already committed, or already in consensus
   (`internal/proposalguard/`), and can return transactions it refuses so that
   Ordo requeues or drops them.
3. The sequencer (`Sequencer/`) runs consensus on the accepted block and asks a
   committee of buddy nodes (`AVC/`) to vote. The committee is derived from a
   signed seed-node snapshot (`seednode/`) and a seed built from beacon entropy
   (RANDAO and VDF), the previous block hash, the height and the round's period.
   The beacon is installed only when `JMDN_AVC_VDF_MODULUS_HEX`,
   `JMDN_AVC_VDF_GROUP_NAME` and `JMDN_AVC_VDF_DIFFICULTY_T` are set
   (`Sequencer/beacon_install.go`), as they are on mainnet; without them the
   node falls back to a fixed salt.
4. Each vote is a BLS signature bound to the block hash, chain id and height.
   A block certificate needs a `2f+1` quorum over the authenticated committee:
   5 of the 7 seats (`config.MaxMainPeers`).
5. The block and its certificate are propagated (`messaging/`, `blockgossip/`).
   Receivers recompute the canonical block hash and transaction root
   (`consensushash/`), verify the certificate, enforce parent/height linkage,
   record equivocation, and apply the block to ThebeDB.
6. Ordo commits ranges of finalised blocks to the settlement contract on
   Ethereum and reports each commitment to the node (`POST /api/l1-commit`,
   `POST /api/l1-commit-range`). `l1finality/` applies it and gossips it to
   peers, with sender authentication in `internal/l1auth/`.

## Storage

ThebeDB is the only storage backend.

- **KV log (BadgerDB, embedded)**: the append-only canonical record of blocks,
  transactions and accounts. Path: `thebe.kv_path`.
- **SQL projection (PostgreSQL)**: queryable tables derived from the KV log,
  used by JSON-RPC and the explorer. DSN: `thebe.sql_dsn` / `THEBE_SQL_DSN`.
- **Redis**: account sync queue.

`DB_OPs/` holds the node's storage operations (accounts, blocks, receipts,
consensus lock ledger, sync anchor, equivocation store). ThebeSync, the sync
engine that replaced the immudb-era FastSync in v3, is `thebesync/`: it adapts
the JMDN-FastSync library. Every node serves blocks to peers over ThebeSync.
When `fastsync.enabled` is true (the settings keep the old name),
`internal/syncmonitor/` periodically reports the node's tip height and state
root to the seed node and compares them with the seed node's view (with no
seed node configured, it samples peers instead); with `fastsync.enable_catchup` also set (never on the sequencer), it
triggers catch-up when the node falls behind. The shipped configs set
`fastsync.enabled: false`; on mainnet it is switched on so nodes report their
height and state root to the seed node. `FastsyncV2/` is the legacy FastSync
engine, kept only to serve nodes on older releases
(`fastsync.serve_legacy`, off by default); it will be retired in an upcoming
release.

## Consensus details

- **Sequencer** (`Sequencer/`): proposes the block it received from Ordo to the
  committee and drives the consensus state machine. `internal/proposalguard/`
  admits at most one proposal per height.
- **Committee** (`messaging/committee_v2.go`, `AVC/BuddyNodes/`): seats the
  round's committee from the authenticated snapshot using the selection
  functions in the `avc` module (`consensus.flags.committee_v2`, on by
  default), and handles vote message passing and vote authorization. An operator
  `block_buddy` blocklist is subtracted from the eligible set. The earlier
  VRF-based selector remains in `AVC/NodeSelection/`.
- **Signing ledger** (`internal/roundlock/`): a buddy records what it signed at
  each height before releasing a vote, so it does not sign two different blocks
  at the same height, including across restarts.
- **BLS** (`AVC/BLS/`): vote signing and verification. Several vote-domain
  versions are accepted during a rollout, chosen by version precedence.
- **BFT engine** (`AVC/BFT/`): signed PREPARE/COMMIT exchange; `f = (n-1)/3`.
- Verification is fail-closed: with no committee source, a source error or an
  empty eligible set, the node rejects the certificate.

## Package map

| Area | Packages |
| --- | --- |
| Entry point | `main.go` — wires the libp2p host, ThebeDB, gRPC/HTTP servers, sync, metrics and consensus |
| Networking | `node/`, `Pubsub/`, `messaging/`, `blockgossip/` |
| Consensus | `Sequencer/`, `AVC/`, `consensus/`, `internal/roundlock/`, `internal/votecheck/`, `internal/proposalguard/`, `internal/sequencerid/` |
| Validation | `Security/`, `consensushash/` |
| State and sync | `DB_OPs/`, `thebesync/`, `FastsyncV2/`, `internal/syncmonitor/`, `l1finality/` |
| Execution | `SmartContract/`, `execbridge/` |
| APIs | `gETH/` (JSON-RPC 8545, WebSocket 8546, gRPC), `Block/` (HTTP + gRPC), `explorer/`, `CLI/`, `DID/`, `txstatus/` |
| Peer registry | `seednode/` (registration, committee snapshots, reputation push), `internal/reputation/` |
| Security plumbing | `pkg/gatekeeper/` (auth and admin tokens, rate limits, TLS), `CA/` |
| Cross-cutting | `config/` (settings, protocol IDs, pubsub topics), `logging/`, `metrics/`, `shutdown/`, `profiler/`, `helper/` |

## External services

JMDN works with these services, which live outside this repository:

| Service | Role |
| --- | --- |
| Ordo | JML's block builder (formerly the Orchestrator). Pulls transactions from the MRE, gets each block proven by Auspex, submits it to JMDN, and commits finalised ranges to Ethereum |
| Mempool Routing Engine (MRE) | Places each transaction on a mempool shard chosen by the sender's address and serves pending transactions to Ordo |
| Auspex | JML's zkVM, which proves blocks before Ordo submits them |
| Settlement contract | Ethereum contract that records committed ranges of JMDT blocks |

## Configuration

Settings load in this order, later wins: built-in defaults, `jmdn.yaml`
(`/etc/jmdn/` first, then the working directory), `JMDN_`-prefixed environment
variables, then command-line flags. `jmdn_default.yaml` is the shipped
template; the schema is in `config/settings/`.

Protocol IDs and pubsub topic names live in `config/constants.go`. Changing a
wire protocol or its version affects network compatibility.

## Observability

- Prometheus metrics on `ports.metrics` (disabled by default), with Grafana
  dashboards in `grafana/`.
- Structured logging via `logging/`, with console, file and OpenTelemetry
  outputs configured under `logging:` in `jmdn.yaml`.

## Further reading

- [CLI_COMMANDS.md](./CLI_COMMANDS.md) — operator commands
- [explorer/API_DOCUMENTATION.md](./explorer/API_DOCUMENTATION.md) — explorer REST API
- [SmartContract/README.md](./SmartContract/README.md) — EVM module
- [docs/audit/](./docs/audit/) — consensus and storage reviews and incident write-ups
