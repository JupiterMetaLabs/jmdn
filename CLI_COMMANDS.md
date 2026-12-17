# CLI Command Reference for Non-Interactive Mode

## Overview

The JMDT Decentralized Network Node supports two modes:
1. **Interactive Mode**: Connect to the running service and use an interactive shell
2. **Command Mode**: Execute single commands via `./jmdn -cmd <command>`

## Command Execution

When running as a systemd service, use command mode to execute operations:

```bash
./jmdn -cmd <command> [arguments...]
```

### Enabling the CLI port

The CLI gRPC server is disabled in the shipped configs: `ports.cli` is `0` in
`jmdn_default.yaml`, `jmdn_testnet.yaml` and `jmdn_exchange.yaml`. With `0` the
running node starts neither the CLI gRPC server nor the interactive shell, and
`-cmd` has nothing to connect to.

To use `-cmd`, set a port in the node's `jmdn.yaml` (read from `/etc/jmdn/` or
the working directory) and restart the node:

```yaml
ports:
  cli: 15053
binds:
  cli: "127.0.0.1"   # keep it on localhost
```

`-cmd` reads the same `jmdn.yaml` to find the port. If it runs with a different
config, pass the port explicitly:

```bash
./jmdn -cli 15053 -cmd listpeers
```

## Available Commands

### Commands Available via `-cmd` Flag

All commands listed below can be executed using the command execution mode:

#### Help
```bash
./jmdn -cmd help
```
Displays available commands and usage information.

### Peer Management

#### List Peers
```bash
./jmdn -cmd listpeers
# or
./jmdn -cmd list
```
Lists all managed peers with their status.

#### Add Peer
```bash
./jmdn -cmd addpeer <peer_multiaddr>
```
Adds a peer to the managed peer list.

Example:
```bash
./jmdn -cmd addpeer /ip4/192.168.1.1/tcp/15000/p2p/12D3KooW...
```

#### Remove Peer
```bash
./jmdn -cmd removepeer <peer_id>
```
Removes a peer from the managed peer list.

#### Clean Peers
```bash
./jmdn -cmd cleanpeers
```
Removes offline peers from the managed peer list (peers with 9+ failures).

### Node Information

#### Show Addresses
```bash
./jmdn -cmd addrs
```
Displays all node addresses including Yggdrasil and libp2p.

#### Show Statistics
```bash
./jmdn -cmd stats
```
Displays messaging statistics (sent, received, failed).

#### Show Database State
```bash
./jmdn -cmd dbstate
```
Displays the current state of main and accounts databases.

#### Version
```bash
./jmdn -cmd version
```
Prints the local binary version, then the version of the running node if it
can be reached.

### Messaging

#### Send Message (libp2p)
```bash
./jmdn -cmd sendmsg <target> <message>
```
Sends a message to a specific peer via libp2p.

Example:
```bash
./jmdn -cmd sendmsg /ip4/192.168.1.1/tcp/15000/p2p/12D3KooW... "Hello!"
```

#### Send Message (Yggdrasil)
```bash
./jmdn -cmd ygg <target> <message>
```
Sends a message via Yggdrasil network.

Example:
```bash
./jmdn -cmd ygg 200::xxxx:xxxx:xxxx "Hello via Ygg!"
```

#### Broadcast Message
```bash
./jmdn -cmd broadcast <message>
```
Broadcasts a message to all connected peers.

Example:
```bash
./jmdn -cmd broadcast "Hello everyone!"
```

### Blockchain Operations

#### CatchUp Sync
```bash
./jmdn -cmd catchup <peer_multiaddr>
```
Catches the node up to the chain tip from a peer using ThebeSync. The sync
range is detected from the local tip automatically. An optional trailing block
number is still accepted for compatibility with older scripts, but it is
ignored. Fails if pulling is disabled on this node (serve-only).

Example:
```bash
./jmdn -cmd catchup /ip4/<PEER_IP>/tcp/15000/p2p/12D3KooW...
```

#### Retired commands
`fastsync` (also `fastsyncv2` and `firstsync`), `accountsync`, `propagatedid`,
`rebuildindex`, `rebuildrange` and `txindexstatus` are still accepted but are
retired and do no work: most return an error saying so, and `txindexstatus`
only reports READY and the chain head. Use `catchup` to sync with a peer.

### DID Operations

#### Get DID
```bash
./jmdn -cmd getdid <did>
```
Retrieves a DID document from the network.

Example:
```bash
./jmdn -cmd getdid did:example:123
```

### Commands Available ONLY in Interactive Mode

