# Changelog

All notable changes to JMDN are documented in this file.

Format based on [Keep a Changelog](https://keepachangelog.com/),
adhering to [Semantic Versioning](https://semver.org/).

## [Unreleased]

### Added

- **JSON-RPC request metrics: `jmdn_rpc_requests_total{method,outcome}` and `jmdn_rpc_request_duration_seconds{method}`.** One count and one timing per call answered by the HTTP and WebSocket JSON-RPC facade, each batch member included, recorded beside the access log line. `method` is bounded to the methods the facade dispatches (anything else is `other`) and `outcome` is one of `ok`, `reverted`, `client_error`, `server_error`, `error`, from the answer's error code, so the series count stays fixed. The access log line is unchanged. Docs: `docs/metrics.md` (JSON-RPC request metrics). Tests: `gETH/Facade/rpc/request_metrics_test.go`.

### Changed

- **A transaction refused for its own content is logged once, at WARN, instead of as several ERROR lines.** A raw transaction with a nonce below the account's, a bad signature, a hash that does not match its contents, the wrong chain, an unknown sender, too little balance, a malformed body or a broken submission or gas rule was logged at ERROR by each layer it passed (three to four lines per refused transaction). `Block.SubmitRawTransaction` now writes one WARN line, `Transaction rejected`, with the reason, the transaction hash, sender, nonce and origin; `eth_sendRawTransaction` bytes that do not decode to a signed transaction get the same line from the JSON-RPC service, and a Block API submit body that is not a transaction logs `Invalid transaction format` at WARN. A fault of this node during submission (an account store or cache read that failed, missing configuration) stays at ERROR. Refusals are told apart by type (`Security.ErrTxRejected`, `Security.RejectionError` with a reason), not by error text. A failed `eth_estimateGas` caused by the request (a revert, out-of-gas, an unreadable value or input) logs at DEBUG; a failure to open state or the EVM wrapper's gas accounting (`evm.ErrGasOverflow`) stays at ERROR. Error texts and answers returned to clients are unchanged, as is block validation, which still logs a refused block's transaction at its own boundary. Tests: `Security/rejection_test.go`, `Block/tx_rejection_test.go`, `SmartContract/internal/router/estimate_rejection_test.go`.

- **SECURITY.md:** the Security Hall of Fame credits another reporter.

## [3.0.0-rc.2] - 2026-12-30

Second release candidate of v3.0.0, tagged on `release/3.0.x`. This upgrade activates `consensus.tx_gas_rules_height` on mainnet at block `34900`. It was set on the JMDT-operated sequencer and validators with this upgrade on 2026-12-30; any other node that applies blocks must carry that height before it applies block `34900` (Upgrade notes). Since rc.1: the shipped mainnet profiles (`jmdn_default.yaml`, `jmdn_exchange.yaml`) carry mainnet's consensus activation heights; jmdn refuses a config file that writes one setting twice in any spelling (nested and dotted, or keys that differ only in letter case) or that leaves a section empty next to a dotted key below it (an empty `consensus:` beside `consensus.header_binding_from_height: 24800`), and names the keys to merge, so check hand-edited files before upgrading (Upgrade notes); `consensus.reward_split_enabled` is replaced by `consensus.reward_split_from_height`, which must stay `0`, and legacy follow mode is removed: `consensus.reward_split_enabled` or `consensus.legacy_follow.enabled` left off (`false`) starts with a warning, and a value that turns either on stops jmdn at start; the old FastSync engine (`/fastsync/v1` serving, `fastsync.serve_legacy`) is removed and jmdn no longer connects to Redis; the block channels accept only block messages; `jmdt_getDID` also resolves DIDs from an issuer's on-chain DID registry (`rpc.did_registries`, set per RPC node); the node no longer opens port `15054` (the unused gETH gRPC server is removed) or `15056` (the Smart Contract service runs in-process), and the `-geth` and `-smart` flags only log a warning through the node's logger; the SmartContract `DeployContract` RPC is retired and the unsigned same-host contract-creation path is removed; invalid logging settings stop jmdn with a message instead of a panic; ordinary RPC requests, among them lookups of a transaction or block hash the node does not know, log at DEBUG instead of ERROR; validators no longer run an unused vote re-tally; dependencies are updated (ion v0.5.2, OpenTelemetry Go 1.48.0, grpc 1.86.0); SECURITY.md marks v2.0.x unsupported and adds a Security Hall of Fame. `consensus.new_recipient_gas_from_height` stays `0` (off) on mainnet. Protocol IDs and pubsub topics are rc.1's, so rc.1 and rc.2 nodes interoperate and nodes can be upgraded one at a time; the tx gas rules height is the one value that must be in place on every node by a deadline. No schema change and no change to the systemd unit.

### Added

- **New fleet-agreed activation height `consensus.reward_split_from_height` (env `JMDN_CONSENSUS_REWARD_SPLIT_FROM_HEIGHT`), `0` (off) by default; in this release any other value is refused at start.** Activation waits for the paid signer set to be bound into consensus: the split pays the validators that signed the previous block's certificate as each node stored it, and no hash covers that certificate, so a node holding a different valid certificate (for example one a sync peer served) would derive a different split and stop. Until that binding exists, and until a certified wrong split can no longer be committed on the sequencer, the split ships inert: jmdn refuses to start with a non-zero value, from the YAML or the environment, and every path reads the height as 0, so nothing is built or recomputed (docs: "Open before activation"). Once activated, from this height each block's `FeeRecipients` pays the block's gas-fee coinbase share to the reward addresses (`consensus.reward_address`) of those signers, weighted by each address's balance after the previous block (`config.StakeWeight`); the sequencer builds the split and every node that applies the block, on live receive and on catch-up sync, recomputes it and rejects a block whose split differs (`feerecipients_mismatch`, or `feerecipients_prevcert` / `feerecipients_underivable` when it cannot be derived, including when the anchored committee pool the previous block's signers are checked against cannot be read; on live receive these two, and a mismatch found while an apply of the same height ran or this node's committed tip moved during the check, count as local faults: the block is refused but the sender is not timed out). The sequencer cannot pay anyone outside those signers or change a weight, but it chooses which quorum-sized subset of the YES signers the previous block's certificate holds. Below the height a block must carry no split (`feerecipients_unsupported`) and nothing is recomputed, so blocks already on the chain are never re-checked against reward addresses bound later. Signers with no bound address are left out; when no signer has one the split is empty and the coinbase gets the whole share, as today. Activation will also require block linkage (`consensus.flags.enforce_block_linkage`), header binding active at or below the height (`header_binding_from_height`, so the split is covered by the consensus hash the committee signs), the selection period of the block before it chain-anchored (`committee_anchor_activation_height`, so reward addresses are read from an anchored committee snapshot on the chain, never from the seed's current one), compact certificates active at or below that block (`compact_certificate_from_height`), and committee v2 and `thebe.enabled` on. Docs: `docs/STAKING-REWARDS-DESIGN.md`. Tests: `messaging/reward_split_test.go`, `messaging/reward_split_signer_pool_test.go`, `Block/reward_split_build_test.go`, `config/settings/reward_split_test.go`.

### Changed

- **The block channels (direct block stream and block gossip topic) handle only block messages.** A message that is not a `zkblock` carrying a block is dropped on receipt (`BlocksRejectedCounter` reason `unsupported_message`) instead of being recorded as seen and passed to the explorer notification hook. A certificate-only envelope is checked after its cached proposal is swapped in, as before. The sequencer sends nothing else on these channels, so block delivery is unchanged. Duplicate-suppression keys for any other message now live in their own namespace (`msg:tx:`, `msg:nonce:`), separate from block keys (`zkblock:<consensus hash>`). Test: `messaging/non_block_dedup_test.go`.

- **The node no longer opens port 15056.** The JSON-RPC service reached the Smart Contract service over a loopback gRPC connection to `ports.smart` (default `15056`) inside the same process. It now calls the same handlers directly (`SmartContract/pkg/client.NewInProcess`): each request and response is still copied through its protobuf encoding and errors keep their gRPC status codes, and a call still returns `DeadlineExceeded` at the caller's deadline even when the work runs on, so `solc_compile`, `eth_call`, `eth_estimateGas`, `eth_getCode` and `eth_getStorageAt` answer as before. The contract service always starts, and the JSON-RPC and WebSocket servers start after it has registered (bounded wait, 30 s); until it is registered, or if it failed to start, those five methods return an error: `eth_getStorageAt` no longer answers a zero slot and `eth_estimateGas` no longer estimates a contract call as a plain transfer in that case. `eth_getCode` now answers `0x` only when the address has no code; a failed code read is an error (logged once at ERROR, with a generic message to the caller) instead of `0x`, and `eth_estimateGas` returns that error instead of a plain-transfer estimate. A caller that cancels, or whose own deadline passes, during that read gets an error that says so, and it is not logged as a failure of the node. `ports.smart`, `binds.smart` and the `-smart` flag are ignored by the node (a `-smart` on the command line logs one warning); only the standalone `SmartContract/cmd` binary still serves gRPC on that port. Block apply, contract state and deployed contracts are unchanged: block apply runs the EVM directly and never used this port. Docs: PORTS.md, `SmartContract/README.md`. Tests: `SmartContract/pkg/client/inprocess_test.go` (same responses and error codes as a real gRPC connection; requests and responses are copies; cancelled and expired contexts; a handler that ignores its context still returns at the deadline), `gETH/Facade/Service/contracts_unavailable_test.go`, `gETH/Facade/Service/getcode_errors_test.go`, `gETH/Facade/rpc/getcode_request_ended_test.go`.

- **`consensus.reward_split_enabled` is removed; a node that still sets it, or `JMDN_CONSENSUS_REWARD_SPLIT_ENABLED`, to `true` refuses to start** with a message naming `consensus.reward_split_from_height`, as it does for any value that does not read as false. Set to `false` (or `0`, or an empty variable) it is ignored: jmdn starts and logs one warning naming the key, where it is set, and `consensus.reward_split_from_height`, because off is what this release does. The boolean applied to every height, so it could not be turned on on a running chain: nodes in different states reject each other's blocks, and blocks built while it was off would be re-checked against addresses bound later. Its default was off and no shipped config set it; a node that ran with it off applies the same blocks with `reward_split_from_height: 0`. jmdn finds the key in every form it reads a key from the file: nested under `consensus:`, dotted (`consensus.reward_split_enabled:`) and in any letter case; one occurrence that is not off is enough to refuse. The v3 node bootstrap (`Scripts/jmdn_v3base_node_bootstrap.sh`) now also stops when the config template still carries it, in any of these forms and with any value, and expects `reward_split_from_height=0` (`EXPECT_CONSENSUS`); it reads the `EXPECT_CONSENSUS` heights in the same forms, every occurrence must match, and like jmdn it stops on a template that sets one setting twice in any spelling or repeats a key. The shipped `jmdn_default.yaml`, `jmdn_testnet.yaml` and `jmdn_exchange.yaml` list `reward_split_from_height: 0`.
- **The sequencer stamps the FeeRecipients rule of each block's height on every proposal**: below `reward_split_from_height` it clears any split the block arrived with (the only split every node accepts there is an empty one), and from the height it derives the split through `messaging.ProposalFeeRecipients`, the same functions every node's check uses. From the height it also refuses a proposal unless its committed tip (the data-complete marker the ingress and vote gates read) is the block just below, so a parent it has not committed can never turn into an empty or stale split; the refusal is the same as any other consensus-field failure (`/api/process-block` `503`, gRPC `Unavailable`) and names the block it waits for. Below the height nothing changes.
- **jmdn refuses a config file that sets one setting twice, in any spelling**: two keys that differ only in letter case (`consensus:` next to `Consensus:`, or `header_binding_from_height` next to `Header_Binding_From_Height`), or a setting written both nested and dotted (`consensus: {header_binding_from_height: 24800}` next to `consensus.header_binding_from_height: 1`), at any depth and even when the values are equal. The message names both keys, where they are and the setting; merge them into one. jmdn reads keys regardless of letter case and of nested or dotted form, and of two such keys it kept one and silently ignored the other: for letter case a whole section, so a correct `consensus:` section next to a `Consensus:` one ran its activation heights at 0, and for nested and dotted one of two values. Distinct settings may still be written one nested and one dotted, including a dotted section beside the nested one (`consensus.flags: {enforce_block_linkage: false}` next to `consensus: {flags: {committee_v2: false}}`): jmdn reads both, and refuses only a setting written in both. A section key left empty (every line under it commented out) or given a plain value, next to a dotted key that sets something under it (an empty `consensus:` beside `consensus.header_binding_from_height: 24800`), is refused the same way: jmdn read the empty key over the dotted value on some starts. Two dotted keys under one section, and a section beside a dotted key for another setting, still load. The v3 bootstrap's template check applies the same rules. The standalone SmartContract server (`SmartContract/cmd`) also stops on a config file jmdn refuses, instead of starting on the compiled defaults (a missing `jmdn.yaml` still means the defaults). No shipped config has such keys. Tests: `config/settings/duplicate_settings_test.go`, `SmartContract/cmd/config_refusal_test.go`.
- **The shipped mainnet profiles carry mainnet's consensus activation heights.** `jmdn_default.yaml` (chain `7000700`, environment `mainnet`) listed every height as `0`, and `jmdn_exchange.yaml` had `contract_value_rules_height` and `evm_unstamped_account_revert_height` at `0` and no header-binding, compact-certificate or period-cap key, so a node started from either file would not follow the chain past those heights. Both now list `compact_certificate_from_height: 22500`, `locking_from_height: 0`, `header_binding_from_height: 24800`, `period_cap_raise_from_height: 22464`, `new_recipient_gas_from_height: 0`, `evm_unstamped_account_revert_height: 22464`, `contract_value_rules_height: 29050`, `tx_gas_rules_height: 34900` and `reward_split_from_height: 0`; every one of these that the v3 bootstrap's `EXPECT_CONSENSUS` checks has the same value there. They also list mainnet's `header_addresses` (from `24800`, coinbase and zkvm `0x7B6D0f267e869355D46D3407102429e260C8f7dF`), `sync_certificate_required_from: 22464`, `committee_anchor_activation_height: 22480` and `committee_epoch_seconds: 300` (the compiled default was `3600`). `committee_epoch_blocks` stays unset (compiled default `20`, as on mainnet). `seed_authority_bls_pub` and `sequencer_pinned_peer_id` stay operator-supplied and empty: jmdn refuses to start until `seed_authority_bls_pub` is set (committee v2 and committee anchoring both need it); `sequencer_pinned_peer_id` stays optional. No value in `jmdn_testnet.yaml` changes. An existing `/etc/jmdn/jmdn.yaml` is not touched. Test: `config/settings/shipped_heights_test.go` (both files write out every height and these settings, the reached values are pinned, and both equal `EXPECT_CONSENSUS`).
- **Dependencies are updated.** ion v0.5.2; the OpenTelemetry Go modules to 1.48.0 (`go.opentelemetry.io/otel` and the OTLP trace and metric exporters; the OTLP log exporters to 0.24.0), with `go.yaml.in/yaml/v3` 3.0.6, which they require; grpc 1.86.0; gin 1.13.0; prometheus client_golang 1.25.0; golang-jwt 5.4.0; go-sqlite3 1.14.55; bloom 3.7.3; `golang.org/x/crypto` 0.62.0, with `golang.org/x/net`, `x/sys`, `x/text`, `x/tools` and `x/mod` updated. protobuf is unchanged. Log export settings and the exported fields are unchanged; a log value that is not valid UTF-8 is now exported as bytes instead of failing its export batch. Metric names are unchanged.
- **SECURITY.md: v2.0.x is no longer supported,** and reports are accepted for v3.0.x only. A Security Hall of Fame section credits reporters, with their consent, once a fix is released and deployed. `release/2.0.x` is closed (RELEASING.md).

### Removed

- **Legacy follow mode is removed** (`consensus.legacy_follow`, `messaging/legacy_follow.go`, `thebesync/legacy_follow.go`). It let a node follow a sequencer running the previous release during the migration. A node whose config file sets `consensus.legacy_follow.enabled: true` (or any value that does not read as false, in any spelling of the key), or whose environment sets `JMDN_CONSENSUS_LEGACY_FOLLOW_ENABLED` to anything but false (an empty value included), now refuses to start with a message naming the key. `enabled: false` as earlier shipped files had it is ignored with one warning naming where it is set, like `consensus.reward_split_enabled: false`; the rest of the `legacy_follow` block is ignored. Nodes that had it off behave as before: every received block takes the normal path, and a block whose slot differs from its number is refused on live receive (`bad_slot`) as it already was. ThebeSync catch-up is unchanged. Tests: `config/settings/legacy_follow_removed_test.go`.
- **The old FastSync engine is removed** (`FastsyncV2/`, `/fastsync/v1` serving, `fastsync.serve_legacy`), together with the storage adapters and Redis account queue that only it used (`DB_OPs/Nodeinfo/`, the account sync worker started from `main.go`). Nodes on releases that still sync over `/fastsync/v1` can no longer pull from an upgraded sequencer; ThebeSync (`/fastsync/v4`) is the sync protocol. A config that still sets `fastsync.serve_legacy` loads and the key is ignored. jmdn no longer connects to Redis: `database.redis` is still accepted so existing configs and `Scripts/install_services.sh` keep working, and is not read. `Scripts/migrate_immudb_to_thebe.py` is removed. Dependencies dropped from `go.mod`: `github.com/redis/go-redis/v9`, `JMDN_Merkletree` and the `tidwall` WAL packages; `JMDN-FastSync` stays for ThebeSync.

- **The gETH gRPC server (`ports.geth`, default `15054`) is removed.** Nothing used it: the JSON-RPC and WebSocket facade (`ports.facade`, `ports.ws`) is served independently, and on nodes whose `security.services.eth_grpc` enabled TLS (the shipped `jmdn_default.yaml` and `jmdn_testnet.yaml`) it never started, logging `Failed to start gETH gRPC server` on every boot because no `eth_grpc` certificate is ever generated. That error line is gone. Removed with it: the `ports.geth` and `binds.geth` settings, the `eth_grpc` security service (from the compiled defaults and the shipped yamls), and the `gETH` root package and `gETH/proto`. Docs: `PORTS.md`.
- **The SmartContract service's `DeployContract` RPC is retired** and answers `Unimplemented`. It forwarded to the gETH gRPC server; the facade never called it. Deploy a contract with a signed contract-creation transaction through `eth_sendRawTransaction`. The facade's `eth_call`, `eth_estimateGas`, `eth_getCode` and `eth_getStorageAt` still use the SmartContract service, and this removal does not change them; their answers on a failed code read and while the contract service is not registered changed with the in-process change under Changed (`eth_getCode` and `eth_estimateGas` return an error on a failed code read; `eth_getStorageAt` and `eth_estimateGas` return an error while the service is not registered). `SmartContract/pkg/client` no longer has `DeployContract`, the dev scripts `SmartContract/deploy_contract.sh`, `compile_and_deploy.sh` and `demo_value_transfer.sh` are removed, and `SmartContract/grpcurl_commands.txt` and `SmartContract/README.md` show the supported deploy. Test: `SmartContract/internal/router/deploy_retired_test.go`.
- **Validators no longer re-tally each block's votes and try to send the result to the sequencer.** Every node that received a vote armed a 30 s timer, then tallied that block's votes again (reading every vote and verifying its BLS signature) and tried to send the result to the sequencer. The result never reached it: the node could not find the sequencer's peer, and nothing on the sequencer handled such a message. The sequencer certifies from the signed tallies it requests from the committee, as before, and validators still answer those requests. The per-round log lines of that path are gone, among them `Sending vote result to sequencer` (INFO) and `sendVoteResultToSequencer: sequencer peer not found — node is likely the sequencer itself` (WARN), as is the CPU spent on the extra tally. No wire or protocol change. (#357)
- **The unsigned contract-creation bypass for same-host callers is removed.** `SubmitRawTransaction` (Block API `/api/submit-raw-tx`) accepted an unsigned contract creation (`to` empty, no signature) attributed to any `from` when the caller was on loopback; its only producer was `DeployContract` through the gETH gRPC server. Every transaction now passes the full signature and hash checks. A retired `DeployContract` call no longer logs at ERROR. Tests: `Block/unsigned_deploy_rejected_test.go`, `Security/unsigned_contract_creation_test.go`.

### Fixed

- **A crash while a contract transaction is being saved no longer executes it twice.** Its contract state was saved before the recovery record existed, so a crash in between left the state changed with nothing recording it. When the block arrived again, a call ran on top of its own changes, a deployment failed its block, and a validator halted. All of the transaction's writes (contract state, accounts, marker, event logs, receipt) are now saved first as one recovery record of absolute values, and the next block apply or the next start finishes them from it. A write that fails while the node is running heals the same way instead of halting block apply. The record is one set of fixed keys, emptied after each transaction. Boot recovery now runs before the outbox worker starts. A block that fails again after such a transaction was completed, in the same process or after a restart, still refuses the rollback and halts. A block that meets another block's unfinished contract transaction at its last group commit is retried instead of halted. A block being rolled back that meets another block's unfinished contract transaction completes it first, so the rollback still runs. If the record cannot be completed for two minutes, block apply halts with a reason that says a restart completes it. Account reconciliation now refuses a block with an unapplied contract transaction instead of applying it as a plain transfer. Account sync now writes each account under the same lock as block apply, and completes a pending contract transaction first. No consensus change, no activation height and no schema change. Not covered: a crash between ThebeDB's SQL commit and its KV commit still makes the store refuse to open as diverged. Tests: `messaging/BlockProcessing/crash_recovery_gate_test.go`, `messaging/BlockProcessing/crash_recovery_review_gate_test.go`, `DB_OPs/contract_apply_record_test.go`. Docs: `docs/block-apply-halt.md`.
- **A sequencer that stops in the middle of a block finishes that same block at its next start.** The sequencer applies a certified block before any peer has it. After a crash part-way, with contract transactions or plain transfers, it kept what was already applied and proposed again; if the next block at that height held other transactions, its state fingerprint included the lost block and every validator rejected it, so the chain stalled until the sequencer was rebuilt. The certified block is now saved before its first write, and if the state holds part of it, boot applies and stores it before anything can be proposed. If the state holds none of it, boot drops it and the height is proposed again, so a node that stopped before applying never stores a block no other node has. If it cannot be finished while the state holds part of it, or if the crash hit its rollback, block apply halts with a reason that starts `producer:`; a rollback that completed is not taken for one that stopped part-way, also when its record could not be cleared. While running, a failed block whose rollback did not run is now also completed or halted instead of being built on. The saved block uses fixed keys that the next block overwrites, so it does not grow with the chain; it costs one extra write of the block per produced block. No consensus change, no activation height and no schema change. Tests: `messaging/BlockProcessing/crash_recovery_producer_gate_test.go`, `messaging/produced_block_kept_test.go`, `DB_OPs/produced_block_test.go`. Docs: `docs/block-apply-halt.md`.
- **`jmdt_getDID` resolves DIDs registered in an issuer's on-chain DID registry.** It answered only from the account row, and block apply writes `did:jmdt:metamask:<address>` for every new account, so a `did:jmdt:superj:<address>` DID registered in SuperJ's DIDRegistry contract returned `null` whenever the account was created by a transfer (on 29 December 2026, 388 of the 4,840 DIDs in the mainnet registry). New setting `rpc.did_registries`, a map of issuer to registry contract address (env `JMDN_RPC_DID_REGISTRIES="issuer=0x...,..."`, which replaces the map). For a `did:jmdt:<issuer>:<address>` whose issuer is listed, the node also calls `resolveDID(string)` on that contract, read-only, through the same in-process path as `eth_call`, with the DID's canonical form (`did:jmdt:<issuer>:<EIP-55 address>`), capped at 5 s. The account row holds the DID: the answer is as before, plus `"deactivated": true` when the registry reports it revoked. Only the registry holds it: `did` (EIP-55), `address`, `accountType` `did`, `created` and `updated` from the contract, and `deactivated` when revoked. Neither: `null`. Only the registry's `DID__NotFound` revert means "not registered"; any other revert, empty or short return data, a missing contract, an unavailable contract service, a timeout, a controller that is not the DID's address or a DID hash that is not keccak256 of the DID is `-32000`, never `null` and never an EVM revert (code 3). `deactivated` is left out when false, so an active DID's answer is byte-identical to before. Issuers not listed (`metamask`, the legacy `did:jmdn`, any other) cost no contract call. jmdn refuses to start on an issuer that is not `[a-z0-9]+`, the issuer `metamask`, or an invalid or zero address (spaces around an address are removed when the settings load; the error names `JMDN_RPC_DID_REGISTRIES` when the map came from it). The compiled default is empty (today's behaviour); `jmdn_default.yaml` and `jmdn_exchange.yaml` list `superj: 0xfB8496d86F2bD5B950dBf3134C39c3B70F8877F8` (mainnet) and `jmdn_testnet.yaml` lists `superj: 0x0435b75757dC36DD78125d7cFBB736a8A51ddd86` (testnet). Block apply, the accounts table, stored DIDs and consensus are unchanged. Docs: `docs/rpc-jmdt.md`. Tests: `gETH/Facade/Service/did_registry_test.go`, `gETH/Facade/rpc/did_test.go`, `config/settings/did_registries_test.go`.
- **Three ordinary client requests are no longer logged at ERROR.** On nodes serving RPC they filled the error log although the node was working: `eth_getCode` on an address without a contract, `eth_getLogs` refused for exceeding the configured limits, and `eth_getBlockByNumber` above this node's tip. They are now DEBUG; at `logging.level` info or lower the access line still records each call and its error code. JSON-RPC answers are unchanged, and no database read is added (the tip is the in-memory one behind `jmdn_block_height`). A failed read, and a block missing at or below the tip, stay at ERROR. A database failure during `eth_getCode`, until now logged as `contract not found`, is logged as `state read failed looking up contract code` with its cause. The SmartContract gRPC method `GetContractCode` answers `NotFound` instead of `Unknown` for an address without code. Tests: `gETH/Facade/Service/request_errors_test.go`, `SmartContract/internal/router/getcode_errors_test.go`.
- **Lookups of a transaction or block hash this node does not know are no longer logged at ERROR.** Wallets poll `eth_getTransactionReceipt` about once a second until a transaction is in a block, and the answer `null` for a transaction not yet mined filled the error log of the sequencer and of nodes serving RPC (on the sequencer, most of its log lines). That answer, `eth_getTransactionByHash` for a hash not in a block, and `eth_getBlockByHash` for a block hash this node does not have are now DEBUG and no longer record an error span; at `logging.level` info or lower the access line still records each call and its error code. JSON-RPC answers, and the error texts clients see (including the Block API's 404 body), are unchanged, and no database read is added. A failed read and a transaction whose block cannot be read stay at ERROR. With `tx_status.pending_tx_by_hash` on, a hash is DEBUG only when the status lookup was conclusive or was never sent (rate limited or circuit breaker open, both counted by `jmdn_tx_status_mempool_lookup_total`, or no mempool lookup configured); a mempool that was asked and did not answer is WARN (`mempool lookup inconclusive`; the circuit breaker bounds how often), and a failed status lookup is ERROR. A failed read during `eth_getTransactionReceipt`, of the transaction or of its in-flight flag, until now logged as `tx not yet mined`, is logged as `ReceiptByHash failed (returning null)` with its cause; the answer is still `null`. A failed in-flight flag read is no longer taken as "not in flight": only a missing key is. Tests: `gETH/Facade/Service/request_errors_test.go`, `DB_OPs/Tests/thebegateway/reader_test.go`.
- **Invalid logging settings now stop jmdn with a message instead of a panic.** An unknown `logging.level`, `logging.console.format`, `logging.otel.protocol` (case-sensitive: `grpc` or `http`) or `logging.otel.level`, an unusable `logging.otel.endpoint`, or a negative `logging.file` limit made the first log call panic with a stack trace, for a node start and for `jmdn -cmd`. jmdn now builds the logger right after loading its settings and, if that fails, prints `Refusing to start: invalid logging settings: ...` with the settings and their values and exits 1. The endpoint is named but its value is not printed, because it can hold credentials; the panic could print it. If OTLP export is on but its resource attributes cannot be detected (for example the process user has no passwd entry, as with `docker run --user`), the message says so and gives that cause instead of pointing at the endpoint. The same values are accepted and refused as before, and `logging.otel.*` still matters only while export is on with an endpoint. Tests: `logging/otelsetup/newion_test.go`, `logging_refusal_test.go`.

### Upgrade notes

- **`consensus.tx_gas_rules_height` is activated in this upgrade, at block `34900`.** It is a consensus parameter. It was set on the JMDT-operated sequencer and validators with this upgrade on 2026-12-30. Any other node that applies blocks (an RPC node, an exchange node, a public operator's node) must carry `tx_gas_rules_height: 34900` before it applies block `34900`: set it before upgrading, and before syncing past that block, under the existing `consensus:` section of `/etc/jmdn/jmdn.yaml` (do not add a second `consensus:` key). Below `34900` the value changes nothing, so it can be set before or with the upgrade; rc.1 applies the same rules for the key, so a node still on rc.1 can carry it too. From `34900`, a transaction is refused if its gas limit is below its intrinsic gas, its contract-creation code is over 49,152 bytes, or its effective gas price is below 1 gwei: RPC submission already refuses the first two at every height and from `34900` also the third; the sequencer drops such a transaction (`tx_refused`, `jmdn_sequencer_txs_refused_total{kind="refused"}`), and a block that carries one is invalid. From `34900` the EVM also runs with the gas left after the intrinsic gas, with the sender, target, precompiles, coinbase and access list pre-warmed. A node without the value builds, votes on and applies blocks differently from `34900` on: a sequencer without it can propose a transaction the committee rejects, which stops block production, and any node without it executes contract transactions with a different gas budget. `JMDN_CONSENSUS_TX_GAS_RULES_HEIGHT` overrides the yaml when set; leave it unset or set it to the same value. Keep every other height as it is (`contract_value_rules_height: 29050` and the rest listed under Changed), and leave `consensus.new_recipient_gas_from_height` at `0`.
- **Upgrading** (systemd, from a checkout of this tag): add the height (above), then run `sudo ./Scripts/deploy.sh`, which builds this release and restarts jmdn once. A deploy that rolls back leaves the node on rc.1, which honours the same height, so the value must still be in its `jmdn.yaml`. The v3 bootstrap (`Scripts/jmdn_v3base_node_bootstrap.sh`) builds rc.2 and expects `tx_gas_rules_height=34900` in its config template.
- **Before upgrading a node whose `security.services.eth_grpc.tls` is not `true`, check that nothing connects to `127.0.0.1:15054`.** A key that is not set counts as `false`, so this includes nodes started from `jmdn_exchange.yaml` as rc.1 shipped it. On such a node rc.1 started the gETH gRPC server, without TLS, on port `15054` (`binds.geth`, `127.0.0.1` by default), and rc.2 no longer opens it (Removed). `sudo ss -tnp state established '( sport = :15054 )'` must list no connection (only its header line). Nodes with TLS on for `eth_grpc` (the shipped `jmdn_default.yaml` and `jmdn_testnet.yaml`) never started it.
- **`rpc.did_registries` is read only by the node that answers `jmdt_getDID`**, so nodes can be upgraded one at a time; nothing in consensus changes. An RPC node resolves registry DIDs only once its own `jmdn.yaml` lists the registry: an existing `/etc/jmdn/jmdn.yaml` does not pick the shipped value up, so add `rpc.did_registries` (or `JMDN_RPC_DID_REGISTRIES`) on every RPC node. If an issuer redeploys its registry, put the new address there.
- **`consensus.reward_split_from_height` is a consensus parameter, and must stay `0` in this release.** Every node that applies blocks (sequencer, validators, RPC, exchange and public operators' nodes) must carry the same value, and jmdn refuses to start with any value other than `0`: activation waits for the paid signer set to be bound into consensus. With `0` this release applies exactly the blocks rc.1 applies, so nodes can be upgraded one at a time while the chain runs. A later release will make activation available; the network owner then chooses the height, which is set in one coordinated configuration change on every node, in the bootstrap template and in `EXPECT_CONSENSUS`, before the chain reaches it, and never changed once reached.
- **Before upgrading, remove `consensus.reward_split_enabled` from `/etc/jmdn/jmdn.yaml` and `JMDN_CONSENSUS_REWARD_SPLIT_ENABLED` from the environment** (env files, compose files, systemd drop-ins) if present. Set to `true`, jmdn stops at start with `... is no longer supported: remove it and set consensus.reward_split_from_height ...`; set to `false` or empty, jmdn starts and logs `consensus.reward_split_enabled is removed and ignored ...` on every start until it is removed.
- **Before upgrading, check `/etc/jmdn/jmdn.yaml` and the environment for `consensus.legacy_follow`** (legacy follow mode is removed). `enabled: false`, as earlier shipped files had it, is ignored: jmdn starts and logs a warning naming where it is set; remove the `legacy_follow` block when convenient. `enabled: true`, or `JMDN_CONSENSUS_LEGACY_FOLLOW_ENABLED` set to anything but false (an empty value included), stops jmdn at start with a message naming the key: remove it.
- **Before upgrading a node whose `/etc/jmdn/jmdn.yaml` was written or edited by hand, check it for a setting written twice**: a second section in another letter case (for example `Consensus:` next to `consensus:`), a key repeated in another case, or a key written both nested and dotted (`consensus.header_binding_from_height:` next to a `consensus:` section that also sets it). jmdn now refuses such a file and names the two keys; merge them into one, in the nested lower-case form the shipped configs use. Check also for a section left empty next to a dotted key below it (a `consensus:` with every line under it commented out, beside `consensus.header_binding_from_height: 24800`): jmdn refuses that too; move the dotted key into the section, or delete the empty key. Files rendered by jmdt-ops' `push_config` keep the fleet file's spelling and write node-local keys as nested lines, so they can carry a duplicate if the fleet file has one, or if it spells a node-local or keep-if-blank key (`jmdn_v3_node_local_keys`, `jmdn_v3_node_keep_if_blank_keys`) dotted or in another letter case: the renderer then adds a nested twin. Check the fleet file for both before pushing this release. The v3 bootstrap refuses a template that spells one of the per-node keys it writes that way, before it writes anything.
- **For rewards to reach a validator** once activation is available and the height is set, its `consensus.reward_address` must be set and registered at the seed (registration happens at jmdn start), and the address must appear in an anchor block before the block that pays it.
- Before going back to an older binary after a crash, start this one once so it finishes a pending contract transaction and, on the sequencer, the block it was producing. An older binary cannot read the new recovery record and refuses to start while one is pending; it ignores the saved block and would propose on top of it.
- An existing `jmdn.yaml` that still sets `ports.geth`, `binds.geth` or `security.services.eth_grpc` keeps working: the keys are ignored. Remove them when convenient. Test: `config/settings/removed_keys_test.go`.
- The `-geth` flag is still accepted, so a command line that passes it still starts, but it is ignored and logs a warning. Drop it from the command line.
- Port `15054` is no longer opened. No shipped firewall rule, compose file or script referenced it.
- An existing `jmdn.yaml` that still sets `ports.smart` or `binds.smart`, or a `JMDN_PORTS_SMART` / `JMDN_BINDS_SMART` variable, keeps working: the node ignores them, with no log line. Remove them when convenient.
- The `-smart` flag is still accepted, so a command line that passes it still starts, but it is ignored and logs a warning. Drop it from the command line.
- Port `15056` is no longer opened. No shipped firewall rule, compose file or script referenced it.

## [3.0.0-rc.1] - 2026-12-18

First release candidate of v3.0.0: from this tag the 3.0 line is frozen on `release/3.0.x`, and later fixes reach it by cherry-pick from `main` (RELEASING.md). Since beta.8: `jmdt_getDID` for DID resolvers; `logging.otel.level`, an OTLP export level separate from the journal's; ThebeDB v0.2.1 (the CDC event log no longer passes over a transaction whose store failed); checkpoint saves serialised; a metrics port that cannot be bound is logged; the needrestart override now names the orchestrator's real unit. No consensus change and no new activation height: block hash, consensus hash and state fingerprint definitions are unchanged, so nodes can be upgraded one at a time while the chain runs. No schema change and no change to the systemd unit.

### Added

- **New RPC method `jmdt_getDID(did)` returns the account a DID names, or `null`.** It reads the account by the address the DID ends in (the indexed read `eth_getBalance` makes: one Postgres read per DID that ends in an address, not cached, misses included) and answers only if that account's stored DID matches without case (`0x` or `0X`); a DID that does not end in an address is `null` with no read. It does not use `GetDID`'s `DB_OPs.GetAccountByDID`, whose query scans the accounts table. So a DID resolver (the Universal Resolver's `did:jmdt` driver) can use a public RPC node instead of the DID port, which needs TLS and a token. The result is `{"did","address","accountType","created","updated"}`: the DID as stored, the EIP-55 address, `did` or `publickey`, and RFC 3339 UTC times (left out when not stored; stored seconds and nanoseconds are both read correctly). No balance or nonce. The param must be a string that starts with `did:`, at most 256 bytes, printable ASCII with no spaces, or the call is `-32602`. A database failure is `-32000`, never `null` (`GetDID` answers any read failure as `exists: false`). Same rate limit and access line as other methods. Docs: `docs/rpc-jmdt.md`. Tests: `gETH/Facade/rpc/did_test.go`, `gETH/Facade/Service/did_test.go`.
- **New setting `logging.otel.level` (env `JMDN_LOGGING_OTEL_LEVEL`) sets the lowest level sent over OTLP, separately from `logging.level`.** Before, OTLP export always used `logging.level`, so a node logging at `info` to its journal had to export every INFO line too (including the access line written for each RPC call). With `logging.level: info` and `logging.otel.level: warn`, the journal and log file keep INFO and only WARN and above are exported. Empty (the default, and the value in the shipped configs) exports at `logging.level`, exactly as before. Accepted values are those of `logging.level`: `debug`, `info`, `warn` (or `warning`), `error`, `fatal`; any other value stops jmdn at start, the same as a bad `logging.level`. It applies only while `logging.otel.enabled` is true and `logging.otel.endpoint` is set. A level below `logging.level` (for example `debug`) exports those lines without adding them to the journal, but every log call down to that level is then evaluated, so it costs CPU. The value is passed to ion's `OTEL.Level`; no other logging behaviour changes. Tests: `config/settings/otel_level_test.go`, `logging/otelsetup/setup_test.go`.

### Changed

- **ThebeDB v0.2.1 (was v0.2.0).** The CDC event log (on in the shipped configs) acknowledges a PostgreSQL transaction only after all its rows are stored: before, a transaction whose store failed could be passed over by the next acknowledgement and its rows were missing from the DuckDB event log (ThebeDB #39). A store or dead-letter write that keeps failing now waits 1 s, doubling to 60 s, before the replication connection to PostgreSQL is opened again, instead of reconnecting every second (ThebeDB #39). The checkpoint `latest` pointer is updated under a lock, so two saves cannot move it back to an older checkpoint (ThebeDB #40). Indirect: pgx v5.13.0 (GHSA-w9rp-vfrh-q8vv, a malformed server response no longer panics `Rows.Values`) and puddle v2.2.3. No configuration change.

### Fixed

- **The needrestart override now covers the orchestrator's real unit, `orchestrator.service`.** The file v3.0.0-beta.8 installs (`/etc/needrestart/conf.d/50-jmdn-no-autorestart.conf`) named `jmdt-orchestrator.service`, but the sequencer runs the orchestrator as the systemd unit `orchestrator`, so needrestart could still restart the block producer after a library upgrade. The orchestrator line is now `$nrconf{override_rc}{qr(^(jmdt-)?orchestrator\.service$)} = 0;`, which matches both names; the other three lines are unchanged. `Scripts/setup_needrestart.sh --check` reports a beta.8 file as `differs: content` (exit `11`), and the next `deploy.sh`, `install_services.sh` or `setup_needrestart.sh` run replaces it (nothing is restarted). The file is still byte-identical to the one jmdt-ops installs on the managed fleet. Docs: GETTING_STARTED.md, "Automatic restarts after package upgrades". Tests: `Scripts/tests/setup_needrestart_test.sh` (the beta.8 file is rejected by `--validate`, reported by `--check` and replaced by an install).
- **A metrics port that cannot be bound is logged instead of failing silently.** When `binds.metrics:ports.metrics` was already held by another process (on one sequencer, an old Prometheus on `*:9090`), the bind error was dropped inside a goroutine: the node ran without `/metrics`, printed `Metrics available at ...` anyway, and logged nothing. The listener is now bound before the server starts; a failure logs one ERROR line, `Metrics server cannot listen; /metrics is not served`, with `addr` and the error, and the `Metrics available at` line is printed only when the listener is bound. The node still starts; nothing else changes. A server that stops later with an error is logged at ERROR too. Docs: `docs/metrics.md`. Tests: `metrics/metrics_server_test.go`.
- **`jmdt_getDID` stops its database read when an HTTP caller goes away.** Its account read used `DB_OPs.GetAccount`, which ignores the request and always runs under its own 5 s timeout, so an HTTP client that disconnected or cancelled its request still left the Postgres read running to the end. The read now runs under the request's context (new `DB_OPs.GetAccountCtx`, still capped at 5 s, and a shorter caller deadline wins), so over HTTP, single or batch, it ends as soon as the request does. A cancelled read answers the request with `-32000`, never `null` (the client is already gone). WebSocket requests are unchanged: a connection's context is cancelled only after its read loop ends, so they keep the 5 s cap. `DB_OPs.GetAccount` now calls `GetAccountCtx` with no caller context, so every other caller behaves exactly as before. Tests: `DB_OPs/get_account_ctx_test.go`, `gETH/Facade/Service/did_test.go`.

### Upgrade notes

- **No coordinated restart.** Nothing in this release is a consensus rule or an activation height, and the startup migration has nothing new to do, so nodes running beta.8 and nodes running rc.1 apply the same blocks; upgrade one node at a time. Keep every height you set for beta.8 (`consensus.contract_value_rules_height: 29050`, `tx_gas_rules_height: 0`) as it is.
- **Upgrading** (systemd, from a checkout of this tag): `sudo ./Scripts/deploy.sh` builds this release and restarts jmdn once; it also replaces a beta.8 needrestart override (Fixed, above). No change to `/etc/jmdn/jmdn.yaml` is needed. Docker: set `JMDN_VERSION=v3.0.0-rc.1` in `.env`, then `./Scripts/docker-deploy.sh`.
- **`jmdt_getDID` exists only on upgraded nodes.** Behind a load balancer that mixes versions during the upgrade, a call that reaches a beta.8 node answers `-32601` (method not found).
- **`logging.otel.level` is optional.** Left empty (the shipped configs), OTLP export follows `logging.level` as before. A node still on beta.8 ignores the key, so set it only on nodes already running this release.

## [3.0.0-beta.8] - 2026-12-14

Contract value rules behind a fleet-agreed activation height, `consensus.contract_value_rules_height`, which this upgrade turns on at block **29050**; a faster per-block state fingerprint, paid for by a one-time, write-blocking rebuild of one accounts index at the first start, under a startup migration that retries a lock conflict instead of hanging; Ethereum's receipts root in RPC block responses (`receiptsRoot` changes for every block, empty blocks included); `jmdt_getBlockHashes`; node-status and pubsub metrics; Go 1.27.5 for the advisories of 2026-12-08/09; and follow-ups to the beta.7 handler-leak fix. Every node that applies blocks (sequencer, validators, RPC, exchange and public operators' nodes) must carry that height (`29050`) before the chain reaches it; `consensus.tx_gas_rules_height` stays `0`. The orchestrator release with `tx_refused` handling must be deployed before this build reaches a sequencer. Block hash, consensus hash and state fingerprint definitions are unchanged.

### Security

- **Go 1.27.5, golang.org/x/net v0.64.0 and pion/dtls v3.1.14.** They close the advisories govulncheck v1.9.0 reports as reachable, published 2026-12-08 and 2026-12-09: GO-2026-7037, -7038, -7039, -7049, -7051 and -7052 (Go standard library: net/http, HTTP/2, mime/multipart and encoding/json) and GO-2026-7068 and -7069 (pion/dtls client authentication); GO-2026-7051 and -7052 are also reported in golang.org/x/net, fixed by v0.64.0; govulncheck on this release reports none. golang.org/x/crypto moves to v0.60.0 only because x/net v0.64.0 requires it (none of the x/crypto packages jmdn imports changed). No code change. The Docker builder image moves to golang:1.27.5-bookworm.

### Added

- **Two fleet-agreed activation heights for contract and gas settlement, both off (`0`) by default.**
  - `consensus.contract_value_rules_height`: from this height, value that a contract removes with a `SELFDESTRUCT` naming itself as beneficiary is settled as removed (as on Ethereum before Cancun), and a contract transaction whose value cannot be settled any other way is applied as a status-0 revert (gas charged, nonce bumped, nothing else) instead of failing its whole block.
  - `consensus.tx_gas_rules_height`: from this height, a transaction's gas limit must cover its intrinsic gas (calldata, creation, access list), creation code is at most 49,152 bytes (EIP-3860), and the effective gas price is at least 1 gwei; a block with a transaction that breaks one is invalid. The EVM then runs with the gas left after the intrinsic gas, so `gasUsed` never exceeds the limit, and with the sender, the call target, the precompiles, the coinbase and the transaction's access list pre-warmed, as on Ethereum (an access list paid for in the intrinsic gas is honoured).
  - Both are consensus rules: every node that applies blocks (sequencer, validators, RPC and exchange nodes) must carry the same value, set in one coordinated restart, to a height not yet reached.
- **The sequencer names the transactions it will not propose.** When a block carries a transaction that cannot be proposed, `/api/process-block` answers `422` with `"reason": "tx_refused"` and `"refused_txs": [{"hash", "reason"}]` (gRPC: `FailedPrecondition`, `tx_refused: <hashes>`), so the orchestrator can drop those and propose the rest. Below `contract_value_rules_height` this includes a contract transaction whose execution destroys a contract with itself as beneficiary; from `tx_gas_rules_height` it includes any transaction that breaks the gas rules. Below `contract_value_rules_height` the sequencer also holds back, with `"retry": true` (gRPC: listed after `tx_retry:`), a contract transaction that reads state an earlier transaction of the same block changes, or that calls code created earlier in the block: its simulation on the pre-block state would not match its execution, so it goes in a later block, with every later transaction of its sender. The orchestrator requeues those instead of rejecting them.
- **Metric `jmdn_sequencer_txs_refused_total{kind}` counts the transactions the sequencer keeps out of a proposal.** `kind` is `retry` (held back for a later block, `"retry": true`) or `refused` (dropped for good). Each distinct transaction is counted once per refused proposal attempt, in the proposal step both ingresses (HTTP and gRPC) run, in memory only; it stays `0` on nodes that do not produce blocks. While `contract_value_rules_height` is `0`, a node serving proposal ingress (`ports.blockgen` or `ports.blockgrpc`) with contract execution on logs one WARN at start: `consensus.contract_value_rules_height is 0: the sequencer's same-block hold-back is active for every block`. The shipped `jmdn_default.yaml`, `jmdn_testnet.yaml` and `jmdn_exchange.yaml` now say that `0` means off for block apply only, and that the sequencer's hold-back is active while it is `0` or not yet reached. Docs: `docs/metrics.md`. Tests: `Block/proposal_refusal_metrics_test.go`.
- **Metric `jmdn_contract_fold_reverts_total{reason}` counts contract transactions applied as a revert because their value could not be settled** (from `contract_value_rules_height`). `reason` is `value_not_conserved`, `insolvent` or `other`. The value settlement now returns a typed error (`config.ErrValueNotConserved`, `config.ErrFoldInsolvent`, `config.ErrFoldInvalidInput`), and the revert's error wraps it. The not-conserved text now includes the recorded burn: `native value not conserved (delta sum=N, recorded burn=M); EVM must not mint coin or burn more than it records` (beta.7: `(delta sum=N); EVM must not mint or burn coin`), so log matches or alerts on the old wording need updating. A `value_not_conserved` revert means the execution created value or removed more than it recorded, an accounting defect rather than a user error: it is logged at ERROR with the block, the transaction, `delta_sum` and `recorded_burn` (other reasons stay at WARN). Which transactions revert is unchanged. Tests: `config/contract_fold_errors_test.go`, `messaging/BlockProcessing/settlement_revert_test.go`, applygate `TestContractValueRules_NonConservingFoldReverts` and `TestContractValueRules_FoldFailureRevertsTx`.
- **The contract executor refuses to start with Cancun or a later fork enabled.** Recording a `SELFDESTRUCT` to itself as a burn relies on the pre-Cancun opcode, which credits the beneficiary before debiting the contract; Cancun's (EIP-6780) debits first, so every ordinary `SELFDESTRUCT` would count as a burn. `evmexec.New` now panics if the EVM chain config enables Cancun, Prague, Osaka, Amsterdam, Bogota or UBT at any block or time, or EIP-6780 as an extra EIP. Tests check that the execution config has `CancunTime == nil`, that a `SELFDESTRUCT` of an existing contract to another beneficiary records no burn, and that the fork flags `internal/txrules` prices intrinsic gas with equal those of the execution config (`txrules.ForkRules`; `IsEIP2929` added to match, which intrinsic gas does not read).
- **New RPC method `jmdt_getBlockHashes(from, to)` returns the hashes of up to 64 heights.** It reads only the height and hash of the blocks in the range, in one range scan of the `blocks` primary key (`SELECT block_number, block_hash FROM blocks WHERE block_number BETWEEN $1 AND $2 ORDER BY block_number`). It does not read the ZK proof, the transactions or the L1 finality, and is not cached. Fleet status compared the last 16 heights of each node with a batch of `eth_getBlockByNumber`, which reads all of those for every block. Params are hex quantities, JSON numbers or decimal strings, inclusive; the result is `[{"number","hash"}]` in ascending order, with heights the node has no block for left out (`[]` if none). `hash` is the value `eth_getBlockByNumber` returns. Fewer than two params, a height that does not parse, `from` above `to` or more than 64 heights is `-32602`. Same rate limit and access line as other methods; no other log line on success (a database failure is logged at ERROR, as for other methods). Docs: `docs/rpc-jmdt.md`. Tests: `gETH/Facade/rpc/block_hashes_test.go` (params, limits, order, and the same hash as `eth_getBlockByNumber` through the real service with no proof, transaction or L1 finality read), `DB_OPs/block_hash_range_test.go`, `DB_OPs/thebegateway/blockhashes_pg_test.go` (`pgtest`).
- **Node-status metrics on the metrics port, so a scraper sees a node's state without RPC calls.** New: `jmdn_block_height` (the committed tip: the highest applied block or the `latest_block` marker, whichever is higher; raised on every successful block apply and whenever the marker advances, which also covers tip repair; seeded at boot from the stored tip), `jmdn_block_apply_duration_seconds{phase}` (successful applies, observed once per block from the per-phase timings of the `Block apply phases` line: the nine apply phases plus `total`; 18 buckets from 1 ms to 120 s), `jmdn_block_apply_halted` (0/1, the block-apply halt, set on each halt, load and clear), `jmdn_block_apply_halt_known` (0 while the halt state is unknown: before the halt record is read at boot, or while it cannot be read, when block apply refuses every block; alert on `jmdn_block_apply_halted == 1`, and on `jmdn_block_apply_halt_known == 0` lasting longer than a boot; see `docs/metrics.md`), `jmdn_build_info{version,commit,go_version}` and `jmdn_node_is_sequencer` (the same signal as `reputation_node_is_sequencer`: 1 on any node whose block-generation server has started consensus for a block). Process start time is the existing `process_start_time_seconds`. About 220 series in all, none per peer or per transaction. A scrape reads in-memory values only: no database query, no RPC, no access log line, no lock on the apply path. At boot the halt record is now loaded once, right after ThebeDB opens, instead of at the first block, so a node halted before the restart logs `BLOCK APPLY HALTED — loaded the halt recorded before this start` at boot. The metrics port is still disabled by default (`ports.metrics: 0`, bind `127.0.0.1`, no auth); enable it with `ports.metrics: 8081` to scrape these. Docs: docs/metrics.md, linked from PORTS.md and docs/block-apply-halt.md.
- **Metrics for pubsub handler counts and per-message fan-out, so a handler leak shows up on day one.** `jmdn_pubsub_handlers{topic}` is the number of handlers registered on pubsub topics; `jmdn_pubsub_messages_received_total{topic}` counts each message once; `jmdn_pubsub_handler_invocations_total{topic}` counts handler calls, so the ratio of the two rates is the fan-out. `topic` is a fixed enum (`consensus`, `l1_commit`, `crdt_sync`, `block_propagation`, `other`); topics sharing a value are summed, and there is no sender or peer label (CONTRIBUTING.md, "Logging and metrics"). Steady state on `consensus` is 1 handler per pubsub instance and a fan-out of 1; the 2026-12-10 leak would have shown as a gauge climbing to 459. A suggested alert: `max by (instance) (jmdn_pubsub_handlers{topic="consensus"}) > 2` for 15 m. Metrics are served only where `-metrics` is enabled.

### Changed

- **The v3 node bootstrap (`Scripts/jmdn_v3base_node_bootstrap.sh`) builds v3.0.0-beta.8 and stops before writing the node config when the config template's consensus activation heights differ from this release's** (`EXPECT_CONSENSUS`: `contract_value_rules_height` 29050, `tx_gas_rules_height` 0, `header_binding_from_height` 24800, `compact_certificate_from_height` 22500, `period_cap_raise_from_height` and `evm_unstamped_account_revert_height` 22464; a missing key counts as 0). The snapshot it restores is at 22454, below all of them, so a node bootstrapped from a stale template would replay past a height without it and diverge. The template stays the only source of the values; the script never sets them.
- **The per-block state-fingerprint scan is index-only, and each block apply logs where its time went (#336).** With contract execution on (the default) every applied block recomputes the state fingerprint over every account, and each 1000-account page fetched one heap page per account. `idx_accounts_address_lower` is replaced by `idx_accounts_address_lower_leaf` (the same key columns plus `INCLUDE (balance_wei, tx_nonce, tx_count_sent)`, so it serves every query the old one served), the fingerprint reads only those columns, and `accounts` gets autovacuum scale factors of 1% so the scan stays index-only. Measured on a 2 vCPU / 7 GB host with PostgreSQL 16 defaults and 4,486,831 accounts: the whole fingerprint went from 49-75 s to 20-31 s, with the same digest. The fingerprint value, the block hash and the consensus hash are unchanged, so mixed-version nodes agree on it. The first start of this release on an existing database builds the new index and drops the old one in the startup migration (a one-time, write-blocking build; see Upgrade notes). New Info line per block apply (success or failure; none for a block that was already applied), `Block apply phases`: `phases_ms="marker_check=.. prep=.. snapshot=.. prefilter=.. txs=.. group_commit=.. fingerprint=.. store=.. block_marker=.."`, the same values as `<phase>_ms` fields, `duration_ms`, `entry_wait_ms`, `state_lock_wait_ms`, `unattributed_ms`, `outcome`, and the fingerprint breakdown `fp_accounts`, `fp_pages`, `fp_accounts_read_ms`, `fp_accounts_fold_ms`, `fp_contracts_ms`. Docs: `docs/audit/DB-TASK-POOLS.md`, Rollout.
- **Per-message consensus logs are Debug, and CI blocks new INFO lines on message hot paths.** The 2026-12-10 log flood came from per-message INFO lines multiplied by the handler leak (#333). A sweep of the pubsub and buddy-stream message paths moved 56 per-message lines to Debug (votes, publish and subscription messages, stream entry and parse lines, "Skipping L1 commit", and the peer-controlled "Received message with unknown stage" / "Unknown vote phase", which stay Debug so a peer cannot raise a per-message line at the default warn level). 31 lines that run once per round or less stay at Info (BFT request, START/END_PUBSUB, VERIFY_SUBSCRIPTION and its reply, consensus result, L1 finality applied). Message text is unchanged. At info, the level the fleet runs at (the compiled default is warn), a validator now logs a round's lifecycle, not every vote. New CI step "Hot-path logging" (`go run ./tools/hotpathlog ./...`, blocking) flags `Info` through any logger (`logger()`, `broadcastLogger()`, a `…Logger()` method or a `*logger` variable) inside pubsub/stream handler literals and functions marked `//jmdn:hotpath`; `//hotpath:ok <reason>` exempts a bounded-rate line.
- **The jmdn systemd unit pins journald's rate limit at its default.** `install_services.sh` (local and Docker units, so `--unit-only` and `--unit-only --check` too) now sets `LogRateLimitIntervalSec=30s` and `LogRateLimitBurst=10000` in `[Service]`, journald's own default, so a host `journald.conf` change cannot silently remove it. The limit is not raised: on 2026-12-10 it did its job during the handler-leak flood (2.8M lines suppressed); the fix was the volume (#333 and the hot-path log sweep). Existing nodes: `--unit-only --check` reports exit `10` with the two lines, and `--unit-only` adds them (they are not start lines); jmdn is not restarted, so they apply at the next restart. Needs systemd ≥ 240; older versions warn and ignore the keys. The managed fleet gets them when jmdt-ops' deploy or rollout rewrites the unit with this release's `install_services.sh --unit-only`; jmdt-ops' `install_services_parity` sim fixture needs the same two lines, or its `aligned` cases report a mismatch. Tests: `Scripts/tests/install_services_unit_check_test.sh` (3 new cases).
- **Transaction submission refuses a gas limit below the intrinsic gas and creation code over 49,152 bytes**, which no block could include on Ethereum. From `tx_gas_rules_height` it also refuses an effective gas price below 1 gwei.
- **`receiptsRoot` in `eth_getBlockByNumber` / `eth_getBlockByHash` (and WebSocket `newHeads`) is now Ethereum's receipts trie root, so its value changes for every block, including empty ones.** It was keccak256 of the RLP of a JMDN-specific receipt list in which every receipt carried the block's ZK proof, a value no Ethereum tool could reproduce; it is now `types.DeriveSha(receipts, trie.NewStackTrie(nil))` over standard receipts built from exactly what `eth_getTransactionReceipt` returns for each transaction (type, status, cumulativeGasUsed, logsBloom, and each log's address, topics and data), so a client can recompute it from those responses with go-ethereum, ethers, viem or similar and compare. The `logsBloom` in each receipt is JMDN's own bloom, not go-ethereum's (`types.CreateBloom`: JMDN zero-pads each log address to 32 bytes before hashing and takes different bit positions), so recompute the root with the `logsBloom` each `eth_getTransactionReceipt` response carries, not a bloom derived from its logs; receipts without logs have the all-zero bloom in both. A block with no transactions now returns `0x56e81f171bcc55a6ff8345e692c0f86e5b48e01b996cadc001622fb5e363b421` (Ethereum's empty receipts root) instead of `0x0000000000000000000000000000000000000000000000000000000000000000`. The gRPC block messages' `ReceiptsRoot` field is a separate value and is unchanged. Exchanges, explorers and indexers that stored `receiptsRoot` from earlier responses will see a different value for the same block after the upgrade; nothing else in the block or receipt responses changes, and `receiptsRoot` is not part of the block hash, the consensus hash or the state fingerprint, so consensus, sync and stored blocks are unaffected. Because no RPC field depends on the proof any more, these reads no longer load it (the `zk_proofs` row, ~2.66 MB per block on testnet): `eth_getBlockByNumber` (including the latest-L1-commit lookup), `eth_getBlockByHash`, `eth_getLogs` with a `blockHash` filter (it resolves the block through the same read as `eth_getBlockByHash`), WebSocket `newHeads`, and gRPC `GetBlockByNumber` / `GetBlockByHash` / `GetReceiptByHash`. Measured in-process (fake store, database time excluded) on a block with a 2.66 MB proof, one `eth_getBlockByNumber` went from ~13 ms / 6.4 MB allocated (1 tx), ~120 ms / 78 MB (10 txs) and ~2.2 s / 0.83 GB (100 txs) to ~0.04 ms / 18 KB, ~0.13 ms / 58 KB and ~1 ms / 0.45 MB. One behaviour difference: a failed proof read can no longer fail or skip any of these reads, because the proof is not read; before, it failed `eth_getBlockByNumber` and gRPC `GetBlockByNumber`, dropped the block from WebSocket `newHeads`, and made the latest-L1-commit lookup pass over that block. Block serving, sync and the explorer API keep the full read. Receipts (`config.Receipt`) no longer carry the proof field at all; no RPC response ever serialised it. Tests: `gETH/Facade/rpc/block_read_noproof_test.go` (root recomputed from the `eth_getTransactionReceipt` responses with go-ethereum, no proof read, every response byte-identical to before except `receiptsRoot`), `gETH/block_read_noproof_test.go`, `gETH/Facade/Service/block_subscription_noproof_test.go`, `config/utils/receipt_root_test.go`; benchmark `BenchmarkRPCBlockByNumber`.

### Fixed

- **Consensus messages on validators are no longer logged and traced under the first subscription request.** The routing handler registered by `HandleStreamSubscriptionRequest` stays for the life of the node (#333), but it handled every message under the context of the request that registered it. That request's span had ended, so every per-message log line carried the first request's `trace_id`, and with tracing enabled every span started while handling a message (BFT, votes, verify replies) became a child of that ended span. Messages are now handled under a context that keeps the request's values but not its span or cancellation, so those spans start new traces. No behaviour change otherwise.
- **A validator's consensus subscription survives END_PUBSUB.** `SubscriptionService` unsubscribed the consensus channel on every END_PUBSUB it accepted. Since #333 that channel has one keyed routing handler per pubsub instance, so one END_PUBSUB took the validator off consensus until the next subscription request, and where no sequencer pin is enforced (`sequencerid.AuthorizeSender` accepts any peer) any peer could do that every round. END_PUBSUB is now logged and forwarded to the BFT adapter only; the routing handler no longer accumulates (#333), so there is nothing to release per round. The BFT adapter also no longer unsubscribes the consensus channel on END_PUBSUB (unreachable today: no caller connects the adapter to `SubscriptionService`); it still releases its own subscription on any other channel. The sequencer's own per-round subscribe and `CleanupSubscriptions` are unchanged. Test: `TestEndPubSub_KeepsConsensusRoutingSubscription` (an END_PUBSUB from another peer is dropped; the sequencer's leaves the subscription at one handler; the next request adds nothing).
- **VERIFY_SUBSCRIPTION requests are accepted only from the sequencer; replies are ignored silently.** Each request makes a validator log three lines and publish a "Subscription verified" reply, and since validators now keep their consensus subscription that path is always open, so from any other peer it was a per-message log and publish lever. Only the sequencer sends the request (`Sequencer.VerifySubscriptions` → `VerificationService`), so it now goes through the same sequencer check as BFT_REQUEST, END_PUBSUB and ASK_FOR_SUBSCRIPTION (`sequencerControlAllowed`): where a sequencer pin is enforced a request from another peer is dropped with no reply; with no pin nothing changes. Validators' replies share the request's stage, so they, and each node's own echo, are recognised first (`isVerifySubscriptionReplyOrEcho`) and ignored silently, as before: an honest round never reaches the sequencer-only Warn, on validators or on the sequencer. The sequencer collects replies in its own handler, which neither check touches. Test: `TestVerifySubscription_GatesRequestsIgnoresReplies` (another validator's reply and the node's own echo: no drop, no reply; a forged request: dropped, no reply; the sequencer's request: one reply).
- **The block-ingest gRPC service decodes integer fields as big-endian bytes only.** A value whose bytes were also printable ASCII (48 is `"0"`, 100 is `"d"`) used to be read as text. A zero value now decodes to 0 instead of nil, and a contract deployment no longer fails the response after consensus has started.
- **Balance validation treats a transaction with no value as a zero-value transaction**, as block apply does, instead of failing.
- **Reverting a call frame that ran `SELFDESTRUCT` now also restores the contract's deleted flag.** No change to committed state or consensus: block apply commits contract state with `deleteEmptyObjects` off and never reads that flag, so a block with a reverted `SELFDESTRUCT` commits the same state as on beta.7, and no activation height is needed (test: `TestRevertedSelfDestruct_ApplyCommitMatchesBeta7`).
- **A value settlement that fails because several accounts would end negative names the lowest address**, so every node writes the same revert reason into the receipt (it was taken from map iteration order).
- **`docs/block-apply-halt.md` covers the `native value not conserved` halt.** Recovery sets `consensus.contract_value_rules_height` fleet-wide before block production resumes (otherwise the same transactions halt the fleet again); the page explains which same-block transactions the sequencer holds back below the height, why a block that still carries one halts every node, and the new metric, and no longer says that a fee the sender cannot pay always halts (from the height a sender that cannot pay its value plus gas is reverted).
- **A failed read of a transaction's persisted EVM receipt now fails the request instead of silently answering with a reconstructed receipt.** A database error from the receipt lookup (`contract_receipts`) was treated like "this transaction has no receipt", so that one response carried the reconstruction (status 1, intrinsic gas, no logs) and the block's `receiptsRoot`, `logsBloom` and `cumulativeGasUsed` built from it. Now `eth_getBlockByNumber` returns a JSON-RPC error (an internal error with a log reference), `eth_getTransactionReceipt` returns an error for that transaction and any later one in the block (earlier ones are unaffected: a receipt only reads up to its own index), the latest-L1-commit lookup returns the error rather than an older block, and WebSocket `newHeads` skips the block with a log line, as it does for a block read error. `eth_getBlockByHash` still answers `null` on any read error, and `eth_getLogs` with that `blockHash` reports the block as not found, as both already did for a block read error. A transaction with no persisted receipt (a plain transfer) still gets the reconstruction, byte for byte as before. Tests: `gETH/Facade/rpc/receipt_read_error_test.go`, `DB_OPs/facade_receipts_cumulative_gas_test.go`.
- **The latest-L1-commit lookup's cold scan (`eth_getBlockByNumber("latest", _, true)` after a restart, before any commit arrives) is bounded by its 30 s request timeout and reads one row per block.** It read each of up to 10,000 blocks in full (blocks row, ZK proof, transactions, L1 finality) with a fresh 5 s timeout per read, so the request timeout never stopped it. It now reads only the block's L1 finality row while scanning, reads the hit as a block (without its proof), stops with the context's error once the request is cancelled or times out, and stops with an error on a failed L1 finality read or a failed read of the hit block (it no longer skips past it to an older committed block, nor keeps querying a failing database); the hit's L1 fields come from the scan's own read, so a failed re-read inside the block read cannot drop the hit either. Tests: `TestLatestL1CommitBlock_ColdScanReadsNoProof`, `TestLatestL1CommitBlock_ColdScanStopsWithContext`, `TestLatestL1CommitBlock_ColdScanL1ReadErrorIsReturned`, `TestLatestL1CommitBlock_ColdScanHitReReadErrorKeepsHit` in `gETH/Facade/rpc/block_read_noproof_test.go`.
- **Startup migration rebuilds an invalid accounts index left by a failed `CREATE INDEX CONCURRENTLY` instead of dropping the only working one, and no longer hangs silently when another session holds a lock on a jmdn table.** It takes all its table locks first, under a 30 s `lock_timeout`, so a blocked start fails before building any index and applies no schema change, and jmdn retries in the same process after 10 s, 20 s, 40 s, then every 60 s, logging a WARN that names the sessions holding a conflicting lock (pid, user, `application_name`, client address, state, transaction age, locks and the first keyword of its query, never the query text, from one catalog query per failed attempt) and a hint. From the 5th failure in a row on (about 5 minutes when each attempt waits its full 30 s) each retry is logged at ERROR (`startup stuck for <duration>: ...`) instead, and the new gauge `jmdn_startup_db_lock_failures` counts the failures in a row (0 once ThebeDB opens), so a node stuck at startup gets noticed; jmdn still keeps retrying. If an index build (`CREATE INDEX` or `REINDEX`, CONCURRENTLY or not) is running on one of its tables, it does not wait for that table's lock at all: waiting would deadlock with a CONCURRENTLY build, and Postgres would cancel the build and leave an INVALID index for startup to rebuild with writes blocked. It fails at once with SQLSTATE 55P03 (`jmdn migration: a CREATE INDEX (or REINDEX) is in progress on table <table> (pid <pid>); not waiting for its lock`) and retries the same way. The check (`pg_stat_progress_create_index` joined to `pg_locks`) also works for a role that is not a superuser; a build that starts in the moment between the check and the lock can still deadlock. jmdn does not exit on these errors, so in docker mode it no longer stops Postgres (the unit's `ExecStopPost` runs `docker compose stop` on every exit) and with it the lock holder (a `pg_dump`, a CONCURRENTLY build). That holds only while jmdn keeps running: the jmdt-ops v3 deploy gate (180 s, waiting for `boot verification passed`) times out on a node that waits on a lock and rolls it back to the previous binary with a restart, which in docker mode stops Postgres and ends the holder; `Scripts/docker-deploy.sh` rolls back after about 6.5 minutes (Postgres is not stopped). Before an upgrade, let backups and index builds finish and end long or idle-in-transaction sessions on the jmdn tables; the docs have the queries to check. See `docs/audit/DB-TASK-POOLS.md`, Rollout.

### Upgrade notes

- **`consensus.contract_value_rules_height` is activated in this upgrade, at block `29050`.** It is a consensus parameter: set `contract_value_rules_height: 29050` on every node that applies blocks (sequencer, validators, RPC nodes, exchange nodes and public operators' nodes) before the chain reaches it. A node without it fails a block that carries an affected contract transaction and lags until it is restarted with the value, or, if an earlier contract transaction in that block succeeded, it halts, a restart does not lift that, and it must be rebuilt (`docs/block-apply-halt.md`). Leave `consensus.tx_gas_rules_height` at `0`.
- **Upgrading** (systemd, from a checkout of this tag): add the height under the existing `consensus:` section of `/etc/jmdn/jmdn.yaml` (`contract_value_rules_height: 29050`; do not add a second `consensus:` key), then run `sudo ./Scripts/deploy.sh`, which builds this release, updates the unit and restarts jmdn once. beta.7 reads its config only at start and ignores the key, so editing the file first is safe. Docker: set `JMDN_VERSION=v3.0.0-beta.8` in `.env`, add the same line under `consensus:` in the `jmdn.yaml` next to `docker-compose.yml`, then run `./Scripts/docker-deploy.sh`. `JMDN_CONSENSUS_CONTRACT_VALUE_RULES_HEIGHT` also sets it (environment over yaml), but the compose file does not pass it into the container. A deploy that rolls back leaves the node on beta.7, which ignores the height: upgrade it before the chain reaches the height. Keep the window in which beta.7 and beta.8 nodes run side by side short: every node must be on beta.8 with the height before the chain reaches it, and RPC nodes on the two versions return different `receiptsRoot` values for the same block.
- **Deploy the orchestrator release with `tx_refused` handling (JMDT-Sequencer-Orchestrator #43) before this build reaches a sequencer.** Below `contract_value_rules_height` the sequencer now refuses or defers some transactions with `422 tx_refused`; an orchestrator without that handling treats the answer as a generic failure and requeues the whole batch, which is refused again every round.
- **The sequencer's same-block hold-back is on from this build while `contract_value_rules_height` is `0` (the default) or not yet reached, and it costs throughput.** The sequencer holds back for a later block (`retry`) a contract transaction that reads state an earlier transaction of the block wrote or that calls code created earlier in the block, and with it every later transaction of the same sender, plain transfers included. The fee accounts (coinbase, ZKVM address, fee recipients) count as written by every transaction, so a contract transaction that reads one of them (for example a value-bearing call sent from the coinbase) waits unless it is first in the block. The orchestrator's `tx_refused` / `retry` handling (above) must be deployed first. **Set `contract_value_rules_height`** (every node that applies blocks, one coordinated restart) to turn the hold-back off from that height; there is no other switch. Watch `jmdn_sequencer_txs_refused_total{kind="retry"}` on the sequencer until then; while the height is `0` the sequencer logs a WARN at start.
- **The first start rebuilds `idx_accounts_address_lower_leaf`, with writes blocked.** The startup migration builds it and drops `idx_accounts_address_lower` in one transaction before the node joins the network or serves RPC: roughly 20-60 s and about 600 MB of WAL at 4.5M accounts (`DB_OPs/thebeprofile/schema.go`; `docs/audit/DB-TASK-POOLS.md` measured about 19 s for both account indexes at 4.46M accounts on a 2-core sandbox). The CDC replication slot holds that WAL while jmdn is down, and the new index sits beside the old one until the old one is dropped. The size of the new index is not measured; it is larger than `idx_accounts_address_lower` (same keys plus three columns), whose size `SELECT pg_size_pretty(pg_relation_size('idx_accounts_address_lower'));` shows. Check free space on the Postgres data volume before upgrading, on top of the disk guard's `storage.min_free_mb`. To avoid the write-blocking build on a large node, pre-build the index with `CREATE INDEX CONCURRENTLY` and let it finish before the upgrade (Rollout in that doc).
- **Clear lock holders before the restart; a start blocked on a lock now retries and gets louder.** Let backups (`pg_dump`) and index builds finish and end long or idle-in-transaction sessions on the jmdn tables (the queries are in `docs/audit/DB-TASK-POOLS.md`, Rollout). A blocked start no longer hangs or exits: it fails within the 30 s `lock_timeout` (at once if an index build is running on a jmdn table) and retries in the same process after 10 s, 20 s, 40 s, then every 60 s, with a WARN that names the sessions holding a conflicting lock. From the 5th failure in a row on, each retry is logged at ERROR (`startup stuck for <duration>: ...`), and the gauge `jmdn_startup_db_lock_failures` counts the failures in a row (alert on `>= 5`; `docs/metrics.md`). The deploy tools stop waiting on their own: the jmdt-ops v3 deploy gate after 180 s (it rolls the node back to the previous binary; in docker mode that restart stops Postgres and the lock holder with it), `deploy.sh` after 300 s (it warns and keeps the new binary) and `docker-deploy.sh` after about 6.5 minutes (it rolls back to the previous image).
- **RPC consumers: `receiptsRoot` changes for every block,** including blocks without transactions, which now return `0x56e81f171bcc55a6ff8345e692c0f86e5b48e01b996cadc001622fb5e363b421`. Values stored from earlier responses will not match after the upgrade. Nothing else in a successful block or receipt response changes; `receiptsRoot` is not part of the block hash or consensus. To recompute it, use the `logsBloom` each `eth_getTransactionReceipt` response carries (JMDN's own bloom), not one derived from the logs (Changed, above). A failed read of a persisted EVM receipt now makes `eth_getBlockByNumber` and `eth_getTransactionReceipt` return an error instead of a reconstructed receipt (Fixed, above): retry on error.
- **Transaction submission refuses a gas limit below the intrinsic gas** (21000 for a plain transfer) and creation code over 49,152 bytes, at every height.
- **New metrics need the metrics port,** which stays off by default (`ports.metrics: 0`): set `ports.metrics: 8081` (or `-metrics 8081`, or `JMDN_PORTS_METRICS=8081`), bound to `127.0.0.1` with no auth (`docs/metrics.md`). The metrics server starts before the startup migration, so `jmdn_startup_db_lock_failures` is visible while a start waits on a lock.
- **systemd unit:** `deploy.sh` rewrites the unit with `install_services.sh --unit-only`, which now adds `LogRateLimitIntervalSec=30s` and `LogRateLimitBurst=10000` (Changed, above); they apply at the restart.

## [3.0.0-beta.7] - 2026-12-10

A consensus-path fix for validators (one handler per consensus message instead of one per round since start), cleaner shutdowns, and a needrestart override in the node scripts. No consensus rule, protocol, schema, block format or configuration change.

### Added

- **`install_services.sh --unit-only --check` shows what `--unit-only` would do, and changes nothing.** It renders this release's unit the same way (mode and `User=` from the installed unit unless `--mode` / `SERVICE_USER` are given), prints the diff against the installed unit, and exits `0` (already up to date), `10` (`--unit-only` would update it) or `6` (`--unit-only` would refuse because the start lines differ; the start-line diff and the lines to carry over by hand are printed). `7` means the service manager is not systemd, `1` any other error. It writes only a temp file it removes, runs no `daemon-reload` or restart, and needs no root. `--check` without `--unit-only` is an error. `--unit-only` (with or without `--check`) now also keeps the docker binary path of an installed Docker-managed unit, as it keeps `User=`, so a caller whose PATH finds docker elsewhere (root's `secure_path`, a non-root check) no longer sees a start-line difference (an exported `docker_bin` is no longer read); otherwise plain `--unit-only` is unchanged. `--check` warns when `SERVICE_USER` comes from the caller's environment, since `sudo` drops it, and it can never reach the unit write, even if the unit is removed mid-check. On 2026-12-03 `--unit-only` refused on a node whose unit lacked `redis.service` in `After=`/`Requires=`, with no way to see that beforehand; the fleet console's plan step can now call the check. Tests: `Scripts/tests/install_services_unit_check_test.sh`, run by CI (Quality Gate, "Script tests") and `make test-scripts` (runs as a normal user and refuses real root; fakes `systemctl`; new `JMDN_UNIT_FILE` and `JMDN_SYSTEMD_RUN_DIR` overrides, defaults unchanged).
- **needrestart no longer restarts jmdn and its databases after the daily package upgrade.** On Ubuntu/Debian, `unattended-upgrades` runs every morning and `needrestart` then restarts services that use an upgraded library; on 2026-12-09 this restarted jmdn on most validators and the sequencer of one network at nearly the same time. New `Scripts/setup_needrestart.sh` installs `/etc/needrestart/conf.d/50-jmdn-no-autorestart.conf` (0644 root:root; `override_rc` 0 for the `jmdn`, `jmdt-orchestrator`, `postgresql[@…]` and `redis[-server]` services), so needrestart lists them as deferred and the operator restarts them one node at a time (`sudo needrestart -r l` lists what is pending). It is the same file the managed fleet gets from jmdt-ops (same four override lines). Before it is installed, the file is loaded with perl the way needrestart loads it, and a file that fails is not installed. It is installed only where needrestart is (`/etc/needrestart` exists or the command is present), and nothing is restarted. `install_services.sh` (full install, systemd) and `deploy.sh` (systemd) run it. `install_services.sh --unit-only` and `--unit-only --check` do not, and their output and exit codes are unchanged. `setup_needrestart.sh --check` reports without writing (`0` present, `10` absent, `11` differs, `3` skipped). Opt out with `JMDN_NEEDRESTART_OVERRIDE=0`; an existing file is then left in place. Docs: GETTING_STARTED.md, "Automatic restarts after package upgrades". Tests: `Scripts/tests/setup_needrestart_test.sh` (scratch directory via `JMDN_NEEDRESTART_DIR`); `install_services_unit_check_test.sh` now also fails if `--unit-only` runs the needrestart step.

### Fixed

- **Validators handle each consensus message once again, not once per round since they started.** The sequencer asks every committee member to subscribe to the consensus channel at the start of every round, and each request added another handler for the channel; nothing removed them. Every message on the channel was then processed by every handler: on mainnet (v3.0.0-beta.6, 2026-12-10) one validator had 459 handlers after ~47 h of uptime and logged the same message ~117 times in one second, journald dropped millions of lines a day, and CPU grew with uptime until a restart. The handler is now registered once per pubsub instance and channel; a repeated request is still answered as accepted. The three per-message lines on this path ("Received message on channel", "Processing received pubsub message", "Message") are now Debug. After the upgrade, a validator logs `SubscriptionManager: Topic already subscribed, handler already registered` each round instead of `... added handler`, and `handlers_count` stays at 1. No protocol, consensus rule or config change.
- **Shutdown is no longer held up by workers that ignored their stop signal.** Several goroutines started through GRO (pubsub cache cleanup, node heartbeat, the sequencer and buddy vote waits, the BFT prepare/commit loops) waited on another signal and ignored the context GRO hands them, so every stop waited GRO's full timeout. They now stop on that context, and a vote wait interrupted by shutdown returns without processing votes. goroutine-orchestrator is now v0.1.6 (#331).
- **A shutdown during sync catch-up closes ThebeDB instead of skipping it.** The closer polled the block-apply gate with TryLock, which a steady stream of block applies could starve for the whole wait; it now makes one blocking request, so new applies wait and running ones finish. The outbox's SQLite store is checkpointed and closed after ThebeDB. A signal that arrives while a shutdown started by the CLI's `stopService` is already running exits at once, and the profiler is stopped on every stop path (#330).

### Upgrade notes

- **Upgrading:** as for v3.0.0-beta.6 (`sudo ./Scripts/deploy.sh` from a checkout of this tag on systemd nodes; `JMDN_VERSION` + `./Scripts/docker-deploy.sh` on Docker). Nodes on beta.6 and beta.7 can run side by side: the subscription fix changes only how many local handlers a validator registers, not what it sends or answers.
- **`deploy.sh` and a full `install_services.sh` now install `/etc/needrestart/conf.d/50-jmdn-no-autorestart.conf`** where needrestart is installed. After the next unattended upgrade, `sudo needrestart -r l` lists jmdn, PostgreSQL and Redis as deferred: restart them yourself, one node at a time. Opt out with `JMDN_NEEDRESTART_OVERRIDE=0` on each run.
- **Logs:** three per-message INFO lines on the consensus channel are now Debug, and a per-round INFO line reports `handlers_count` for the consensus topic; after the upgrade it should stay at 1 on validators.

## [3.0.0-beta.6] - 2026-12-02

RPC fixes for contract reads, `eth_call` and reverts, Ethereum-compatible transfers, and a forwarded-IP security fix. No consensus rule, protocol, schema or block format change. One new optional setting: `security.cloudflare_proxies`.

### Security

- **Forwarded client IPs can no longer be chosen by the client.** Behind a trusted proxy, jmdn took the left-most `X-Forwarded-For` entry and any `CF-Connecting-IP` header. A cloud load balancer passes both through from the client, so a client could pick its own IP and step around the per-IP rate limits (or claim an address in `trusted_clients`). `X-Forwarded-For` is now read from the right (at most 32 entries), skipping `trusted_proxies` and `cloudflare_proxies`. `CF-Connecting-IP` is honoured only from peers in the new `security.cloudflare_proxies`. `X-Real-IP` is used only when there is no `X-Forwarded-For`.

### Fixed

- **`eth_getStorageAt` and `eth_getCode` return the current value.** Contract storage and code were read through one long-lived state object that cached every slot and code it had read and was never refreshed when a block committed, so a slot or a contract changed after its first read kept its old value until the node restarted. Each read now uses fresh state (#326).
- **`eth_call` simulates with the call's `value` and `gas`.** It ran with value 0, so previewing a payable function failed its `msg.value` check. Gas is the call's own, capped at the per-transaction maximum, or 10,000,000 when unset. A call without `to` (contract creation) is refused with a clear error (#326).
- **Reverts are answered as go-ethereum answers them.** `eth_call` and `eth_estimateGas` return JSON-RPC code `3`, message `execution reverted: <reason>` (`Error(string)` or `Panic(uint256)` decoded) and the raw revert data in `data`, so wallets, Foundry and front ends can show the reason or decode a custom error. They returned `-32000` with no data (#326).
- **`eth_getStorageAt` reports an unreadable slot as an error,** not as zero, which looked like a slot that is really unset (#326).
- **Zero-value transfers with no data and transfers to the sender's own address are accepted,** as on Ethereum; both pay gas like any other transfer. They were refused at submission. A same-nonce transaction does not replace a pending one (#326).
- **`eth_call` no longer logs two INFO lines per call;** they are Debug. The RPC access line still records every call (#326).

### Upgrade notes

- **Behind Cloudflare:** add the Cloudflare edge ranges to `security.cloudflare_proxies` (they may stay in `trusted_proxies` too). `CF-Connecting-IP` is honoured only when Cloudflare connects directly; with Cloudflare in front of another proxy (e.g. a cloud load balancer), its edge appears in `X-Forwarded-For` and is skipped as a trusted hop.
- **Behind a Google Cloud load balancer:** list Google's proxy ranges (`35.191.0.0/16`, `130.211.0.0/22`) **and** the load balancer's frontend IP(s) in `security.trusted_proxies`. The load balancer appends `<client>,<frontend IP>`, so without the frontend IP the frontend IP is taken as the client.
- **No proxy in front:** nothing changes (empty lists trust nobody).
- **Clients that matched `-32000` for a revert:** reverts now use code `3` with `data` (the go-ethereum behaviour).
- **Upgrading:** as for v3.0.0-beta.5 (`sudo ./Scripts/deploy.sh` from a checkout of this tag on systemd nodes; `JMDN_VERSION` + `./Scripts/docker-deploy.sh` on Docker). Nodes on beta.5 and beta.6 can run side by side.

## [3.0.0-beta.5] - 2026-12-02

Upgrade scripts and docs, plus a dependency security update. No consensus, protocol, schema or configuration change.

### Security

- **pion/dtls v3.1.13** (was v3.1.4) for CVE-2026-135388, which the Docker image scan flagged (#324).

### Fixed

- **Upgrades never roll a diverged store back.** `Scripts/deploy.sh` and `Scripts/docker-deploy.sh` rolled back to the previous release whenever the new one failed to start. When jmdn exits 65 (the node's store diverged, see v3.0.0-beta.4), the previous release would write to that store again. Both scripts now stop the service or container on exit 65 (or jmdn's "store diverged" line after the restart), keep the new release, and exit 65; the node must be rebuilt. `deploy.sh` rolls a failed start back automatically on systemd only; on launchd, OpenRC and FreeBSD rc.d it stops the service and prints how to tell a diverged store from other failures (on launchd a start counts as good only once jmdn logs `thebedb: db init OK`, since launchd reports a crash-looping job as loaded; OpenRC and rc.d keep no jmdn output, so there a start counts as good only after `SETTLE_TIMEOUT`, 120 s).
- **Existing systemd installs get the new unit.** `install_services.sh --unit-only` rewrites only the jmdn unit from the checkout's template (the installed `User=` is kept; previous unit kept as `jmdn.service.before-unit-only-<UTC time>`; diff shown; systemd reloaded; nothing restarted). It changes nothing when the new unit would start jmdn differently from the installed one. `deploy.sh` runs it before each restart, so `RestartPreventExitStatus=65` reaches nodes installed before it existed.
- **`deploy.sh` waits for the store to open.** On systemd and launchd it waits for jmdn's `thebedb: db init OK` line (up to `STORE_OPEN_TIMEOUT`, 300 s) before reporting success, so a store refused after a slow first boot is not reported as a good deploy.
- **The v3 node bootstrap builds the current release and checks for a halt.** `Scripts/jmdn_v3base_node_bootstrap.sh` defaults to `JMDN_REF=v3.0.0-beta.5` (it was `v3.0.0-beta.2`, whose unit lacked `RestartPreventExitStatus=65`) and, after boot verification, requires `GET /consensus/apply-halt` to report `"halted":false`: a halt recorded in a snapshot is refused instead of booting a node that applies nothing.

### Upgrade notes

- **systemd (native) nodes:** upgrade with `sudo ./Scripts/deploy.sh` from a checkout of this tag; it updates the unit too. Upgrading by hand instead: `sudo ./Scripts/install_services.sh --unit-only`, then swap the binary and restart.
- **Docker nodes:** set `JMDN_VERSION` and run `./Scripts/docker-deploy.sh` as usual (DOCKER.md §13).
- **launchd / OpenRC / rc.d nodes:** `deploy.sh` does not roll back a failed start any more; follow the steps it prints.
- **If an upgrade exits 65,** do not reinstall the previous release: rebuild the node's store (docs/block-apply-halt.md, "Store diverged").

## [3.0.0-beta.4] - 2026-12-02

Fixes from the 2026-11-30 mainnet incident (four nodes filled their disk and damaged their state), plus the committee locking rule, off by default.

### Added

- **Disk guard.** Block apply refuses a block before touching state while a data volume has less than `storage.min_free_mb` free (default 2048 MiB; 0 disables). Watched: `thebe.kv_path`, the CDC files when CDC is on, and `storage.watch_paths` (list the Postgres data directory there if it is on another volume). The sequencer does not propose while the guard trips. Refusals are retryable: the node falls behind and catches up. Alerts go through the existing `alerts:` flow (#321).
- **Durable block-apply halt.** A halt is also recorded in a pre-allocated file (`storage.halt_file`, default `block-apply-halt` next to `thebe.kv_path`), so a full disk cannot lose it. A store wipe does not remove that file: remove it with the store when rebuilding (#321).
- **Committee locking rule** for consensus, off by default (`locking_from_height: 0`); the node refuses to start with it on unless its prerequisites are configured (#320).

### Changed

- **A diverged store stops the node.** ThebeDB v0.2.0 latches the store when a KV commit fails after its SQL commit, and refuses to open such a store. jmdn then exits 65 after recording a block-apply halt; at runtime it halts block apply and refuses to propose. The systemd unit template adds `RestartPreventExitStatus=65`. Rebuild such a node; do not roll back to an older binary (#322, docs/block-apply-halt.md).
- **RPC block parameters are honoured.** `eth_getTransactionCount` answers past blocks and `finalized`/`safe`; `eth_getStorageAt` and `eth_getCode` serve the latest block only and refuse a past one instead of answering with the latest state (fork tools such as anvil cannot fork this chain yet); block-hash objects get `-32602`. `eth_accounts` returns `[]` (#319).
- **RPC logging:** one access line per call at INFO (method, client, duration, code); full request/response JSON only at DEBUG (#319).
- **Dependencies:** ion v0.5.1, ThebeDB v0.2.0, avc v0.1.0 (#322).

### Upgrade notes

- **First boot builds a new index** (`idx_txn_from_block_nonce`) before the node serves: seconds on a table of a few hundred thousand transactions.
- **Check the disk guard's volumes:** the boot log line `disk guard: threshold 2048 MiB; watching …` lists them; add the Postgres data directory to `storage.watch_paths` if it is on a separate volume.
- **Existing systemd units** lack `RestartPreventExitStatus=65`; v3.0.0-beta.5 adds the tooling to update them (`install_services.sh --unit-only`, run by `deploy.sh`).

## [3.0.0-beta.3]

### Fixed

- **Shutdown always exits.** After a stop jmdn exits (0 on success, 1 otherwise) instead of waiting for the supervisor to kill it, closes ThebeDB/Badger, the Postgres pools, the outbox worker and the libp2p host in order, and bounds the stop (#316).
- **`web3_clientVersion` reports the build again** (`JMDT/<tag>/<os>-<arch>/<go>`) instead of the fixed `JMDT/v1.0.0` (#317).
- **`eth_gasPrice` suggests the protocol base fee (35 gwei).** It returned
  1 gwei, below the 35 gwei base fee every block carries, so wallets that
  price from `eth_gasPrice` proposed a fee under the base fee. The
  `eth_feeHistory` fallback base fee is 35 gwei too. `eth_maxPriorityFeePerGas`
  stays 1 gwei. RPC suggestion only: fees charged at block apply are unchanged.

## [2.0.2] - 2026-11-23

Consensus liveness and serving fixes. A single offline committee member no
longer halts block production, `eth_getCode` is served, and sync serving no
longer exhausts the accounts database. Adds read-only block serving for nodes
migrating to v3base. No protocol, consensus-rule or configuration changes —
nodes can be upgraded one at a time (see _Upgrade notes_).

### Added

- **Read-only `/fastsync/v4` serving for the v3base migration.** With
  `fastsync.serve_v4` enabled, a node registers `/fastsync/v4/head` and
  `/fastsync/v4/getblocks`, so v3base nodes following this network can
  fetch blocks they missed. Serve-only — it never writes — with per-peer and
  global serve limits and stream deadlines. Off by default, intended for the
  sequencer, and removed once the migration completes (#275).
- **Accounts-pool controls.** `JMDN_ACCOUNTSYNC_DB_SLOTS` (1–16, default 4)
  bounds concurrent account-sync scans; `JMDN_ACCOUNTS_POOL_MAX` raises the
  accounts connection-pool cap (raise-only, up to 256; default 30) (#185).

### Fixed

- **Consensus rounds form at quorum.** The sequencer starts a round once a
  Byzantine quorum (`ceil(2n/3)`) of the committee is connected, rather than
  requiring every member — previously a single absent or restarting member
  halted block production network-wide. The committee and certificate
  verification are unchanged; an unpinned or unavailable committee source falls
  back to the previous full-strength gate (#111).
- **`eth_getCode` is served.** The method was not dispatched and returned
  `-32601 Method not found`. The block tag is now optional and defaults to
  `latest`. Every address returns `0x`; no contract code is stored on this
  network (#132).
- **Account-sync serving no longer exhausts the accounts connection pool.**
  Overlapping sync sessions could hold every pooled connection, so
  `eth_getBalance`, `eth_getTransactionCount`, block commit and the sync pages
  themselves failed immediately. Scans now run behind a process-wide bulkhead
  with bounded backoff on exhaustion (#185).
- A goroutine leaked for each database call made with a background context
  (#185).
- A main-database connection was held permanently when block processing could
  not acquire an accounts connection (#185).

### Upgrade notes

No configuration changes are required — the shipped defaults are the intended
ones. `2.0.1` and `2.0.2` nodes interoperate, so the network can be upgraded one
node at a time.

- **The quorum-formation fix takes effect on the sequencer.** Upgrade it first;
  validators can follow at any pace.
- **Leave `fastsync.serve_v4` off** except on the sequencer that v3base nodes
  catch up from.

## [2.0.1] - 2026-07-31

Account lifecycle and state-application. Accounts now come into existence
through block application alone, with an identity every node derives
identically, and account state is applied exactly once per transaction under a
single writer discipline. Requires a coordinated deployment (see
_Upgrade notes_).

### Added

- **Block-carried account identities.** A block carries the canonical identity
  nonce for every account it touches, so every node applying it derives
  byte-identical state. Identities come from a persisted monotonic counter,
  reserved before use — an interrupted allocation leaves a gap, never a
  duplicate. A node holding a different value adopts the carried one the next
  time a block references the account; balances and counters are untouched. The
  field is advisory: outside the canonical block hash, so hashes and
  certificates are unchanged and nodes that do not recognise it ignore it.
- **Transfers to addresses that do not yet exist.** The receiving account is
  created as part of applying the block that funds it
  (`JMDN_ALLOW_NEW_RECEIVER_ACCOUNTS`, default on). Creation is otherwise
  reachable only through block application — balance reads, the identity
  service, operator commands and identity propagation are gated behind
  `JMDN_ALLOW_LOCAL_ACCOUNT_CREATE` (default off).
- **Exactly-once state application.** Reconciliation carries block references
  rather than computed balances and recomputes each block's effects at apply
  time, committing balances and their transaction markers in one atomic write —
  a marker exists if and only if its effect was applied, so a replay is a no-op.
  Live execution and reconciliation serialise against one another.
- **Reconciliation-aware chain-head marker.** The marker is held back while a
  synchronisation run is in flight and advances only once that run's effects are
  confirmed, so live application never begins on top of state still being
  written.
- **Account state fingerprint** — a CLI command emitting a deterministic digest
  of all balances and nonces, so nodes at the same height can be compared
  directly. Volatile local metadata is excluded.
- **Consensus rejection reporting** for blocks declined by the committee.
- **Contention profiling.** Enabling the profiler also enables process-wide
  mutex and block sampling, exposed on the profiler's own listener alongside
  open-descriptor and stream diagnostics. It remains disabled by default and
  binds to loopback when enabled (#101).

### Changed

- **Registering an identity no longer creates a spendable account.** An account
  is created when it is first funded through a block.
- **Fee arithmetic has a single implementation** — validation, execution and
  reconciliation share one helper, removing a separately-derived copy on the
  execution path.
- **Sparse writes preserve stored state.** A synchronisation or propagation
  write carrying no balance or identity information leaves the stored values
  untouched.
- **Identity propagation reports delivery accurately** rather than reporting
  success for an unconfirmed send.
- **Local chain fingerprint is computed incrementally** — per-height leaf hashes
  are cached and only new blocks are folded in, so the periodic check reads the
  delta rather than rescanning the chain. A tip-consistency check and a periodic
  full rebuild bound staleness (#103).

### Fixed

- Header synchronisation negotiates a versioned protocol, so nodes running
  different versions interoperate predictably instead of relying on a shared
  frame format.
- Transaction-nonce bookkeeping is kept separate from account identity on the
  reconciliation path.
- Buddy-list operations no longer stall if a peer-directory call fails partway
  through an update.
- Connection handles are released on the vote-aggregation and peer-sync paths.
- The metrics listener serves only `/metrics`; profiling endpoints are confined
  to the profiler's own listener (#101).

### Dependencies

- Bump `google.golang.org/grpc` 1.79.3 → 1.82.1 (#81).
- Update `JMDN-FastSync` for reconciliation identity handling and versioned
  header synchronisation.

### Upgrade notes

No configuration changes are required — the shipped defaults are the intended
ones. Two points about ordering:

- **Accepting transfers to not-yet-existing addresses is a validation-rule
  change.** A node on this version accepts blocks a `2.0.0` node declines. A
  `2.0.0` node that receives such a block declines it cleanly — it stops at that
  height without storing or partially applying the block, and resumes and
  converges once upgraded. Upgrading the network together avoids the stall.
- **Block producers emit the block-carried identities.** Until a producer runs
  this version, transfers to new addresses behave as on `2.0.0`.

## [2.0.0] - 2026-07-26

Consensus and block-propagation hardening. This release introduces coordinated
**breaking** protocol changes and must be deployed network-wide (see
_Upgrade notes_).

### ⚠ Breaking

- **P2P protocol and topic versions bumped to `2.0.0`.** Consensus and
  block-propagation topics are incompatible with earlier versions.
- **Vote domain v3 only.** A consensus vote is signed over a versioned domain
  binding the network chain id, the block height, and the canonical block hash.
  Earlier domain versions are no longer accepted.
- **Committee size 7, quorum `ceil(2n/3)`.** The voting committee is sized by
  `consensus.max_validators` (default 7) and the Byzantine threshold is derived
  from the authenticated committee size at any `n`.
- **Peer records carry a committee BLS key.** Registration advertises `bls_pub`
  with a proof of possession, and the identity signature covers `bls_pub`
  (`JMDN_EMIT_COMMITTEE_BLS`, default on).
- **New `consensus.*` settings** — `committee_epoch_seconds`,
  `max_validators`, `block_buddy`, and the pinned committee authority key. These
  are operator settings and are not shipped in `jmdn_default.yaml`.
- **File-transfer protocol removed** — the P2P file protocol, its handler, and
  the CLI `SendFile` surface.

### Added

- **Authenticated committee snapshots.** An epoch-pinned committee snapshot is
  verified against a pinned authority public key before it defines the eligible
  validator set, with golden-vector tests covering the canonical encoding.
- **BLS proof of possession** binding a committee key to a peer identity.
- **Authenticated committee-selection requests**, signed with the node's libp2p
  identity key and carried in request metadata.
- **Committee eligibility resolution on validator nodes**, with a short-lived
  cache of the last verified snapshot to ride out transient unavailability.
- **Finalized-block gossip propagation.** Blocks are additionally published to a
  gossip topic that every node subscribes to, so delivery does not depend on a
  direct connection to the producing node. Gossiped blocks run the same
  fail-closed admission gate as direct-stream blocks (`JMDN_BLOCK_GOSSIP`).
- **Observe-only validator reputation model** with alert wiring.
- **Fee-recipient groundwork** — a `FeeRecipients` block field and a shared,
  deterministic `SplitFee` helper (exact, order-independent distribution; an
  empty set reproduces existing behaviour). The field is not yet part of the
  canonical block hash, so blocks carrying it are not admitted until that
  binding lands.
- **Durable equivocation records** that survive a process restart.
- **`genmnemonic`** utility; VRF selection material is sourced from config/env.
- **Richer operational signal** — block-rejection alerts carry the concrete
  reason, buddy-list alerts report each peer's latest block, and committee
  authorization and registration paths log actionable diagnostics.

### Changed

- **Sync monitoring** tightens the propagation-lag tolerance so a node that
  stops advancing triggers catch-up promptly.
- **`block_number` is a plain `uint64`** across the vote-request path.
- **Documentation consolidated** — stale per-folder `README` files removed in
  favour of the top-level docs; internal code comments tidied.
- **Dead code removed** — an unused fallback path, file-transfer metrics, and
  `ParsedZKTransaction.MaxFeeBig`.

### Security

- **Block-bound voting.** Each vote is scoped to exactly one block, on one
  chain, at one height.
- **Single authenticated certificate verifier.** One shared verifier enforces
  the Byzantine quorum over the authenticated committee size, counting one vote
  per validator (de-duplicated by both peer identity and committee key). Every
  consensus path routes through it, so the threshold is computed identically
  everywhere.
- **Authenticated committee membership.** Eligibility comes from the signed
  epoch snapshot with the peer-identity-to-committee-key binding enforced at the
  tally; a node requires a valid, current committee source to take part in
  consensus and declines to participate when one is unavailable.
- **Canonical body binding.** A received block must recompute to its claimed
  block hash and transaction root, and each transaction hash is verified against
  its contents, binding a certificate to the exact transaction set it attests.
- **Committee snapshot freshness.** Snapshots outside the current epoch window
  are declined.
- **Fail-closed block admission.** Remote blocks are fully validated before they
  are forwarded, processed, or persisted, and a block is recorded in the
  duplicate filter only after it validates.
- **Chain linkage with authenticated catch-up.** Parent hash, height, and state
  root are checked against local state; height gaps route to authenticated
  catch-up. Nodes trailing the head beyond a configurable bound abstain from
  voting.
- **Bounded network reads** — the block-propagation stream enforces a maximum
  message size and a read deadline.
- **Signed BFT engine messages** — PREPARE/COMMIT are signed and verified.
- **Authenticated vote-result requests** at the stream boundary (opt-in).
- **Provisioned signing keys.** Vote signing uses the node's provisioned BLS
  key; `JMDN_BLS_KEY_FILE` overrides the default path.
- **Stricter transaction field validation** — negative numeric fields are
  declined at ingress, on remote admission, and at execution.
- **Operator-supplied VRF selection material** is required for node and
  committee selection.

### Fixed

- **Consensus vote requests** carry `block_number` as a numeric value on both
  sides, so vote collection is unaffected by JSON type coercion.
- **Vote aggregation** continues through a peer-weights authorization denial
  instead of aborting the round.
- **Quorum is computed over the main voting committee** — the peers that
  actually vote — so the threshold matches the voting set.
- **Deterministic block application.** A finalized block is applied
  all-or-nothing: any transaction error, including a stale nonce, rolls the
  block back so every node applies the identical transaction sequence, with
  catch-up re-applying the block.
- **Committee selection** requests the full eligible pool and is pinned to the
  signed committee.
- **Peer registration** refreshes the committee BLS key for existing aliases.
- Normalize propagated account state on receipt (#76).
- `eth_*` transaction marshaling/handler corrections (#75).

### Dependencies

- Bump `golang.org/x/crypto` 0.49.0 → 0.52.0 (#77).
- Upgrade `mattn/go-sqlite3` to v1.14.48 (#79).

### Upgrade notes

- **Deploy network-wide.** The protocol version, vote domain, and registration
  payload changes are not backward compatible; nodes on earlier versions will
  not interoperate.
- **Align across the network:** identical `chain_id` and
  `committee_epoch_seconds`, NTP-synced clocks, and a persistent
  `config/bls.json` provisioned on each node before registration.
- **Committee sizing:** ensure at least the quorum count of the `n = 7` voting
  committee is reachable, or lower `consensus.max_validators` to match the
  deployment.
- **Set the production committee authority key** before going live.
- **Rollback levers:** clear the pinned authority key to return to the previous
  eligibility source; `JMDN_ENFORCE_SYNC_GATE=0` and `JMDN_BLOCK_GOSSIP=0`
  disable the vote sync-gate and the gossip fan-out respectively.

## [1.2.2] - 2026-07-14

### Fixed

**RPC**

- **Spec-compliant transaction marshaling** (`gETH/Facade/rpc/handlers.go`).
  Transaction objects returned by `eth_getBlockByNumber(full=true)` now carry
  `blockHash`/`blockNumber`/`transactionIndex` from the parent block (injected
  at marshal time without mutating shared tx objects); pending transactions
  return these fields as JSON `null`. `v`/`r`/`s` are always emitted (`0x0`
  when zero — a zero `v` is valid for EIP-1559), `chainId` is always present,
  and type-2 transactions additionally carry `yParity`, `accessList`, and
  always-present `maxFeePerGas`/`maxPriorityFeePerGas`, with `gasPrice`
  reported as the effective gas price (`min(maxFeePerGas, baseFee + tip)`).
  `accessList`/`yParity` are correctly omitted for legacy (type 0)
  transactions. Locked down by golden-shape tests
  (`gETH/Facade/rpc/marshal_test.go`), including a signer-level proof that
  type-2 `V` is the raw parity bit, keeping the `yParity` mapping valid. (#75)

**Security / Accounts**

- **Fail-closed account loading** (`Security/security_cache.go`,
  `Security/Security.go`). `LoadAccounts` now propagates database errors
  instead of swallowing them; both submission validation (`AllChecks`) and
  block validation (`CheckZKBlockValidation`) reject on load failure rather
  than treating a transient DB error as "account not found".

- **Zero-balance overwrite guard** (`DB_OPs/account_immuclient.go`).
  `storeAccount`'s existence pre-check now distinguishes "key not found"
  from transient errors (timeout, connection drop) and aborts on the
  latter — previously a failed read fell through to writing a fresh
  `Balance: "0"` document over a potentially funded account.

- **Unknown receivers auto-registered safely on submit**
  (`Security/Security.go`). A transaction to a not-yet-registered address
  no longer fails validation: the receiver is simulated with an in-cache
  placeholder during checks and persisted to the accounts DB only after
  the transaction passes every check — rejected transactions never create
  database entries. The cached copy is re-read from the DB after creation
  so it always matches the stored document.

- **Submit-time balance precheck uses the consensus gas formula**
  (`Security/security_cache.go`). `CheckBalanceWithCache` now computes
  gas cost via `config.GasFee` (EIP-1559 aware, identical to what block
  execution charges) instead of an ad-hoc `gasPrice → maxFee → 0`
  fallback.

## [1.2.1] - 2026-07-08

### Added

**Explorer**

- **`/api/stats` total transaction count** now served from the SQLite tx-address
  index (`DB_OPs/txindex/txindex.go`). `CountTransactions` uses
  `SELECT COUNT(DISTINCT tx_hash)` so sender and recipient rows for the same
  transfer are not double-counted. Falls back to the ImmuDB prefix-scan on any
  index error. The index is gated — a partial count during `RebuildIndex` never
  reaches the API. (#67)

**RPC**

- **`eth_getTransactionsByAddress`** (`gETH/Facade/rpc/handlers.go`). Paginated
  address-transaction lookup backed by the new index, with address validation
  and bounded-concurrency (10 in flight) ImmuDB hydration per page. (#55)

- **JSON-RPC batch requests** (`gETH/Facade/rpc/http_server.go`).
  `handleJSONRPC` now detects a `[...]` batch body and processes up to 100
  requests concurrently, returning one array of responses — standard
  JSON-RPC 2.0 batching, previously unsupported. (#50)

**CLI & Ops**

- **`rebuildindex`, `rebuildrange <from> <to>`, `txindexstatus`** — new
  console and `-cmd` gRPC commands (`CLI/CLI.go`, `CLI/CLI_GRPC.go`,
  `CLI/GRPC_Server.go`, `CLI/client.go`, `CLI/proto/Connection.proto`) for
  operating the transaction index from a running node, e.g.
  `docker exec -it jmdn jmdn -cmd txindexstatus`. Documented in `DOCKER.md`. (#55)

**L1 Finality**

- **L1 finality tracking** (`Block/Server.go`, `config/ZKBlock.go`,
  `gETH/Facade/rpc/handlers.go`). Blocks now carry `l1TxHash` / `l1BlockNumber`
  once their rollup commitment is confirmed on L1. New `POST /api/l1-commit`
  and `POST /api/l1-commit-range` endpoints ingest commit data and broadcast
  it to peers over a dedicated gossip channel (`pubsub-l1-commit`) so every
  node's local record stays in sync. `eth_getBlockByNumber` accepts a
  `wantL1Commit` flag to fetch the latest L1-committed block directly. (#59)

**Account Sync**

- **Redis is now auto-provisioned** (`Scripts/setup_dependencies.sh --redis`)
  for the account-sync queue, with secure, idempotent password setup. (#60)

- **Redis AOF persistence configured on bare-metal installs**
  (`Scripts/setup_dependencies.sh`). `appendonly yes`, `appendfsync everysec`,
  and `maxmemory-policy noeviction` are now set and verified against the live
  server on every install — matching the Docker Compose configuration. A Redis
  crash between RDB snapshots loses the account-sync stream; AOF is a
  correctness requirement, not a tuning option. (#66)

**Docker & Deployment**

- **Docker deployment hardened for production, with exchange nodes in
  mind.** Everything below ships in `docker-compose.yml` and a new
  `Scripts/docker-deploy.sh` — no action needed to benefit, though sizing
  and version pinning are worth reviewing on upgrade (`DOCKER.md` §4, §13).

  - **Network reachability improved** — the node's peer-to-peer port is now
    published by default, so a Docker-deployed node can be dialed by other
    peers instead of only reaching out on its own.
  - **Resource governance** — memory/CPU/file-descriptor/process caps on
    every service, scaled to host size via `.env` (see the new
    `.env.docker.example` template and `DOCKER.md`'s sizing table for
    8GB/16GB/32GB/64GB hosts).
  - **Safe, automatic upgrades** — `docker-deploy.sh` pulls, restarts, and
    health-checks the node, automatically rolling back to the previous
    image if the new one fails to come up healthy.
  - **Steadier shutdowns and restarts** — per-service grace periods tuned
    to how long each component actually needs to stop cleanly, zombie
    process reaping, and a two-tier health check (Explorer API with a
    time-bounded JSON-RPC fallback) so a node running the minimal config
    doesn't show falsely unhealthy.
  - **Tighter default port exposure** — only what's needed for standard
    node operation is published out of the box; a few narrowly-scoped
    ports stay off by default, documented in `PORTS.md` for anyone with a
    specific reason to turn them on.
  - **Cleaner upgrades going forward** — the image version and Compose
    project name now live in a local `.env` file instead of the tracked
    `docker-compose.yml`, so pulling the latest repo changes never
    conflicts with an operator's pinned version again. (#62)

### Changed

- **Address-transaction pagination hardened for accuracy and consistency**
  (`explorer/addressOps.go`, `gETH/Facade/rpc/handlers.go`). Results are
  strictly and deterministically ordered, so paging through a large
  transaction history returns each entry exactly once, including for
  addresses with several transactions in the same block. Page size and
  offset are bounded for consistent response times on large histories,
  and lookup availability is clearly signaled to callers for smooth retry
  behavior. (#55)

- **Transaction parsing switched from RLP decoding to `UnmarshalBinary`**
  (`gETH/Facade/Service/Service.go`), so legacy, EIP-2930, and EIP-1559
  transactions are all parsed consistently on submission. (#53)

- **FastSync V1 retired** — superseded by FastsyncV2. CLI commands
  (`fastsync`, `firstsync`) return an explicit retirement message pointing to
  the V2 equivalents. The AVRO whole-DB exchange path and its backing code are
  removed. (#66)

**Graceful Shutdown**

- **Shutdown sequence now bounded end-to-end** (`main.go`,
  `logging/ion_Builder.go`). OTEL/tracing flush on shutdown is now
  time-boxed at 3s instead of running under an unbounded context — matters
  once tracing is enabled and the collector is slow or unreachable. The
  overall shutdown sequence also now runs under its own deadline, kept
  under Docker's `stop_grace_period`, so a stall anywhere in it is logged
  and the process exits cleanly instead of being silently SIGKILLed.

### Fixed

**RPC**

- **`eth_getTransactionCount` returned the same value for every address**
  (`gETH/Facade/Service/Service.go`) — the lookup ignored the `addr` parameter
  entirely (`DB_OPs.CountTransactions(nil)`). Now returns the account's actual
  `TxNonce`. (#50)

- **Block responses missing standard Ethereum JSON-RPC fields**
  (`gETH/Facade/rpc/handlers.go`) — `eth_getBlockByNumber` /
  `eth_getBlockByHash` did not include `stateRoot`, `receiptsRoot`,
  `logsBloom`, `extraData`, `miner`, or PoW-compatibility placeholders
  (`sha3Uncles`, `nonce`, `difficulty`, `mixHash`, `uncles`), which some
  wallets and explorers require to accept a block. `baseFeePerGas` now falls
  back safely for blocks written before the field existed. (#50)

- **`eth_getTransactionReceipt` fabricated a log entry and errored on pending
  transactions** (`DB_OPs/Facade_Receipts.go`, `gETH/Facade/rpc/types.go`).
  Generated receipts no longer include a synthetic log entry that never came
  from the chain. A transaction that hasn't been mined yet now returns
  `null`, per spec, instead of a JSON-RPC error — fixes repeated failed
  lookups from wallets polling for a receipt. (#56)

- **Transaction-hash lookups were case-sensitive** (`DB_OPs/immuclient.go`) —
  stored keys are always lowercase; a mixed-case hash from a caller would
  silently fail to match. Reads now normalize to lowercase, matching the
  write path. (#56)

**Transaction Submission & Security**

- **Signature verification for typed transactions** (`Security/Security.go`).
  `CheckSignature` now uses `LatestSignerForChainID` to recover EIP-2930 and
  EIP-1559 signatures correctly, alongside the existing legacy (V=27/28) path. (#53)

- **Contract deployment transactions were rejected** (`Security/Security.go`).
  `CheckAddressExistWithCache` treated a nil `to` address (a contract
  deployment) as invalid; deployments are now correctly exempted from the
  receiver-existence check. A related nil-pointer panic in trace attributes
  was also fixed. (#53)

**mTLS**

- **Missing client certificate caused a fatal error instead of a fallback**
  (`pkg/gatekeeper/tls.go`). Nodes connecting to endpoints that don't require
  a client certificate (e.g. public gateway endpoints) failed outright,
  blocking all transaction submissions through that route. Now falls back to
  one-way TLS and only hard-fails if a cert file exists but is unreadable or
  invalid. (#51)

**Consensus & Voting**

- **Vote rejection reasons were discarded** (`Sequencer/Consensus.go`,
  `Vote/Trigger.go`, `AVC/BuddyNodes/MessagePassing/`). `ProcessVotesFromCRDT`
  now returns and propagates the reason a vote was rejected, surfaced through
  to consensus output instead of a bare pass/fail — improves operator
  visibility into why a vote didn't succeed. (#57)

- **Block processing and storage could run out of order**
  (`messaging/broadcast.go`) — local block processing now happens strictly
  before the block is considered committed, closing a window where a block
  could be marked stored before its transactions were fully applied. (#57)

**CLI**

- **DID lookups used the wrong ImmuDB client** (`CLI/CLI_GRPC.go`) —
  corrected to use the DID-specific client, matching how other CLI
  account/DID commands connect. (#57)

**Networking**

- **Duplicate GossipSub routers could silently break existing subscriptions**
  (`config/PubSubMessages/GossipSub_Helper.go`) — router/topic instances are
  now a per-host singleton, preventing a second registration from orphaning
  the first. (#59)

**Account Sync & Balance Correctness**

- **Balance corruption on reconciliation** (`config/gasfee.go`,
  `FastsyncV2/deltas.go`, `messaging/BlockProcessing/Processing.go`). Gas fee
  calculation during reconciliation used different constants and fallback values
  than the live execution path, causing balances to be re-corrupted on every
  catchup. A shared `config/gasfee.go` now provides one formula used by both
  paths. (#64)

- **Account updates clobbered DID, type, and metadata fields** — drain worker
  updates now merge into the stored account instead of overwriting it. LWW
  timestamps are set by the producer so replayed stale entries cannot overwrite
  newer data. (#64)

- **Per-transaction balance and marker writes were not atomic**
  (`messaging/BlockProcessing/Processing.go`, `DB_OPs/tx_markers.go`). A crash
  mid-block left partially-applied balances with no marker; replay re-applied
  the prefix, double-counting. All staged balance effects and the tx-processed
  marker now commit in one ImmuDB `ExecAll` per transaction. (#64)

- **Recon anchor could advance ahead of drained data**
  (`DB_OPs/Nodeinfo/account_sync_drainwait.go`). The reconciliation anchor
  marked ranges as applied before the Redis queue was flushed; a queue loss
  (crash, eviction) silently skipped those ranges permanently. The anchor now
  only advances after confirming the enqueued stream IDs have been applied and
  ACKed by the drain worker. (#64)

- **`latest_block` marker had four concurrent writers with no ordering guard**
  (`DB_OPs/latest_block.go`). Out-of-order stores (PoTS WAL replay, catchup
  batches, sync workers) regressed the tip; header-skeleton blocks advanced it
  past the data-complete tip. All writers now go through a single monotonic
  choke point. (#64)

**Transaction Index**

- **HandleSync and PoTS blocks were not indexed** — blocks synced by the
  FastsyncV2 HandleSync and PoTS gap-fill paths were stored but never written
  to the SQLite tx-address index, causing `eth_getTransactionsByAddress` to
  return stale results between catchups. `EnsureReady` is now called at the
  end of `handleSyncInternal` to close the gap. (#66)

- **Non-sequencer nodes' live blocks were not indexed** — `blockPropagation`
  stored and processed pubsub-received blocks but never called `IndexBlockAsync`,
  so the index drifted continuously staler on non-sequencer nodes.
  `IndexBlockAsync` is now called after every stored block on this path,
  matching the sequencer path. (#66)

**Deployment**

- **Redeploying via `deploy.sh` silently failed to update the node's
  startup wrapper** (`Scripts/deploy.sh`) — the script wrote the updated
  wrapper to a filename the systemd/launchd/rc.d service definitions never
  referenced, so wrapper changes never took effect on redeploy, only on a
  fresh install. Now writes to the correct path. (#60)

### Security

- **Data race on chain-ID and cached transaction signers**
  (`Security/Security.go`) — `expectedChainID` and its derived signers are now
  guarded by a `sync.RWMutex` (`signerMu`), closing a race between startup
  configuration and concurrent transaction verification. (#53)

### Performance

- **Address-history lookups optimized for concurrent throughput and
  reliability.** Reads and writes use separated processing paths so lookups
  stay fast even during a large background catch-up. Startup no longer waits
  on a full historical catch-up to complete — indexing continues in the
  background while the node comes online, with a clear readiness signal
  until the first pass finishes. Progress tracking is now monotonic, so an
  out-of-order background batch can never move it backwards relative to
  already-processed live data. Background indexing work is bounded and
  queued rather than unbounded, with a clean shutdown path. Covered by 18
  new unit tests, including concurrency and shutdown-race scenarios. (#55)

- **Bounded-concurrency ImmuDB hydration for address-transaction pages**
  (`explorer/addressOps.go`, `gETH/Facade/rpc/handlers.go`) — up to 10
  concurrent point-fetches per page instead of a sequential loop. (#55)

## [1.2.0] - 2026-06-29

### Added

**Docker & Deployment**

- **Docker deployment stack** (`Dockerfile`, `docker-compose.yml`,
  `Scripts/docker-entrypoint.sh`, `Scripts/bootstrap_sync.sh`, `DOCKER.md`).
  Multi-architecture image (linux/amd64, linux/arm64, linux/arm/v7) built from
  `golang:1.25.3-bookworm` / `debian:bookworm-slim`. Includes Yggdrasil
  (required when `network.yggdrasil: true`). The `jmdn` user/group are pinned
  to UID/GID 3322 to match immudb container volume ownership.
  `docker-entrypoint.sh`: root-to-unprivileged privilege drop (gosu), TLS
  certificate generation (CA + 8 service certs), two deployment modes —
  embedded immudb or externally managed (`IMMUDB_EXTERNAL=true`).
  `bootstrap_sync.sh`: GCS snapshot restore with MD5 verification and a
  `.bootstrapped` sentinel to skip restore on subsequent starts.
  `docker-compose.yml`: immudb, Redis (AOF), and jmdn with optional bootstrap
  profile. `DOCKER.md` is the full operator guide.

**Sync Protocol**

- **FastSync V2 engine** (`FastsyncV2/fastsyncv2.go`).
  Replaces the legacy sync engine. V2 introduces a structured 5-phase protocol
  over libp2p — PriorSync → HeaderSync → DataSync → Reconciliation → PoTS —
  that brings any node to full, verified parity before it participates in
  consensus. Resolves account state divergence independently of block sync.
  CLI aliases `fastsync`, `fastsyncv2`, and `firstsync` all dispatch to V2.
  `fastsync.enabled` registers protocol handlers; `fastsync.enable_pulling`
  gates all local DB writes, allowing sequencers to serve without accepting
  remote state.

- **CatchUpSync — 8-phase post-bootstrap gap-fill** (`FastsyncV2/catchup.go`).
  `HandleCatchUpSync(ctx, fromBlock, targetPeer)` fills header and data gaps
  without repeating Merkle bisection. Phases: (1) availability probe,
  (2) header gap scan + fetch, (3) data gap scan + fetch + tagged-account scan,
  (3.5) missing account fetch, (4) account sync, (5) delta reconciliation,
  (6) re-auth (disabled; AUTH TTL = 48 h), (7) PoTS, (8) post-sync
  verification — advances `latest_block` to remote tip only on clean pass.

- **Single-pass delta reconciliation engine** (`FastsyncV2/deltas.go`).
  `computeAccountDeltas(fromBlock, toBlock)` — one O(blocks) pass; replaces
  O(accounts × blocks) per-account scan. Applies sender debit, receiver credit,
  coinbase credit (gas/2, remainder to coinbase), ZKVM credit (gas/2).
  EIP-1559 and legacy gas price selection. SQLite anchor
  (`fastsync:last_reconciled_block`) via `effectiveReconRange` /
  `markReconComplete` prevents double-counting on re-runs.

- **Canonical Merkle package** (`internal/merkle/`).
  `hashBlock` — canonical SHA-256 leaf hash over all `ZKBlock` fields
  (excluding `BlockHash`); big-endian, length-prefixed, nullable pointer flags,
  per-tx sub-hash; encoding stable across node versions.
  `BuildLocalMerkleRoot` — iterates 0..head, zero-hashes missing blocks.
  Replaces `DB_OPs/merkletree/merkle.go` (deleted).

- **SyncMonitor — background divergence detection** (`internal/syncmonitor/`).
  Builds local Merkle root on a configurable interval, reports to seednode via
  `ReportBlockState`, triggers CatchUpSync on divergence. Six hardening
  measures: startup jitter, propagation guard (30 s window), consecutive
  threshold (2 detections before reconcile), block-delta filter (≤3 blocks =
  propagation lag), seednode grace period (3 failures before marking
  unreachable), adaptive interval (1.5× backoff in sync / halve on divergence,
  `time.Timer`). Unit tests cover all six. Activated when
  `fastsync.enable_catchup: true`.

- **`ReportBlockState` RPC on `PeerDirectory`** (`seednode/proto/`).
  `BlockStateReport` (peer ID, block head, 32-byte Merkle root, timestamp) →
  `BlockStateResponse` (sync verdict, sequencer head/root, recommended sync
  peers). `seednode.Client.ReportBlockState`: 15 s timeout. Proto source
  renamed to `peer.proto`; Go package path updated to
  `gossipnode/seednode/proto;peerpb`.

**CLI & RPC**

- **`CatchUpSync` CLI RPC** (`CLI/proto/Connection.proto`).
  `rpc CatchUpSync(CatchUpRequest) returns (SyncStats)`. Exposed as
  `jmdn -cmd catchup <peer-multiaddr> <from-block>`.

- **`FastSyncV2` and `AccountSync` gRPC RPCs** (`CLI/proto/Connection.proto`).
  Two new methods on `CLIService`. Existing `FastSync` / `FirstSync` preserved.

- **`accountsync` CLI command** — syncs only missing accounts from a peer
  without touching block data. Backed by `CLI_GRPC.HandleAccountSync` /
  `GRPC_Server.AccountSync`.

- **HTTP sync endpoints** (`gETH/Facade/rpc/sync_handlers.go`).
  `GET /sync/status` — current SyncMonitor state as JSON.
  `POST /sync/reconcile` — immediate sync check.

**Database & Storage**

- **Redis Stream account sync worker** (`DB_OPs/Nodeinfo/account_sync_redis.go`,
  `account_sync_worker.go`). Account writes enqueued via `XADD`, consumed by
  background worker (`XREADGROUP` / `XACK`), decoupling callers from ImmuDB's
  ~15 s commit latency. Node boots without Redis (async 30 s retry loop).

- **ImmuDB block adapters for V2** (`DB_OPs/Nodeinfo/`).
  Seven new files providing isolated read/write layers for the V2 engine:
  `immudb_adapter.go`, `immudb_auth.go`, `immudb_block_iterator.go`,
  `immudb_blockheader_iterator.go`, `immudb_block_nonheaders.go`,
  `immudb_data_writer.go`, `immudb_headers_writer.go`.

- **`GetTransactionsByAccountInRange`** (`DB_OPs/account_immuclient.go`).
  Bounded block-range scan; used by the delta reconciliation engine.

- **`notifyBlockReceived` propagation signal** (`DB_OPs/Nodeinfo/immudb_adapter.go`).
  `lastBlockReceivedNs atomic.Int64` updated after every `WriteData` /
  `WriteHeaders`. Exposed as `LastBlockReceivedAt() time.Time` for the
  SyncMonitor propagation guard.

**Configuration**

- **`FastSyncSettings`, `RedisSettings`, `DatabaseSettings` config structs**
  (`config/settings/`). New `fastsync:` and `database.redis:` sections.
  Full Viper defaults and env-var bindings. `jmdn_default.yaml` updated.

- **`DatabaseSettings.Address` and `DatabaseSettings.Port`**.
  ImmuDB target configurable at runtime. `DBAddress` / `DBPort` promoted from
  constants to variables, overridden at startup. Defaults: `localhost:3322`.

**Security & Observability**

- **`AccountSnapshot` struct** (`messaging/BlockProcessing/Processing.go`).
  Captures `{Balance, TxNonce, TxCountSent, UpdatedAt}` before each block;
  used by `rollbackState` on any transaction failure.

- **`PullAllowed` flag on `CommandHandler`** (`CLI/CLI.go`).
  Set from `fastsync.enable_pulling`. All pull-capable handlers check it and
  reject if false.

- **OTEL custom exporter headers** (`config/settings/`, `logging/otelsetup/`).
  `Headers map[string]string` on `LogOTELSettings`; field-by-field assignment
  ensures propagation through setup.

- **Security service Viper defaults** (`config/settings/loader.go`).
  All `security.services.*` entries registered with `SetDefault` for full
  env-var override.

- **`account_sync_enqueue_test.go`** — unit tests for chunked-enqueue logic
  using a recording mock; no live Redis or ImmuDB required.

- **`jmdn.yaml` added to `.gitignore`** — prevents accidental credential
  commits. Also added: `internal/WAL/.tmp/*`, `.claude/*`, `.cursor/*`.

### Changed

**Sync**

- **FastSync V2 Phase 5 rewritten to delta reconciliation**
  (`FastsyncV2/fastsyncv2.go`). Uses `computeAccountDeltas` +
  `ReconcileWithDeltas` + `effectiveReconRange` / `markReconComplete`.
  `NewFastsyncV2` gains `ctx context.Context`. AccessList duplicate encoding
  fixed.

- **`FastSyncSettings` keys updated** (`config/settings/`).
  Removed: `pull_on_startup`, `allowed_peers`.
  Added: `enable_catchup` (bool, default `false`), `catch_up_from_block`
  (uint64, default `0`), `sync_check_interval` (duration, default `10m`).

- **`firstsync` mode argument removed** (`main.go`, `CLI/CLI.go`).
  `jmdn -cmd firstsync <peer> <server|client>` → `jmdn -cmd firstsync <peer>`.
  All three aliases route to V2. ⚠️ Scripts using `firstsync … server` or
  `firstsync … client` must be updated.

**Database**

- **`latest_block` write consolidated to end of batch**
  (`DB_OPs/Nodeinfo/immudb_data_writer.go`). Single write using
  `highestWritten` / `didWriteBlock` flags; genesis block 0 handled correctly.

- **Block iterator position correctness**
  (`DB_OPs/Nodeinfo/immudb_block_iterator.go`). Positionally-correct
  nil-padded slice indexed by `BlockNumber`; prevents position corruption when
  ImmuDB omits missing entries.

- **`configToFastsyncBlock` direct field assignment** — replaces JSON
  round-trip with direct struct field copy.

- **Redis fallback for account writes** (`DB_OPs/Nodeinfo/immudb_account_manager.go`).
  `WriteAccounts` / `BatchUpdateAccounts` fall back to direct ImmuDB writes
  when Redis is unavailable or enqueue fails.

- **DB timeouts and batch sizes increased**.
  `GetTransactionsForAccount`: 10 s → 60 s.
  `GetTransactionsByAccount`: 8 s → 120 s; batch 100 → 500; uses
  `GetBlocksRange`. `BulkGetBlock`: `WithCancel` → `WithTimeout(30 s)`.

- **Account struct** (`DB_OPs/account_immuclient.go`).

  | Field | Before | After | Purpose |
  |---|---|---|---|
  | `Nonce` (formerly `StateID`) | `time.Now()`-based | `GenerateARTNonce()` | deterministic ART leaf index |
  | `TxNonce` | — | `uint64` | Ethereum transaction nonce |
  | `TxCountSent` | — | `uint64` | send counter |

- **`UpdateAccountBalance` signature** — adds `blockTimestamp int64`;
  `UpdatedAt` is now deterministic across nodes.

- **`BatchRestoreAccounts` signature** — `context.Context` first param;
  operations chunked at 1000 per ImmuDB tx; single `GetAll` replaces
  per-account `Get` calls.

- **`SecurityCache` method renames** — `UpdateNonce` → `UpdateTxNonce`;
  `GetNonce` → `GetTxNonce`.

- **`TxNonce` and `TxCountSent` on account update wire struct**
  (`DB_OPs/Nodeinfo/account_sync_worker.go`). Propagated through
  `BatchUpdateAccounts` and `batchUpdateAccountsDirect`.

**Consensus & Messaging**

- **Trace context propagation through consensus pipeline**
  (`Sequencer/consensus_statemachine.go`, `Sequencer/Consensus.go`).
  `warmup`, `BroadcastAndProcessBlock`, `CleanupSubscriptions` propagate
  `context.Context`; active OTEL span carried end-to-end.

- **Structured logging across consensus internals** — all `log.Printf` /
  `fmt.Printf` replaced with `logger().NamedLogger` structured calls carrying
  span context, block number, hash, and consensus outcome.

- **Error wrapping** — `fmt.Errorf("…: %v", err)` → `fmt.Errorf("…: %w", err)`
  throughout `Sequencer/` and `messaging/`.

- **Hot-path per-vote logging removed** (`Sequencer/Triggers/Maps/vote_results.go`).
  `StoreVoteResult` and `ClearVoteResults` no longer emit on every call.

- **Block transaction ordering** — `sortTransactionsByNonce` removed;
  sequencer-determined order is canonical.

- **`processTransaction` / `deductFromSender` / `addToRecipient` signatures**
  — all accept `blockTimestamp int64`; `deductFromSender` takes
  `*config.Transaction` for execution-time nonce check.

**API & gRPC**

- **gRPC middleware context propagation** (`gETH/gETH_Middleware.go`,
  `gETH/Server.go`). All seven middleware functions accept and forward
  `ctx context.Context`; hardcoded `context.WithCancel(context.Background())`
  in `_SubmitRawTransaction` removed.

- **`DID.RegisterDID` timestamps** — `Unix()` → `UnixNano()`.

- **HTTP server timeouts** (`explorer/api.go`) — 10 s → 60 s.

- **`SyncStats.Error` checked in CLI output** — sync commands exit non-zero
  on failure instead of silently succeeding.

- **`TimeTaken` unit** — CLI prints seconds (`%ds`) not milliseconds.

- **Vote submission logging** (`Vote/Trigger.go`) — logs target peer ID on
  each retry and on success.

**Seed Server**

- **Seed server hardened** (`seed/seed.go`). Per-peer rate limiting:
  5 reg/hour, burst 5, 2 h lazy eviction. Registry size cap at
  `MaxTrackedPeers`. All `fmt.Print*` → structured `log.Printf("[seed] …")`.

- **`ConnectionPool.MaxConnections`** (`config/ConnectionPool.go`): 20 → 30.

**Housekeeping**

- **`.gitignore`** — `test_results/` added.

- **Legacy FastSync V1** (`fastsync/fastsync.go`) — `BatchRestoreAccounts`
  updated to new signature.

### Fixed

**Sync & Merkle**

- **Stale `latest_block` marker before catchup**
  (`DB_OPs/Nodeinfo/immudb_adapter.go`). `ReconcileBlockNumber()` scans up to
  500 blocks ahead of the stored marker to find the true highest contiguous
  block. PubSub propagation can write blocks without advancing the marker,
  causing a lower Merkle fingerprint to be reported than the node actually holds.

- **SyncMonitor reconcile goroutine ordering race**
  (`internal/syncmonitor/monitor.go`). State reset (counter + interval) now
  occurs before `reconciling.Store(false)`, closing the window for a concurrent
  re-trigger. `immediateRecheck` only fires on success.

- **Merkle hash divergence between PubSub and DataSync paths**
  (`internal/merkle/hash.go`). `nil` and `big.Int(0)` now produce identical
  leaf hash encoding (`v == nil || v.Sign() == 0`).

- **Merkle hash divergence on fast-synced nodes**
  (`DB_OPs/Nodeinfo/immudb_block_nonheaders.go` et al.). `ChainID`,
  `AccessList`, and `LogsBloom` were not serialised in V2 protobufs; all three
  now round-trip correctly.

- **`HeadersWriter` prematurely advancing `latest_block` marker**
  (`DB_OPs/Nodeinfo/immudb_headers_writer.go`). Marker is snapshotted before
  `WriteHeaders` and restored unconditionally, preventing explorer and
  `StartupSync` from treating a headers-only node as fully synced.

- **Duplicate ChainID / AccessList encoding**
  (`DB_OPs/Nodeinfo/immudb_block_nonheaders.go`). Redundant encoding block
  removed — both fields were written twice into the serialised non-header record.

- **TLS client loader fails when `ca.crt` is absent** (`pkg/gatekeeper/tls.go`).
  Three-tier CA resolution: explicit policy override → local `ca.crt` → OS
  system cert pool. Missing `ca.crt` is no longer an error for public endpoints.

**Consensus**

- **Consensus-not-reached propagated as an error**
  (`Sequencer/consensus_statemachine.go`). `BroadcastAndProcessBlock` returns
  `nil` on quorum failure; round ends cleanly.

- **Local block processing inside broadcast layer**
  (`messaging/broadcast.go`). `ProcessBlockLocally` call sites removed from
  `BroadcastBlockToEveryNodeWithExtraData`; processing is now the sole
  responsibility of `BroadcastAndProcessBlock`.

- **Pubsub unsubscribe failure logged at wrong level**
  (`Pubsub/Subscription/Subscription.go`). `Error` → `Warn`.

- **Pubsub topic close race** (`Pubsub/Subscription/SubscriptionManager.go`).
  Both `Unsubscribe` and `Shutdown` now call `sm.gps.CloseTopic(topic)`
  instead of a cached local reference.

**Security / Nonce**

- **Same-block nonce replay — two-layer defence.**
  Layer 1 (admission, `Security/Security.go`): `SecurityCache` advances
  `TxNonce` immediately on acceptance; duplicate rejected at gate.
  Layer 2 (execution, `Processing.go`): `deductFromSender` re-checks nonce
  against DB and writes `TxNonce = tx.Nonce + 1` + `TxCountSent++` durably.

- **Block processing rollback left dirty nonce state**
  (`Processing.go`). `rollbackBalances` replaced by `rollbackState`, which
  restores `Balance`, `TxNonce`, `TxCountSent`, and `UpdatedAt` from pre-block
  snapshot.

- **`PutNonceofAccount` ART key collision**
  (`DB_OPs/account_immuclient.go`). `time.Now().UnixNano()` + atomic counter
  removed; `CreateAccount` calls `GenerateARTNonce()`.

**Database**

- **`BatchRestoreAccounts` duplicate-key error** — deduplication (LWW by
  `UpdatedAt`) applied before `ExecAll`.

- **`BatchRestoreAccounts` DID and metadata loss** — merges `DIDAddress`,
  `CreatedAt`, `AccountType`, `Metadata` from existing DB record before write.

- **`getKeysBatch` prefix scan** (`DB_OPs/immuclient.go`). `Desc: true` →
  `Desc: false`; descending scans were falling past the prefix boundary.

- **`CheckNonceAndGetLatest` uint64 underflow** (#22). Loop restructured to
  top-decrement; `startBlock == 0` no longer wraps to `math.MaxUint64`.

- **`immudb_account_manager` key-not-found** — `GetAccountByAddress` returns
  zero balance instead of error on missing key.

- **`GetLatestBlockNumber` non-deterministic** — retry-with-reconciliation
  wrapper removed; single direct read.

**WebSocket**

- **WebSocket block poller spawning duplicate goroutines**
  (`Service_WS.go`). `isPolling bool` flag inside the `newHeadsSubscriptions`
  mutex closes the race between two simultaneous `SubscribeNewHeads` calls.

- **WebSocket new subscriber receiving historical blocks from genesis** —
  `lastProcessedBlock` seeded from `GetLatestBlockNumber` before the poll loop.

- **`pollForNewBlocks` goroutine leaked on shutdown** — `for range ticker.C`
  replaced with `select { case <-ctx.Done(): return; … }`.

**Housekeeping**

- **`eth_getBalance` error on unknown address** (`gETH/Facade/Service/Service.go`)
  — returns `big.NewInt(0)` on key-not-found instead of an error.

- **P2P DID gossip discarding network ART Nonce** (`messaging/DIDPropagation.go`)
  — `StorePropagatedAccount` replaces `CreateAccount`; received nonce preserved.

- **`defer ctx.Done()` no-op** (`CLI/client.go`) — removed.

- **Go 1.25 deprecation warnings** — `ioutil` → `os`; `reflect.Ptr` →
  `reflect.Pointer`.

### Removed

- **`DB_OPs/merkletree/merkle.go`** — replaced by `internal/merkle/`.
- **`FastSyncSettings.PullOnStartup` and `FastSyncSettings.AllowedPeers`** — removed along with the startup sync goroutine in `main.go`.
- **`explorer/BlockOps_Helper.go`** — single-line pass-through wrappers; callers now use `DB_OPs` directly.
- **Debug `fmt.Printf(">>> [DB]…")` output** — removed from `GetAllKeys`, `getKeysBatch`, `SafeCreate`, and `GetZKBlockByNumber`.

### Performance

- **Explorer, JSON-RPC facade, and gRPC server switched to proof-free reads**.
  Routine query endpoints (`getBlockByNumber`, `getBlock`, `listBlocks`,
  `getTransactionBlock`, `getLatestBlock`, `streamBlocks`, `checkForNewBlocks`,
  `BlockByNumber`, `TxByHash`, `getBlockForSubscription`, `_GetBlockByNumber`)
  now use `ReadZKBlockByNumber` / `ReadZKBlockByHash` (plain `Get`, no Merkle
  proof). `VerifiedGet` preserved for trust-critical paths only.

- **`ReadZKBlockByNumber`** — renamed from `GetZKBlockByNumberFast`; accepts
  `ctx context.Context`. Establishes convention: `Read*` = plain `Get`;
  `Get*` = `VerifiedGet`.

- **`ReadZKBlockByHash`** — new fast hash-based lookup; two-step:
  `PREFIX_BLOCK_HASH + hash` → key → data.

- **`withRetry` on `Read` and `SafeRead`** — the two lowest-level ImmuDB
  primitives now retry on transient failure, matching write behaviour.

- **Context cancellation guards in block-scanning loops** — `ctx.Err()`
  checked at loop head in `GetTransactionsByAccount`,
  `GetTransactionsByAccountPaginated`, `CheckNonceAndGetLatest`, `GetLogs`,
  `checkForNewBlocks`, and the WS poller.

- **Caller-owned context propagated to DB read functions** —
  `GetLatestBlockNumber`, `GetTransactionBlock`, and `ReadZKBlockByNumber` no
  longer construct internal `context.WithTimeout(context.Background(), 5s)`;
  they accept and forward the caller's context.

### Dependencies

| Package | Change |
|---|---|
| `protoc` (build tool) | `v6.33.1` → `v7.34.1` |
| `JupiterMetaLabs/JMDN-FastSync` | Added — `v0.0.0-20260604113915-c1470ecc039d` |
| `redis/go-redis/v9` | Added — `v9.19.0` |
| `shirou/gopsutil` | Added — `v3.21.11+incompatible` (indirect) |
| `JupiterMetaLabs/JMDN_Merkletree` | `v0.0.0-20260205…` → `v0.0.0-20260413…` |
| `JupiterMetaLabs/ion` | `v0.3.5` → `v0.4.2` |
| `go.opentelemetry.io/otel` | `v1.40.0` → `v1.42.0` |
| `google.golang.org/grpc` | `v1.78.0` → `v1.79.3` |
| `grpc-ecosystem/grpc-gateway/v2` | `v2.27.3` → `v2.28.0` |
| `klauspost/compress` | `v1.18.2` → `v1.18.5` |

## [1.1.1] - 2026-04-24

### Added
- CERT-IN security audit certificate (TERA/CERT-IN/03/2026/CR/16)
  with verification instructions ([VERIFICATION.md](./audits/2026-03-terasoft-certin-vapt/VERIFICATION.md))
- Trusted clients configuration for rate-limit bypass (#20)
- Security audit badges and section in README

### Fixed
- Initialize expectedChainID at startup, independent of BlockGen —
  fixes crash on non-sequencer nodes (#21)
- Alerts viper bindings and centralized config access (#17)
- Replace hardcoded web3_clientVersion with build-flag driven version (#26)

### Changed
- Lazy load alerts service and isolate configuration (#16)
- CI workflows now trigger on release branches (#15)

### Removed
- Internal pre-release analysis files containing sensitive findings
- Temporary rollout observability logs (#18)

## [1.1.0] - 2026-03-09

### Added
- Initial public release of JMDN
- Open source release baseline documentation
- SonarQube pipeline configuration
- Rate limiting and security hardening (#3)
- File/directory permission tightening and ReadHeaderTimeout (#4)
- Parameterization of systemd SERVICE_USER (#11)

### Fixed
- SQL injection findings in sqlops using pre-built statements (#12)
- Dynamic SQL execution warnings resolved (#9)
- Config viper override merging (#7)
- Staticcheck formatting and redundant types (#6)

## [1.0.0] - 2026-02-24

### Added
- Initial open source release

[2.0.0]: https://github.com/JupiterMetaLabs/jmdn/compare/v1.2.2...v2.0.0
[1.2.2]: https://github.com/JupiterMetaLabs/jmdn/compare/v1.2.1...v1.2.2
[1.2.1]: https://github.com/JupiterMetaLabs/jmdn/compare/v1.2.0...v1.2.1
[1.2.0]: https://github.com/JupiterMetaLabs/jmdn/compare/v1.1.1...v1.2.0
[1.1.1]: https://github.com/JupiterMetaLabs/jmdn/compare/v1.1.0...v1.1.1
[1.1.0]: https://github.com/JupiterMetaLabs/jmdn/compare/v1.0.0...v1.1.0
[1.0.0]: https://github.com/JupiterMetaLabs/jmdn/releases/tag/v1.0.0
