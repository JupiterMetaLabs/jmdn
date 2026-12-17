# JMDT Blockchain Explorer API Documentation

This document provides comprehensive API documentation for the JMDT Blockchain Explorer, including all available endpoints with curl examples and detailed descriptions.

## Base URL
```
http://localhost:8090
```

The Explorer API is off by default (`ports.api: 0`). Enable it with `ports.api: 8090`
in `jmdn.yaml` or the `-api 8090` flag. It binds to `binds.api`, default `127.0.0.1`.

## Table of Contents
- [Authentication](#authentication)
- [Statistics Endpoints](#statistics-endpoints)
- [Address Endpoints](#address-endpoints)
- [Block Endpoints](#block-endpoints)
- [Transaction Endpoints](#transaction-endpoints)
- [DID Endpoints](#did-endpoints)
- [Streaming Endpoints](#streaming-endpoints)
- [Error Handling](#error-handling)
- [Response Formats](#response-formats)

---

## Authentication

Every route below requires a bearer token, except `GET /`, `GET /api/v1/node/version`
and `POST /api/auth/token`.

**1. Configure the secrets on the node.** Set both `security.explorer_api_key` and
`security.jwt_secret` in `jmdn.yaml` (or the `-explorer-api-key` and `-jwt-secret`
flags). If either is empty, the token endpoint refuses to issue tokens and answers
`503`.

**2. Exchange the API key for a JWT.**

**Endpoint:** `POST /api/auth/token`

```bash
curl -X POST "http://localhost:8090/api/auth/token" \
  -H "Content-Type: application/json" \
  -d '{"api_key": "<your explorer_api_key>"}'
```

**Response Example:**
```json
{
  "token": "<signed JWT>",
  "type": "Bearer",
  "expires_in": 3600,
  "expires_at": 1761048600
}
```

The token is valid for one hour. A wrong key returns `401`; a missing `api_key`
returns `400`.

**3. Send the token on every protected request.**

```bash
TOKEN=$(curl -s -X POST "http://localhost:8090/api/auth/token" \
  -H "Content-Type: application/json" \
  -d '{"api_key": "<your explorer_api_key>"}' | jq -r '.token')

curl "http://localhost:8090/api/stats/" -H "Authorization: Bearer $TOKEN"
```

The node also accepts the API key itself as the bearer value
(`Authorization: Bearer <explorer_api_key>`). A missing or invalid token returns
`403`; going over a per-client-IP rate limit returns `429` with a `Retry-After`
header. The per-service limit (`security.services.explorer_api.rate_limit` and
`burst`) has a compiled default of 20 and 40, but `jmdn_default.yaml` and
`jmdn_testnet.yaml` set both to `0` (off), so on nodes run from those files only
the global limit applies (`security.global_rate_limit` 50, `global_burst` 100).
`jmdn_exchange.yaml` sets the explorer limit to 50 and 100.

When the node's policy sets `security.services.explorer_api.tls: true` (as
`jmdn_default.yaml` and `jmdn_testnet.yaml` do), the API is served over HTTPS, so
use `https://` in the examples. With `auth_type: hybrid` (also set there), a
verified client certificate is accepted in place of a bearer token. Setting
`security.enabled: false` turns all of these checks off.

### Public endpoints

- `GET /`: liveness check. Returns `{"status": "ok", "service": "jmdn", "version": "..."}`.
- `GET /api/v1/node/version`: full build information (version, commit, branch, build time).

---

## Statistics Endpoints

### Get Network Statistics
Retrieves network statistics: latest block number and total blocks, transactions and accounts.

**Endpoint:** `GET /api/stats/`

**Description:** Returns the latest block number and total counts of blocks, transactions and accounts. `TotalDIDs` and `TotalAddresses` are the same value: every account has exactly one DID.

**Curl Example:**
```bash
curl -X GET "http://localhost:8090/api/stats/" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Accept: application/json"
```

**Response Example:**
```json
{
  "LatestBlockNumber": 1,
  "TotalBlocks": 2,
  "TotalDIDs": 2,
  "TotalTransactions": 1,
  "TotalAddresses": 2
}
```

### Get Latest Block Stats
Retrieves a short summary of the latest block.

**Endpoint:** `GET /api/stats/block/latest`

**Curl Example:**
```bash
curl -X GET "http://localhost:8090/api/stats/block/latest" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Accept: application/json"
```

**Response Example:**
```json
{
  "BlockNumber": 1,
  "BlockHash": "0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef",
  "StateRoot": "0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef",
  "Timestamp": 1761045000
}
```

---

## Address Endpoints

### Get Address Transactions
Retrieves all transactions associated with a specific address.

**Endpoint:** `GET /api/addresses/transactions/{address}`

**Description:** Returns paginated list of transactions for a specific address, including both incoming and outgoing transactions. An invalid address returns `400`; if the transaction index is unavailable the endpoint returns `503` (retry later) rather than an empty list.

**Path Parameters:**
- `address`: Ethereum address (hex format)

**Query Parameters:**
- `page` (optional): Page number (default: 1)
- `limit` (optional): Items per page (default: 20, max: 100)

**Curl Example:**
```bash
curl -X GET "http://localhost:8090/api/addresses/transactions/0x69EE9a32109EE1CC8c95b49Ad1D4dDAEBb46Db45?page=1&limit=20" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Accept: application/json"
```

**Response Example:**
```json
{
  "transactions": [
    {
      "block_number": 1,
      "hash": "0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef",
      "from": "0x69EE9a32109EE1CC8c95b49Ad1D4dDAEBb46Db45",
      "to": "0xCdf1eFFD70cecB41bA0b4c41eB13D263578a4cC2",
      "value": "0x0",
      "nonce": 0,
      "gas_limit": 21000,
      "gas_price": "0x4a817c800",
      "type": 0,
      "timestamp": 1761045000
    }
  ],
  "pagination": {
    "current_page": 1,
    "per_page": 20,
    "total_pages": 1,
    "total_items": 1,
    "has_next": false,
    "has_prev": false
  }
}
```

---

## Block Endpoints

### List All Blocks
Retrieves a paginated list of all blocks in the blockchain.

**Endpoint:** `GET /api/block/all`

**Description:** Returns all blocks with pagination support, ordered by block number (newest first).

**Query Parameters:**
- `page` (optional): Page number (default: 1)
- `limit` (optional): Items per page (default: 10, max: 100)

**Curl Example:**
```bash
curl -X GET "http://localhost:8090/api/block/all?page=1&limit=10" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Accept: application/json"
```

**Response Example:**
```json
{
  "data": [
    {
      "blocknumber": 1,
      "blockhash": "0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef",
      "transactions": [
        {
          "hash": "0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef",
          "from": "0x69ee9a32109ee1cc8c95b49ad1d4ddaebb46db45",
          "to": "0xcdf1effd70cecb41ba0b4c41eb13d263578a4cc2",
          "value": 0,
          "type": 0,
          "timestamp": 1761045000,
          "chain_id": 7000700,
          "nonce": 0,
          "gas_limit": 21000,
          "gas_price": 20000000000
        }
      ],
      "timestamp": 1761045000,
      "starkproof": "",
      "commitment": [1234567890, 2345678901, 3456789012],
      "proof_hash": "0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef",
      "status": "verified",
      "txnsroot": "0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef",
      "stateroot": "0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef",
      "logsbloom": "",
      "coinbaseaddr": "0x69ee9a32109ee1cc8c95b49ad1d4ddaebb46db45",
      "zkvmaddr": "0x69ee9a32109ee1cc8c95b49ad1d4ddaebb46db45",
      "prevhash": "0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef",
      "gaslimit": 30000000,
      "gasused": 21000
    }
  ],
  "pagination": {
    "current_page": 1,
    "per_page": 10,
    "total_pages": 1,
    "total_items": 1,
    "has_next": false,
    "has_prev": false
  }
}
```

### Get Block by Hash
Retrieves a specific block by its hash.

**Endpoint:** `GET /api/block/id/{hash}`

**Description:** Returns detailed information about a specific block identified by its hash.

**Path Parameters:**
- `hash`: Block hash (hex format)

**Curl Example:**
```bash
curl -X GET "http://localhost:8090/api/block/id/0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Accept: application/json"
```

### Get Block by Number
Retrieves a specific block by its block number.

**Endpoint:** `GET /api/block/number/{number}`

**Description:** Returns detailed information about a specific block identified by its block number.

**Path Parameters:**
- `number`: Block number (integer)

**Curl Example:**
```bash
curl -X GET "http://localhost:8090/api/block/number/1" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Accept: application/json"
```

### Get Latest Block
Retrieves the most recent block.

**Endpoint:** `GET /api/block/latest`

**Description:** Returns the latest block, in the same format as the other block endpoints. Use `GET /api/block/all` to page through recent blocks.

**Curl Example:**
```bash
curl -X GET "http://localhost:8090/api/block/latest" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Accept: application/json"
```

### Get Missing Blocks
Retrieves blocks that are missing from a given block number to the latest block.

**Endpoint:** `GET /api/block/missing/{number}`

**Description:** Returns all blocks from the specified block number to the latest block, useful for synchronization.

**Path Parameters:**
- `number`: Starting block number

**Curl Example:**
```bash
curl -X GET "http://localhost:8090/api/block/missing/1" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Accept: application/json"
```

### Get Block Health Check
Checks the health status of the block service.

**Endpoint:** `GET /api/block/health`

**Description:** Liveness check only. It currently always returns `200` with an empty `{}` body, even when the block database is unavailable, so it does not prove the database is reachable.

**Curl Example:**
```bash
curl -X GET "http://localhost:8090/api/block/health" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Accept: application/json"
```

---

## Transaction Endpoints

### List All Transactions
Retrieves a paginated list of all transactions in the blockchain.

**Endpoint:** `GET /api/transactions/all`

**Description:** Returns all transactions with pagination support, ordered by timestamp (newest first).

**Query Parameters:**
- `page` (optional): Page number (default: 1)
- `limit` (optional): Items per page (default: 10, max: 100)

**Curl Example:**
```bash
curl -X GET "http://localhost:8090/api/transactions/all?page=1&limit=10" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Accept: application/json"
```

**Response Example:**
```json
{
  "pagination": {
    "limit": 10,
    "page": 1,
    "total": 1,
    "totalPages": 1
  },
  "transactions": [
    {
      "hash": "0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef",
      "from": "0x69ee9a32109ee1cc8c95b49ad1d4ddaebb46db45",
      "to": "0xcdf1effd70cecb41ba0b4c41eb13d263578a4cc2",
      "value": 0,
      "type": 0,
      "timestamp": 1761045000,
      "chain_id": 7000700,
      "nonce": 0,
      "gas_limit": 21000,
      "gas_price": 20000000000,
      "v": 27,
      "r": "1234567890123456789012345678901234567890123456789012345678901234567890",
      "s": "9876543210987654321098765432109876543210987654321098765432109876543210"
    }
  ]
}
```

### Get Transaction by Hash
Retrieves detailed information about a specific transaction.

**Endpoint:** `GET /api/block/transactions/{hash}`

**Description:** Returns comprehensive details about a specific transaction including all transaction data and receipt information.

**Path Parameters:**
- `hash`: Transaction hash (hex format)

**Curl Example:**
```bash
curl -X GET "http://localhost:8090/api/block/transactions/0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Accept: application/json"
```

### List Recent Transactions by Block
Retrieves transactions block by block, starting from the latest block and going backwards.

**Endpoint:** `GET /api/transactions/blocks/all`

**Description:** Returns a page of transactions collected from the newest blocks first. The response also carries `latest_block_number`.

**Query Parameters:**
- `page` (optional): Page number (default: 1)
- `limit` (optional): Items per page (default: 20, max: 100)

**Curl Example:**
```bash
curl -X GET "http://localhost:8090/api/transactions/blocks/all?page=1&limit=20" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Accept: application/json"
```

### Get Transaction Status
Retrieves the lifecycle status of a transaction.

**Endpoint:** `GET /api/block/transactions/{hash}/status`

**Description:** Returns `status` (`QUEUED`, `PENDING`, `EXECUTING`, `SUCCESS`, `FAILED` or `UNKNOWN`), `found`, `source` (`chain`, `registry` or `none`) and, when known, `block_number`, `consensus`, `reason` and `updated_at`.

**Curl Example:**
```bash
curl -X GET "http://localhost:8090/api/block/transactions/0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef/status" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Accept: application/json"
```

### Get Transactions in Block
Retrieves all transactions within a specific block.

**Endpoint:** `GET /api/block/transactions/block/{number}`

**Description:** Returns all transactions contained within a specific block.

**Path Parameters:**
- `number`: Block number (integer)

**Curl Example:**
```bash
curl -X GET "http://localhost:8090/api/block/transactions/block/1" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Accept: application/json"
```

---

## DID Endpoints

### List All DIDs
Retrieves a paginated list of all Decentralized Identifiers (DIDs) in the network.

**Endpoint:** `GET /api/did/all/`

**Description:** Returns all DIDs with pagination support, including DID addresses and associated metadata.

**Query Parameters:**
- `page` (optional): Page number (default: 1)
- `limit` (optional): Items per page (default: 10, max: 100)

**Curl Example:**
```bash
curl -X GET "http://localhost:8090/api/did/all/?page=1&limit=10" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Accept: application/json"
```

### Get DID Details
Retrieves detailed information about specific DIDs.

**Endpoint:** `GET /api/did/details`

**Description:** Returns detailed information about one or more DIDs specified in query parameters.

**Query Parameters:**
- `dids` (required): DID to retrieve details for. Repeat the parameter for several DIDs (`?dids=...&dids=...`), up to 100 per request.

Returns a JSON array of account documents. A DID that does not exist returns `404`.

**Curl Example:**
```bash
curl -X GET "http://localhost:8090/api/did/details?dids=did:jmdt:metamask:0x69EE9a32109EE1CC8c95b49Ad1D4dDAEBb46Db45" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Accept: application/json"
```

### Get DID Details by Address
Retrieves DID information associated with a specific address.

**Endpoint:** `GET /api/did/details/pubaddr`

**Description:** Returns DID document information for a specific public address.

**Query Parameters:**
- `addr` (required): Public address to get DID details for

**Curl Example:**
```bash
curl -X GET "http://localhost:8090/api/did/details/pubaddr?addr=0x69EE9a32109EE1CC8c95b49Ad1D4dDAEBb46Db45" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Accept: application/json"
```

### DID Health Check
Checks the health status of the DID service.

**Endpoint:** `GET /api/did/health`

**Description:** Liveness check only. It currently always returns `200` with an empty `{}` body, even when the accounts database is unavailable, so it does not prove the database is reachable.

**Curl Example:**
```bash
curl -X GET "http://localhost:8090/api/did/health" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Accept: application/json"
```

---

## Streaming Endpoints

Both streams use Server-Sent Events (`text/event-stream`) over plain HTTP, not
WebSocket. Each event is named `message` and its data is a JSON object
`{"event": "<type>", "data": ...}`. Both need the `Authorization` header, so use a
client that can set headers (the browser `EventSource` API cannot).

### Stream Real-time Blocks
**Endpoint:** `GET /api/sockets/blocks`

**Description:** Streams `new_blocks` events as blocks are added. Transaction
`tx_status` events are sent on this stream too.

**Curl Example:**
```bash
curl -N "http://localhost:8090/api/sockets/blocks" \
  -H "Authorization: Bearer $TOKEN"
```

### Stream Transaction Status
**Endpoint:** `GET /api/block/transactions/stream/{hash}`

**Description:** Streams `tx_status` events for one transaction as it moves
through its lifecycle stages.

**Curl Example:**
```bash
curl -N "http://localhost:8090/api/block/transactions/stream/0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef" \
  -H "Authorization: Bearer $TOKEN"
```

---

## Error Handling

### Common Error Responses

**400 Bad Request:**
```json
{
  "error": "Invalid address format"
}
```

**404 Not Found:**
```json
{
  "error": "Address not found"
}
```

**500 Internal Server Error:**
```json
{
  "error": "Failed to fetch addresses"
}
```

### Error Codes
- `400`: Bad Request - Invalid parameters or malformed requests
- `401`: Unauthorized - Wrong API key on `POST /api/auth/token`
- `403`: Forbidden - Missing or invalid bearer token on a protected route
- `404`: Not Found - Resource not found
- `429`: Too Many Requests - Rate limit exceeded; see the `Retry-After` header
- `500`: Internal Server Error - Server-side errors
- `503`: Service Unavailable - Explorer auth secrets not configured, or the transaction index is temporarily unavailable

---

## Response Formats

### Pagination Format
All list endpoints return pagination metadata in the following format:
```json
{
  "pagination": {
    "current_page": 1,
    "per_page": 20,
    "total_pages": 5,
    "total_items": 100,
    "has_next": true,
    "has_prev": false
  }
}
```

### Address Format
Address objects contain the following fields:
```json
{
  "address": "0x...",
  "balance": "10000000000000000000",
  "nonce": 1234567890,
  "account_type": "user",
  "did_address": "did:jmdt:metamask:0x...",
  "created_at": 1761388726,
  "updated_at": 1761388726121679000
}
```

### Transaction Format
Transaction objects contain the following fields:
```json
{
  "hash": "0x...",
  "from": "0x...",
  "to": "0x...",
  "value": 0,
  "type": 0,
  "timestamp": 1761045000,
  "chain_id": 7000700,
  "nonce": 0,
  "gas_limit": 21000,
  "gas_price": 20000000000,
  "v": 27,
  "r": "...",
  "s": "..."
}
```

### Block Format
Block objects contain the following fields:
```json
{
  "blocknumber": 1,
  "blockhash": "0x...",
  "transactions": [...],
  "timestamp": 1761045000,
  "starkproof": "",
  "commitment": [...],
  "proof_hash": "0x...",
  "status": "verified",
  "txnsroot": "0x...",
  "stateroot": "0x...",
  "logsbloom": "",
  "coinbaseaddr": "0x...",
  "zkvmaddr": "0x...",
  "prevhash": "0x...",
  "gaslimit": 30000000,
  "gasused": 21000
}
```

---

## Usage Examples

### Complete API Testing Script
```bash
#!/bin/bash

BASE_URL="http://localhost:8090"
API_KEY="<your explorer_api_key>"

echo "Testing JMDT Blockchain Explorer API"
echo "=================================="

TOKEN=$(curl -s -X POST "$BASE_URL/api/auth/token" \
  -H "Content-Type: application/json" \
  -d "{\"api_key\": \"$API_KEY\"}" | jq -r '.token')
AUTH="Authorization: Bearer $TOKEN"

# Test statistics
echo "1. Testing statistics endpoint..."
curl -s -H "$AUTH" "$BASE_URL/api/stats/" | jq '.'

# Test blocks
echo -e "\n2. Testing blocks endpoint..."
curl -s -H "$AUTH" "$BASE_URL/api/block/all" | jq '.'

# Test transactions
echo -e "\n3. Testing transactions endpoint..."
curl -s -H "$AUTH" "$BASE_URL/api/transactions/all" | jq '.'

# Test address transactions
echo -e "\n4. Testing address transactions..."
ADDRESS=$(curl -s -H "$AUTH" "$BASE_URL/api/transactions/all" | jq -r '.transactions[0].from')
curl -s -H "$AUTH" "$BASE_URL/api/addresses/transactions/$ADDRESS" | jq '.'

echo -e "\nAPI testing completed!"
```

### Root URL
The node serves no web interface. `GET http://localhost:8090/` returns only a small
JSON liveness response (see [Public endpoints](#public-endpoints)).

---

## Notes

- All timestamps are in Unix epoch format (seconds since January 1, 1970)
- Addresses are in Ethereum format (0x followed by 40 hex characters)
- All hash values are in hex format
- Pagination is available on all list endpoints
- The API supports CORS for web applications
- Server-Sent Event streams are available for real-time updates
- All endpoints return JSON responses
- Error responses include descriptive error messages

