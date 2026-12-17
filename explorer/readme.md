# Explorer Module

## Overview

The Explorer module provides a comprehensive blockchain explorer for the JMDT decentralized network. It offers a RESTful API for viewing blocks, transactions, address history, DIDs and network statistics. It serves no web interface.

## Purpose

The Explorer module enables:
- RESTful API for programmatic access
- Real-time block and transaction-status streaming via Server-Sent Events
- Network statistics and monitoring
- Address and transaction history
- Block browsing and details

## Key Features

### 🔍 **Address Management**
- Transaction history for specific addresses
- Account (DID) details by address

### 📊 **Transaction Explorer**
- Browse all transactions with pagination
- Transaction details including hash, from/to addresses, value, and block information
- Filter by address to see transactions for specific accounts
- Transaction lifecycle status, polled or streamed

### 🧱 **Block Explorer**
- List all blocks with pagination
- Block details including hash, timestamp, and transaction count
- Latest block, with real-time updates
- Missing block detection for network synchronization

### 📈 **Network Statistics**
- Total blocks count
- Total transactions count
- Total addresses (accounts) count
- Latest block number

## Key Components

### 1. API Server
**File:** `api.go`

Main HTTP server with Gin framework:
- RESTful API endpoints
- JWT bearer-token authentication (`POST /api/auth/token`)
- CORS support
- Health check endpoints
- Server-Sent Events streaming

### 2. Block Operations
**File:** `BlockOps.go`

Block-related API handlers:
- Get block by number
- Get block by hash
- List all blocks
- Get latest block
- Get missing blocks

### 3. Address Operations
**File:** `addressOps.go`

Address API handler:
- Get address transactions

### 4. DID Operations
**File:** `DIDOps.go`

DID-related functionality:
- List all DIDs
- Get DID details
- DID statistics

### 5. Streaming
**File:** `StreamTxns.go`

Real-time data streaming over Server-Sent Events:
- Block updates
- Transaction status updates

### 6. Health Check
**File:** `health.go`

Health check endpoints:
- `/api/block/health` and `/api/did/health` (require a token). These are liveness checks only: today they always return `200` with an empty `{}` body, even when the database handle is missing, so do not use them as a database readiness probe.

The unauthenticated liveness check is `GET /`, served from `api.go`.

### 7. Utilities
**File:** `utils.go`

Utility functions:
- Block polling
- Data conversion
- Error handling

## API Endpoints

The full endpoint reference, with request and response examples, is in
[API_DOCUMENTATION.md](./API_DOCUMENTATION.md).

## Usage

### Starting the Explorer

```bash
# Start the node with the explorer API on port 8085
./jmdn -api 8085
```

The API binds to `binds.api`, default `127.0.0.1`.

### API Access

All API endpoints are available at:
```
http://localhost:8085/api/
```

### Authentication

Every route except `GET /`, `GET /api/v1/node/version` and `POST /api/auth/token`
needs a bearer token. Set `security.explorer_api_key` and `security.jwt_secret` on
the node, then exchange the key for a one-hour JWT:

```bash
TOKEN=$(curl -s -X POST "http://localhost:8085/api/auth/token" \
  -H "Content-Type: application/json" \
  -d '{"api_key": "<your explorer_api_key>"}' | jq -r '.token')
```

Send it as `Authorization: Bearer $TOKEN`. If the node's policy sets
`security.services.explorer_api.tls: true` (as `jmdn_default.yaml` does), use
`https://`. See [API_DOCUMENTATION.md](./API_DOCUMENTATION.md#authentication) for details.

### Example API Calls

**Get address transactions:**
```bash
curl -H "Authorization: Bearer $TOKEN" \
  "http://localhost:8085/api/addresses/transactions/0x1234567890abcdef1234567890abcdef12345678?page=1&limit=20"
```

**Get network statistics:**
```bash
curl -H "Authorization: Bearer $TOKEN" "http://localhost:8085/api/stats/"
```

**Get latest block:**
```bash
curl -H "Authorization: Bearer $TOKEN" "http://localhost:8085/api/block/latest"
```

## Integration Points

### Database (DB_OPs)
- Queries blocks, transactions, and accounts
- Retrieves network statistics
- Accesses database state

### Block Module
- Uses block data structures
- Accesses block operations

### DID Module
- Displays DID information
- Lists all DIDs

### Messaging Module
- Receives block updates
- Handles real-time streaming

## Configuration

The explorer is enabled by giving it a port, either with `ports.api` in
`jmdn.yaml` or the `-api` flag (there is no separate `-explorer` flag). `0`, the
default, disables it:

```bash
./jmdn -api 8085  # Enable explorer on port 8085
```

## Error Handling

The module includes comprehensive error handling:
- Invalid address format errors
- Block not found errors
- Database connection errors
- Pagination errors

## Logging

Explorer operations are logged to:
- `logs/explorer.log`: Explorer operations
- Loki (if enabled): Centralized logging

## Security

- CORS support for cross-origin requests
- Input validation for all parameters
- Address format validation
- Error message sanitization

## Performance

- Pagination for large datasets
- Connection pooling
- Efficient database queries
- Real-time updates via Server-Sent Events

## Testing

Test files:
- `stats_cache_test.go`: stats count cache tests

## Future Enhancements

- Enhanced search functionality
- Advanced filtering options
- Export capabilities
- Performance optimizations
- Mobile-responsive improvements
