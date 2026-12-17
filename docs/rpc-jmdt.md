# JMDT JSON-RPC methods

jmdn serves these non-Ethereum methods on its JSON-RPC port (`-facade`, default `8545`) and its WebSocket port, next to the `eth_*`/`net_*`/`web3_*` methods. They go through the same per-IP rate limit (`eth_rpc`) and the same access log line as every other method. None of them needs an admin client.

| Method | What it answers |
|---|---|
| `jmdt_getBlockHashes` | The hashes of a range of up to 64 heights, read cheaply. See below. |
| `jmdt_getDID` | The account a DID names (`did:jmdt:…` or the legacy `did:jmdn:…`), or `null`. See below. |
| `jmdt_getCertifiedBlock` | A block with its committee certificate and the strict verification outcome. See [finality.md §2](finality.md#2-what-finalized-promises-phases-12). |
| `jmdt_getTransactionStatus` | Where a transaction is (mined, queued, processing, failed, unknown). A node without `tx_status.enabled` answers `-32601`. |

## `jmdt_getBlockHashes`

Returns the block hash of each height in an inclusive range, for comparing nodes' recent blocks (fork detection). The node reads only the height and hash of the blocks in the range, in one range scan of the `blocks` primary key. It does not read the ZK proof, the transactions or the L1 finality, and is not cached. `eth_getBlockByNumber` reads the proof, the transactions and the L1 finality for each block.

**Params:** `[from, to]`. Each is a hex quantity (`"0x1f"`), a JSON number (`31`) or a decimal string (`"31"`, at most 9223372036854775807, the largest storable height). Tags such as `"latest"` are not accepted: read the tip with `eth_blockNumber` first.

**Result:** an array of `{"number": "0x<hex>", "hash": "0x<64 hex digits>"}`, in ascending height order. A height the node has no block for (above its tip, or not stored) is left out, so a range with no blocks returns `[]`. `hash` is the value `eth_getBlockByNumber` returns as `hash` for the same block; `number` is encoded the same way as that method's `number`.

**Errors:** invalid params (`-32602`) for fewer than two params, a height that does not parse, `from` above `to`, or more than 64 heights (`to - from + 1 > 64`). A database failure is `-32000`.

Example (a node whose tip is `0x1f3`):

```sh
curl -s -X POST http://127.0.0.1:8545 -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"jmdt_getBlockHashes","params":["0x1f0","0x1ff"]}'
```

```json
{"jsonrpc":"2.0","result":[
  {"number":"0x1f0","hash":"0x3c1e…"},
  {"number":"0x1f1","hash":"0x9a07…"},
  {"number":"0x1f2","hash":"0x51d4…"},
  {"number":"0x1f3","hash":"0xe8b2…"}
],"id":1}
```

(Hashes shortened here; the node returns all 64 hex digits.) Heights `0x1f4`–`0x1ff` are above the tip and are left out.

## `jmdt_getDID`

Returns the account a DID names, for DID resolvers such as the Universal Resolver's `did:jmdt` driver. It lets a resolver use a public RPC node instead of the DID port (`ports.did`, 15052), which needs TLS and a token.

The node takes the address the DID ends in, reads that account with the same indexed read `eth_getBalance` makes, and answers only if the account's stored DID is the DID asked for (compared without case). That is one indexed Postgres read for each DID that ends in an address; it is not cached, so a DID with no account costs the same read. A DID that does not end in `0x` (or `0X`) and 40 hex digits returns `null` with no database read. It does not use `GetDID`'s query (`DB_OPs.GetAccountByDID`), which no index serves for the DID column and so scans the accounts table.

**Params:** `[did]`, a string that starts with `did:`, at most 256 bytes, printable ASCII with no spaces. Any DID method is accepted; the node only stores `did:jmdt:<issuer>:<address>` and, from the genesis seed, `did:jmdn:<address>`, so any other DID returns `null`. A DID whose address has an account with another DID (another issuer, or the legacy form) also returns `null`.

**Result:** `null` when no account has that DID, otherwise:

| Field | Value |
|---|---|
| `did` | The DID as the node stored it. The lookup ignores case, so this can differ in case from the DID asked for: a resolver should compare the method and issuer exactly and the address without case. |
| `address` | The account address, EIP-55 checksummed. |
| `accountType` | `did` or `publickey`. |
| `created` | When the account was created, RFC 3339 UTC to the second. Left out when not stored. |
| `updated` | When the account last changed, same format. Left out when not stored. |

The balance and nonce are not returned: read them with `eth_getBalance` and `eth_getTransactionCount`.

**Errors:** invalid params (`-32602`) for no param, a param that is not a string, or a string that does not start with `did:`, is longer than 256 bytes or has a space or a non-ASCII character. A database failure is `-32000`; it is never answered as `null`, so a resolver can tell "no such DID" from "the node could not look".

Example:

```sh
curl -s -X POST http://127.0.0.1:8545 -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"jmdt_getDID","params":["did:jmdt:metamask:0x930Bb547D78d08114732977e80763B2E145f0E39"]}'
```

```json
{"jsonrpc":"2.0","result":{"did":"did:jmdt:metamask:0x930Bb547D78d08114732977e80763B2E145f0E39","address":"0x930Bb547D78d08114732977e80763B2E145f0E39","accountType":"did","created":"2026-12-10T08:30:00Z","updated":"2026-12-16T09:00:05Z"},"id":1}
```

(The times are illustrative.)
