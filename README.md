# JMDT - Decentralized Node

**JMDT Layer 2 Blockchain - The Truth Layer for all information.**

Restoring authenticity in digital infrastructure by privately verifying humans, and decentralising their data.

**Whitepaper**: [JMDT White Paper (PDF)](./docs/JMDT-WP.pdf)

[![CERT-IN Security Audit](https://img.shields.io/badge/CERT--IN_Audit-Passed-brightgreen?logo=shield&logoColor=white)](./audits/2026-03-terasoft-certin-vapt/VERIFICATION.md)
[![Auditor](https://img.shields.io/badge/Auditor-Terasoft_Technologies-blue)](./audits/2026-03-terasoft-certin-vapt/TERA_CERT-IN_03_2026_CR_16_Certificate.pdf)
[![CI](https://github.com/JupiterMetaLabs/jmdn/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/JupiterMetaLabs/jmdn/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/JupiterMetaLabs/jmdn?include_prereleases)](https://github.com/JupiterMetaLabs/jmdn/releases)
[![License](https://img.shields.io/github/license/JupiterMetaLabs/jmdn)](./LICENSE)
[![Go](https://img.shields.io/github/go-mod/go-version/JupiterMetaLabs/jmdn)](./go.mod)
[![Whitepaper](https://img.shields.io/badge/Whitepaper-v3.0-blueviolet)](./docs/JMDT-WP.pdf)

Jupiter Meta Data Token Chain (JMDT) is a modular, Ethereum-based Layer 2 (L2) blockchain protocol designed to address the scalability, privacy, and compliance limitations of traditional blockchain systems. Built with Zero-Knowledge Proofs (ZKPs), Decentralized Identity (DID), and our own proprietary Asynchronous Validation Consensus (AVC), JMDT delivers a high-performance, privacy-preserving infrastructure tailored for both decentralized applications and enterprise-grade solutions.

## Vision and Mission

> “Building the truth layer for human intelligence—where verified humans own their data, enterprises access verified insights, and privacy is absolute.”

We are enabling a single source of truth for all human information. A next-gen blockchain infrastructure where decentralized identities, zero-knowledge proofs, and verifiable computation allow us to redefine how data is owned, controlled and monetized without compromising compliance across digital platforms.

**Privacy-first. Truth-verified. Human-owned. Decentralized by design.**

## Architecture

JMDT runs in three layers:

- **Layer 1, Ethereum:** the JMDTSettlement contract on Ethereum mainnet records committed ranges of JMDT blocks once three of its four attesters sign them.
- **Layer 2, the JMDT network:** JMDN nodes (this repo) serve the Ethereum JSON-RPC interface, run AVC consensus on blocks that Ordo builds, and store state in ThebeDB.
- **Layer 3, applications:** SuperJ and Hercules share a data lake, which is still work in progress and is the starting point of the planned Layer 3 DAG.

How a transaction becomes a finalised block:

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

Blue boxes run inside a JMDN node, amber dashed boxes are JML services that run outside it, and green is Ethereum mainnet. The dotted line is the read path.

1. A wallet sends a transaction to a node's Ethereum JSON-RPC facade. The node checks it and forwards it to the Mempool Routing Engine (MRE), which keeps each sender's transactions together and in nonce order.
2. Ordo, JML's block builder, takes pending transactions from the MRE, forms a block, gets a STARK proof for it from Auspex, and submits it to a node.
3. The node's sequencer seats a committee of up to seven nodes. A block is final once a two-thirds quorum of the seats (5 of 7) signs it with BLS; it is then written to ThebeDB and gossiped to peers.
4. Ordo commits ranges of finalised blocks to the JMDTSettlement contract on Ethereum.

Package layout and the details of each step are in [ARCHITECTURE.md](./ARCHITECTURE.md). Every component is described, with its status, in the [whitepaper](./docs/JMDT-WP.pdf).

## Technology Stack

- **AVC consensus**: JML's two-phase BFT protocol. Committees of up to 7 nodes are drawn from a signed seed-node snapshot and a RANDAO and VDF beacon; votes are BLS signatures bound to the block hash, chain id and height, with a `2f+1` quorum.
- **Auspex**: JML's FRI-based STARK prover. Today its proofs show that blocks are correctly formed and hash-linked; they are not yet verified on Ethereum.
- **EVM**: go-ethereum's EVM, with every fork from Homestead through Shanghai active. Wallets and Solidity tooling work unchanged over JSON-RPC and WebSocket.
- **ThebeDB storage**: an append-only key-value log in BadgerDB, projected into PostgreSQL for queries.
- **ThebeSync**: node-to-node block sync on ThebeDB, which replaced the immudb-era FastSync in v3.
- **Decentralized identity**: every account has a `did:jmdt` identifier derived from its address ([method spec](https://docs.jmdt.io/docs/did-jmdt-method)).
- **libp2p networking**: GossipSub for blocks and votes, TCP and QUIC transports secured by TLS 1.3.

## Roadmap

These are designed but not built yet; target dates are in Section 14 of the [whitepaper](./docs/JMDT-WP.pdf):

- the Layer 3 DAG for per-organisation private networks;
- verifying Auspex proofs on Ethereum, and extending them to validity proofs;
- slashing for provable misbehaviour such as double-signing;
- on-chain governance by JMDT holders;
- decentralised block production by rotating JMDN proposers.

Staking is built but off by default; turning it on for mainnet is planned for Q4 2027.

## Running a Node

### Requirements

- **OS**: Linux (Ubuntu/Debian, RHEL/CentOS, Arch, Alpine) or macOS for development
- **Architecture**: x86_64, ARM64 or ARMv7
- **Memory / disk**: 2 GB RAM, 10 GB free disk minimum
- **Go**: the version in `go.mod`; CGO and GCC are required
- **PostgreSQL**: ThebeDB's SQL projection
- **Redis**: account sync queue
- **Yggdrasil**: optional mesh messaging

### Quick start (from source)

```bash
sudo ./Scripts/setup_dependencies.sh
./Scripts/build.sh
sudo mkdir -p /etc/jmdn
sudo cp jmdn_default.yaml /etc/jmdn/jmdn.yaml
sudo nano /etc/jmdn/jmdn.yaml
./jmdn
```

The node reads `jmdn.yaml` from `/etc/jmdn/` or the working directory. Most
settings can also be overridden with `JMDN_`-prefixed environment variables.
Set the PostgreSQL connection in `thebe.sql_dsn` (or `THEBE_SQL_DSN`).

For systemd services, snapshot bootstrap and troubleshooting, see
**[GETTING_STARTED.md](./GETTING_STARTED.md)**. For the container stack
(node + PostgreSQL + Redis), see **[DOCKER.md](./DOCKER.md)**.

### Common flags

Run `./jmdn --help` for the full list. Ports set here override `ports:` in `jmdn.yaml`.

| Flag | Description | Default |
| --- | --- | --- |
| `-seednode <host:port>` | Seed node gRPC URL for peer registration | `""` |
| `-alias <name>` | Peer alias registered with the seed node | `""` |
| `-api <port>` | Explorer API (0 = disabled) | `0` |
| `-facade <port>` | Ethereum JSON-RPC | `8545` |
| `-ws <port>` | Ethereum WebSocket RPC | `8546` |
| `-metrics <port>` | Prometheus metrics (empty = disabled) | `""` |
| `-chainID <id>` | Chain ID | `7000700` |
| `-cmd <command>` | Run one CLI command against a running node and exit | `""` |
| `-version` | Print version information and exit | `false` |

Operator commands (`listpeers`, `stats`, `dbstate`, `fastsync`, `catchup`, ...)
are documented in **[CLI_COMMANDS.md](./CLI_COMMANDS.md)**.

## Documentation

| Document | Contents |
| --- | --- |
| [GETTING_STARTED.md](./GETTING_STARTED.md) | Install, configure and run a node from source |
| [DOCKER.md](./DOCKER.md) | Docker / Docker Compose deployment |
| [PORTS.md](./PORTS.md) | Every port, its exposure and firewall guidance |
| [CLI_COMMANDS.md](./CLI_COMMANDS.md) | Operator CLI commands |
| [ARCHITECTURE.md](./ARCHITECTURE.md) | Package layout and data flow |
| [explorer/API_DOCUMENTATION.md](./explorer/API_DOCUMENTATION.md) | Explorer REST API |
| [Block/README_GRPC.md](./Block/README_GRPC.md) | Block gRPC server |
| [SmartContract/README.md](./SmartContract/README.md) | EVM and smart contract module |
| [docs/quickstart-foundry.md](./docs/quickstart-foundry.md) | Using Foundry against a JMDT node |
| [CONTRIBUTING.md](./CONTRIBUTING.md), [RELEASING.md](./RELEASING.md), [CHANGELOG.md](./CHANGELOG.md) | Development workflow, releases, history |
| [docs/audit/](./docs/audit/) | Consensus and storage design reviews and incident write-ups |

## Security

JMDN has been independently audited by [Terasoft Technologies](https://www.terasoft.in), a **STQC & CERT-IN empaneled** test laboratory. The source code review covered 69,000 lines of Go, following OWASP Secure Coding Guidelines and CERT Secure Coding Standards.

**Certificate**: [TERA/CERT-IN/03/2026/CR/16](./audits/2026-03-terasoft-certin-vapt/TERA_CERT-IN_03_2026_CR_16_Certificate.pdf) — issued 12 March 2026, covering release [v1.1.0](https://github.com/JupiterMetaLabs/jmdn/releases/tag/v1.1.0).

All identified findings were remediated and verified closed. See [`audits/2026-03-terasoft-certin-vapt/VERIFICATION.md`](./audits/2026-03-terasoft-certin-vapt/VERIFICATION.md) for independent verification instructions and checksum matching.

The full VAPT report is available on request — contact security@jupitermeta.io.

To report a vulnerability, see [SECURITY.md](./SECURITY.md).

---
**Document Version**: Based on JMDT White Paper 3.0 | Updated Dec 2026
**Copyright**: © 2026 JMDT | Jupiter Meta Labs Foundation | Seychelles