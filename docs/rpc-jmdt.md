# JMDT JSON-RPC methods

jmdn serves these non-Ethereum methods on its JSON-RPC port (`-facade`, default `8545`) and its WebSocket port, next to the `eth_*`/`net_*`/`web3_*` methods. They go through the same per-IP rate limit (`eth_rpc`) and the same access log line as every other method. None of them needs an admin client.

| Method | What it answers |
|---|---|
| `jmdt_getBlockHashes` | The hashes of a range of up to 64 heights, read cheaply. See below. |
| `jmdt_getCertifiedBlock` | A block with its committee certificate and the strict verification outcome. See [finality.md §2](finality.md#2-what-finalized-promises-phases-12). |
| `jmdt_getTransactionStatus` | Where a transaction is (mined, queued, processing, failed, unknown). A node without `tx_status.enabled` answers `-32601`. |

## `jmdt_getBlockHashes`

Returns the block hash of each height in an inclusive range, for comparing nodes' recent blocks (fork detection). The node reads only the height and hash of the blocks in the range, in one range scan of the `blocks` primary key. It does not read the ZK proof, the transactions or the L1 finality, and does not use the Redis cache. `eth_getBlockByNumber` reads all of them for each block.

**Params:** `[from, to]`. Each is a hex quantity (`"0x1f"`), a JSON number (`31`) or a decimal string (`"31"`). Tags such as `"latest"` are not accepted: read the tip with `eth_blockNumber` first.

**Result:** an array of `{"number": "0x<hex>", "hash": "0x<64 hex digits>"}`, in ascending height order. A height the node has no block for (above its tip, or not stored) is left out, so a range with no blocks returns `[]`. `hash` is the value `eth_getBlockByNumber` returns as `hash` for the same block, read from the database (`eth_getBlockByNumber` may serve a Redis-cached copy for up to an hour); `number` is encoded the same way as that method's `number`.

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