These commands require direct access to node state and are **not exposed via gRPC**.
Interactive mode accepts most of the `-cmd` commands above too (`help`, `addrs`,
`ygg`, `addpeer`, `removepeer`, `listpeers`, `cleanpeers`, `stats`, `broadcast`,
`catchup`, `dbstate`, `version`, and the retired ones). Command names are
case-sensitive.

#### Mempool Statistics
```bash
mempoolStats
```
Shows mempool statistics including fee statistics and queue counts.

#### Seed Node Statistics
```bash
seednodeStats
```
Checks seed node connection, latency, and gets peer statistics.

#### List Aliases
```bash
listaliases
```
Lists all peer aliases from seed node for the current node.

#### Discover Neighbors
```bash
discoverneighbors
```
Discovers and adds neighbors from the seed node.

#### Account State Fingerprint
```bash
statefingerprint
```
Computes a deterministic digest over every account's balance, transaction
nonce, and sent-tx count (full scan), and prints it alongside the latest
block and applied anchor. Two nodes at the same latest block and anchor must
print the same fingerprint. Compare across nodes to confirm state agreement.

#### gETH Status
```bash
gethstatus
```
Shows gETH server status (chain ID, ports).

#### GRO Metrics
```bash
grometrics
```
Shows goroutine-manager (GRO) metrics.

#### Get DID (Interactive)
```bash
getDID <did>
```
Retrieves a DID document from the network. Interactive mode spells it `getDID`;
`-cmd` spells it `getdid`.

#### Send Message (Interactive)
```bash
msg <peer_multiaddr> <message>
```
Send message via libp2p in interactive mode.

`propagateDID` is retired: an account is created by its first incoming transfer.
There is no file-sending command in either mode.

### Stop Service

#### Stop Service
```bash
stopService
```
Stops the running service and exits the program (interactive mode only).

## Quick Command Reference

### Common Tasks

**Check node status:**
```bash
./jmdn -cmd stats        # Messaging statistics
./jmdn -cmd dbstate      # Database state
./jmdn -cmd addrs        # Node addresses
```

**Manage peers:**
```bash
./jmdn -cmd listpeers    # List all peers
./jmdn -cmd cleanpeers   # Remove offline peers
```

**Messaging:**
```bash
./jmdn -cmd broadcast "Hello network!"
./jmdn -cmd sendmsg <peer> "Direct message"
```

**Blockchain:**
```bash
./jmdn -cmd catchup <peer>               # Catch up to chain tip from a peer
./jmdn -cmd getdid <did>                 # Get DID document
```

## Notes

### Why Some Commands are Interactive-Only

Certain commands (`mempoolStats`, `seednodeStats`, `listaliases`, `discoverneighbors`, `statefingerprint`, `gethstatus`, `grometrics`, `msg`) are only available in interactive mode because they:

- Require direct access to node state
- Need real-time data collection
- Involve complex state management
- Should not be exposed via gRPC for security

### Accessing Interactive Mode

When `ports.cli` is set (see [Enabling the CLI port](#enabling-the-cli-port)), the
node runs the CLI gRPC server on that port, and the interactive shell reads from
the node's own terminal when it has one. For interactive mode:

1. Check service status:
   ```bash
   systemctl status jmdn
   ```

2. View service logs:
   ```bash
   journalctl -u jmdn -f
   ```

3. File logging is off by default (`logging.file.enabled: false`, empty
   `logging.file.path`), so the node logs to stdout and stderr, which systemd
   sends to the journal (step 2). To also write a log file, set for example:
   ```yaml
   logging:
     file:
       enabled: true
       path: "logs/jmdn.log"   # relative to the node's working directory
   ```
   then `tail -f` that file.

4. Restart service:
   ```bash
   systemctl restart jmdn
   ```

### Architecture

- **Service Mode**: Runs as systemd service; the CLI gRPC API listens on `ports.cli` (for example 15053) only when that is set above 0
- **Command Mode**: Execute via `./jmdn -cmd <command>` (connects to gRPC)
- **Interactive Mode**: Direct access to all commands (requires TTY or direct execution)

The gRPC interface provides the most commonly used commands for automation and remote access, while interactive mode offers full control for administration.

## Troubleshooting

### "Error connecting to gRPC server"

This means the service is not running or not accessible. Check:

```bash
systemctl status jmdn
systemctl start jmdn
```

Also check that `ports.cli` is set above 0 in the node's `jmdn.yaml`; it is `0`
in the shipped configs (see [Enabling the CLI port](#enabling-the-cli-port)).

### "Command not found"

Make sure you're using the `-cmd` flag:

```bash
./jmdn -cmd listpeers  # ✓ Correct
./jmdn listpeers       # ✗ Incorrect - starts service instead
```

### Commands don't exist in non-interactive mode

Some commands are only available when the service starts with the interactive CLI. The gRPC interface exposes a subset of commands for security and reliability reasons.

