package rpc

import (
	"context"
	"encoding/hex"

	"gossipnode/DB_OPs"
	"gossipnode/config/settings"

	log "gossipnode/logging"

	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/JupiterMetaLabs/ion"

	"encoding/json"

	"gossipnode/config"
	"gossipnode/gETH/Facade/Service"
	"gossipnode/gETH/Facade/Service/Types"
	"gossipnode/txstatus"

	"github.com/ethereum/go-ethereum/common"
)

type Handlers struct{ service Service.Service }

func NewHandlers(service Service.Service) *Handlers { return &Handlers{service: service} }

// RPC LOGGING (2026-11-30 incident review, D8). Every call used to log its
// full request and response JSON at INFO, plus a "returned to the client"
// line from the service layer: about 70% of the sequencer's log lines and
// ~7.4 GB/day of journal, whole blocks included. Now:
//   - INFO: one compact access line per call (logRPCAccess);
//   - DEBUG: the full request and response, marshalled only when debug is on.

// debugEnabled reports whether the RPC logger is at debug level, so the full
// request/response JSON is not marshalled for nothing.
func debugEnabled() bool {
	l := logger()
	return l != nil && l.GetLevel() == "debug"
}

// logRPCResponse logs the full response at DEBUG. It marshals resp so its
// *json.RawMessage Result field prints its contents; fmt.Sprintf("%+v", resp)
// printed Result's pointer address instead (D-8).
func logRPCResponse(ctx context.Context, method string, resp Response) {
	if !debugEnabled() {
		return
	}
	respJSON, _ := json.Marshal(resp)
	logger().Debug(ctx, "RPC Response", ion.String("method", method), ion.String("response", string(respJSON)))
}

// maxLoggedMethodLen bounds the client-supplied method name in the access line.
const maxLoggedMethodLen = 64

// logRPCAccess writes the one INFO line per call: method, caller, duration,
// and the JSON-RPC error code (0 = success).
func logRPCAccess(ctx context.Context, method string, resp Response, took time.Duration) {
	l := logger()
	if l == nil {
		return
	}
	if len(method) > maxLoggedMethodLen {
		method = method[:maxLoggedMethodLen]
	}
	code := 0
	if resp.Error != nil {
		code = resp.Error.Code
	}
	l.Info(ctx, "rpc",
		ion.String("method", method),
		ion.String("client", clientIPFrom(ctx)),
		ion.Int64("dur_ms", took.Milliseconds()),
		ion.Int("code", code))
}

// accessLog is the access-line writer; a seam for tests.
var accessLog = logRPCAccess

// Handle serves one JSON-RPC request, writes its access line and records its
// request metrics.
func (handler *Handlers) Handle(ctx context.Context, req Request) (Response, error) {
	start := time.Now()
	// A handler panic is counted as the -32603 internal error the HTTP
	// server answers for it (saferun.RecoverInto), then re-raised, so every
	// caller sees the panic exactly as before. The access line is not
	// written for it, as before.
	defer func() {
		if r := recover(); r != nil {
			observeRPC(req.Method, RespErr(req.ID, -32603, "Internal error"), time.Since(start))
			panic(r)
		}
	}()
	resp, err := handler.handle(ctx, req)
	took := time.Since(start)
	accessLog(ctx, req.Method, resp, took)
	observeRPC(req.Method, resp, took)
	return resp, err
}

func (handler *Handlers) handle(ctx context.Context, req Request) (Response, error) {
	if debugEnabled() {
		reqJSON, _ := json.Marshal(req)
		logger().Debug(ctx, "RPC Request", ion.String("request", string(reqJSON)))
	}

	switch req.Method {
	case "web3_clientVersion":
		v, err := handler.service.ClientVersion(ctx)
		resp, _ := finish(req, v, err)
		logRPCResponse(ctx, req.Method, resp)
		return resp, err
	case "solc_compile":
		// Runs a solc process per call: off unless enabled, admin-only when on.
		if err := adminMethodAllowed(ctx, req.Method, func(f settings.FeatureSettings) bool { return f.EnableSolcCompile }); err != nil {
			return RespErr(req.ID, errMethodNotAvailable, err.Error()), nil
		}
		// Expected params[0]: { "source": "...", "optimize": true, "runs": 200 }
		if len(req.Params) == 0 {
			resp, _ := invalidParams(req, "missing params")
			return resp, nil
		}
		var compileReq struct {
			Source   string `json:"source"`
			Optimize bool   `json:"optimize"`
			Runs     uint32 `json:"runs"`
		}
		// Marshal the any type back to JSON and then unmarshal into our struct
		paramJSON, _ := json.Marshal(req.Params[0])
		if err := json.Unmarshal(paramJSON, &compileReq); err != nil {
			resp, _ := invalidParams(req, "invalid params: "+err.Error())
			return resp, nil
		}
		if compileReq.Runs == 0 {
			compileReq.Runs = 200
		}
		result, err := handler.service.CompileSolidity(ctx, compileReq.Source, compileReq.Optimize, compileReq.Runs)
		resp, _ := finish(req, result, err)
		logRPCResponse(ctx, req.Method, resp)
		return resp, err
	case "net_version":
		id, err := handler.service.ChainID(ctx)
		resp, _ := finish(req, id.String(), err)
		logRPCResponse(ctx, req.Method, resp)
		return resp, err
	case "eth_accounts", "eth_requestAccounts":
		accounts, err := handler.service.Accounts(ctx)
		resp, _ := finish(req, accounts, err)
		logRPCResponse(ctx, req.Method, resp)
		return resp, err
	case "eth_chainId":
		id, err := handler.service.ChainID(ctx)
		if err != nil {
			resp, _ := finish(req, nil, err)
			logRPCResponse(ctx, req.Method, resp)
			return resp, err
		}
		resp, _ := finish(req, "0x"+id.Text(16), nil)
		logRPCResponse(ctx, req.Method, resp)
		return resp, nil

	case "eth_blockNumber":
		n, err := handler.service.BlockNumber(ctx)
		resp, _ := finish(req, "0x"+n.Text(16), err)
		logRPCResponse(ctx, req.Method, resp)
		return resp, err

	case "eth_getTransactionCount":
		if len(req.Params) < 2 {
			resp, _ := invalidParams(req, "missing address and block tag")
			// logRPCResponse(ctx, req.Method, resp)
			return resp, nil
		}
		addr, _ := req.Params[0].(string)
		block, perr := blockParamString(req.Params[1])
		if perr != nil {
			resp, _ := invalidParams(req, perr.Error())
			return resp, nil
		}
		// Past heights are answered from history, so the finality tags mean
		// what they promise: the finalized height, as in eth_getBalance.
		switch strings.ToLower(strings.TrimSpace(block)) {
		case "safe", "finalized":
			fin, ferr := handler.service.FinalizedBlockNumber(ctx)
			if ferr != nil {
				resp, _ := finish(req, nil, ferr)
				return resp, ferr
			}
			block = "0x" + fin.Text(16)
		}
		count, err := handler.service.GetTransactionCount(ctx, addr, block)
		if err != nil {
			resp, _ := finish(req, nil, err)
			// logRPCResponse(ctx, req.Method, resp)
			return resp, err
		}
		resp, _ := finish(req, "0x"+count.Text(16), nil)
		logger().Debug(ctx, "Called RPC Call", ion.String("method", "eth_getTransactionCount"))
		// logRPCResponse(ctx, req.Method, resp)
		return resp, nil

	case "eth_getBlockByNumber":
		// params: [blockTag, fullTx(bool), wantL1Commit(bool, optional)]
		// wantL1Commit=true with tag="latest" → returns the latest block that has
		// L1 commit data (L1TxHash != ""), not the absolute chain tip.
		if len(req.Params) < 1 {
			resp, _ := invalidParams(req, "missing block tag")
			logRPCResponse(ctx, req.Method, resp)
			return resp, nil
		}
		logger().Debug(ctx, "Request parameters", ion.String("method", "eth_getBlockByNumber"))
		tag, _ := req.Params[0].(string)
		full := false

		if len(req.Params) > 1 {
			switch v := req.Params[1].(type) {
			case bool:
				full = v
			case string:
				full = strings.EqualFold(v, "true")
			}
		}

		wantL1Commit := false
		if len(req.Params) > 2 {
			switch v := req.Params[2].(type) {
			case bool:
				wantL1Commit = v
			case string:
				wantL1Commit = strings.EqualFold(v, "true")
			}
		}

		var b *Types.Block
		if wantL1Commit && strings.EqualFold(strings.TrimSpace(tag), "latest") {
			var l1Err error
			b, l1Err = handler.service.LatestL1CommitBlock(ctx)
			if l1Err != nil {
				resp, _ := finish(req, nil, l1Err)
				logRPCResponse(ctx, req.Method, resp)
				return resp, l1Err
			}
			if b == nil {
				resp, _ := finish(req, nil, nil) // no committed block found
				logger().Debug(ctx, "RPC Response", ion.String("method", req.Method), ion.String("response", "null (no L1-committed block found)"))
				return resp, nil
			}
		} else {
			num, err := parseBlockTag(ctx, handler.service, tag)
			if err != nil {
				resp, _ := finish(req, nil, err)
				logRPCResponse(ctx, req.Method, resp)
				return resp, err
			}
			var blockErr error
			b, blockErr = handler.service.BlockByNumber(ctx, num, full)
			if blockErr != nil {
				resp, _ := finish(req, nil, blockErr)
				logRPCResponse(ctx, req.Method, resp)
				return resp, blockErr
			}
		}
		resp, _ := finish(req, marshalBlock(b, full, handler.service.GetChainIDValue()), nil)
		logRPCResponse(ctx, req.Method, resp)
		return resp, nil

	case "eth_getBlockByHash":
		// params: [blockHash, fullTx(bool)]
		if len(req.Params) < 1 {
			resp, _ := invalidParams(req, "missing block hash")
			logRPCResponse(ctx, req.Method, resp)
			return resp, nil
		}
		hash, _ := req.Params[0].(string)
		full := false
		if len(req.Params) > 1 {
			switch v := req.Params[1].(type) {
			case bool:
				full = v
			case string:
				full = strings.EqualFold(v, "true")
			}
		}
		b, blockErr := handler.service.BlockByHash(ctx, hash, full)
		if blockErr != nil || b == nil {
			// Unknown/unmined hash → JSON-RPC result: null (per spec), not an error.
			// Returning an error here makes MetaMask abort tx finalization and leave
			// the tx perpetually "pending".
			resp, _ := finish(req, nil, nil)
			logger().Debug(ctx, "RPC Response", ion.String("method", req.Method), ion.String("response", "null (block not found)"))
			return resp, nil
		}
		resp, _ := finish(req, marshalBlock(b, full, handler.service.GetChainIDValue()), nil)
		logRPCResponse(ctx, req.Method, resp)
		return resp, nil

	case "eth_getBalance":
		if len(req.Params) < 2 {
			resp, _ := invalidParams(req, "need address and block tag")
			logRPCResponse(ctx, req.Method, resp)
			return resp, nil
		}
		addr, _ := req.Params[0].(string)
		// An EIP-1898 {"blockNumber"} object is the block it names; it used to
		// become "" and answer with the latest balance.
		blockTag, perr := blockParamString(req.Params[1])
		if perr != nil {
			resp, _ := invalidParams(req, perr.Error())
			return resp, nil
		}
		num, err := parseBlockTag(ctx, handler.service, blockTag)
		if err != nil {
			resp, _ := finish(req, nil, err)
			logRPCResponse(ctx, req.Method, resp)
			return resp, err
		}
		bal, err := handler.service.Balance(ctx, addr, num, "jmdt:metamask")
		if err != nil {
			resp, _ := finish(req, nil, err)
			logRPCResponse(ctx, req.Method, resp)
			return resp, err
		}
		resp, _ := finish(req, "0x"+bal.Text(16), nil)
		logRPCResponse(ctx, req.Method, resp)
		return resp, nil
	case "eth_call":
		if len(req.Params) < 1 {
			resp, _ := invalidParams(req, "missing call object")
			logRPCResponse(ctx, req.Method, resp)
			return resp, nil
		}
		msg, err := toCallMsg(req.Params[0])
		if err != nil {
			resp, _ := finish(req, nil, err)
			logRPCResponse(ctx, req.Method, resp)
			return resp, err
		}
		var num *big.Int
		if len(req.Params) > 1 {
			if ferr := refuseFinalityTag(req.Method, mustString(req.Params[1])); ferr != nil {
				resp, _ := invalidParams(req, ferr.Error())
				return resp, nil
			}
			num, err = parseBlockTag(ctx, handler.service, mustString(req.Params[1]))
			if err != nil {
				resp, _ := finish(req, nil, err)
				logRPCResponse(ctx, req.Method, resp)
				return resp, err
			}
		}
		out, err := handler.service.Call(ctx, msg, num)
		if err != nil {
			resp, _ := finish(req, nil, err)
			logRPCResponse(ctx, req.Method, resp)
			return resp, err
		}
		resp, _ := finish(req, "0x"+hex.EncodeToString(out), nil)
		logRPCResponse(ctx, req.Method, resp)
		return resp, nil

	case "eth_estimateGas":
		if len(req.Params) < 1 {
			resp, _ := invalidParams(req, "missing tx object")
			logRPCResponse(ctx, req.Method, resp)
			return resp, nil
		}
		msg, err := toCallMsg(req.Params[0])
		if err != nil {
			resp, _ := finish(req, nil, err)
			logRPCResponse(ctx, req.Method, resp)
			return resp, err
		}
		g, err := handler.service.EstimateGas(ctx, msg)
		if err != nil {
			resp, _ := finish(req, nil, err)
			logRPCResponse(ctx, req.Method, resp)
			return resp, err
		}
		resp, _ := finish(req, "0x"+big.NewInt(int64(g)).Text(16), nil)
		logRPCResponse(ctx, req.Method, resp)
		return resp, nil

	case "eth_sendRawTransaction":
		if len(req.Params) < 1 {
			resp, _ := invalidParams(req, "missing raw tx")
			logRPCResponse(ctx, req.Method, resp)
			return resp, nil
		}
		raw, _ := req.Params[0].(string)
		// Debugging
		logger().Debug(ctx, "eth_sendRawTransaction received", ion.String("raw_tx_length", fmt.Sprintf("%d", len(raw))))
		txh, err := handler.service.SendRawTx(ctx, raw)
		resp, _ := finish(req, txh, err)
		logRPCResponse(ctx, req.Method, resp)
		return resp, err

	// Non-standard but widely used by explorers / wallets.
	// params: [address, page (optional, default 1), limit (optional, default 20)]
	case "eth_getTransactionsByAddress":
		if len(req.Params) < 1 {
			resp, _ := invalidParams(req, "missing address")
			return resp, nil
		}
		addr := mustString(req.Params[0])
		if addr == "" || !common.IsHexAddress(addr) {
			resp, _ := invalidParams(req, "address must be a valid hex address")
			return resp, nil
		}
		// The ThebeDB SQL projection stores checksummed addresses
		// (common.Address.Hex()); DB_OPs.*ByAddress normalise for us.
		address := common.HexToAddress(addr)

		page := 1
		if len(req.Params) > 1 {
			switch v := req.Params[1].(type) {
			case float64:
				page = int(v)
			case string:
				fmt.Sscanf(v, "%d", &page)
			}
		}
		if page < 1 {
			page = 1
		}
		// JSON numbers arrive as float64 — int(v) on an out-of-range float is
		// implementation-specific (could land anywhere), so clamp explicitly
		// rather than trusting the post-conversion value alone.
		//
		// maxPage was 1_000_000, which clamped the VALUE without bounding the
		// COST: pagination is offset-based, so page 1,000,000 at the default 20
		// per page asks the SQL projection to skip 20 million rows before
		// returning any — the classic deep-pagination DoS, and an
		// unauthenticated caller could ask for it. 10_000 pages is already far
		// past any UI's reach while keeping the worst-case offset bounded.
		// A caller that genuinely needs to walk that far should page by block
		// range instead; a keyset/cursor API is the real fix and is not this
		// change.
		const maxPage = 10_000
		if page > maxPage {
			resp, _ := invalidParams(req, fmt.Sprintf("page must be at most %d; narrow the query by block range instead of paging deeper", maxPage))
			return resp, nil
		}

		limit := 20
		if len(req.Params) > 2 {
			switch v := req.Params[2].(type) {
			case float64:
				limit = int(v)
			case string:
				fmt.Sscanf(v, "%d", &limit)
			}
		}
		if limit < 1 || limit > 100 {
			limit = 20
		}

		offset := (page - 1) * limit

		// Look up total first and short-circuit out-of-range pages before
		// paying for an OFFSET skip-scan — a cheap request for page 1e6
		// shouldn't force an expensive scan just to come back empty.
		//
		// NOTE: this count and the paginated query below are two separate
		// reads, not one transaction, so `total` can be very slightly stale
		// relative to the rows returned if a block lands in between.
		// Intentional — harmless for a UI paginator, not worth a transaction.
		total, totalErr := DB_OPs.CountTransactionsByAddress(ctx, address)
		if totalErr != nil {
			resp, _ := finish(req, nil, fmt.Errorf("transaction index unavailable: %w", totalErr))
			logRPCResponse(ctx, req.Method, resp)
			return resp, nil
		}
		if offset < 0 || offset >= total {
			resp, _ := finish(req, map[string]any{
				"transactions": []any{},
				"pagination": map[string]any{
					"current_page": page,
					"per_page":     limit,
					"total_pages":  totalPagesOfInt(total, limit),
					"total_items":  total,
					"has_next":     false,
					"has_prev":     page > 1,
				},
			}, nil)
			logRPCResponse(ctx, req.Method, resp)
			return resp, nil
		}

		refs, idxErr := DB_OPs.TransactionRefsByAddress(ctx, address, offset, limit)
		if idxErr != nil {
			resp, _ := finish(req, nil, fmt.Errorf("transaction index unavailable: %w", idxErr))
			logRPCResponse(ctx, req.Method, resp)
			return resp, nil
		}

		// Hydrate each ref by hash in parallel (bounded) — each
		// fetch is an independent point lookup, page size is capped at 100.
		const hydrationConcurrency = 10
		txs := make([]any, len(refs))
		sem := make(chan struct{}, hydrationConcurrency)
		var wg sync.WaitGroup
		for i, ref := range refs {
			wg.Add(1)
			sem <- struct{}{}
			go func(i int, ref DB_OPs.TxRef) {
				defer wg.Done()
				defer func() { <-sem }()

				tx, fetchErr := handler.service.TxByHash(ctx, ref.TxHash)
				if fetchErr != nil || tx == nil {
					// Return a skeleton so the caller can see block/hash even if hydration fails.
					txs[i] = map[string]any{
						"blockNumber": "0x" + new(big.Int).SetUint64(ref.BlockNumber).Text(16),
						"hash":        ref.TxHash,
					}
					return
				}
				m := marshalTx(tx, handler.service.GetChainIDValue())
				m["blockNumber"] = "0x" + new(big.Int).SetUint64(ref.BlockNumber).Text(16)
				txs[i] = m
			}(i, ref)
		}
		wg.Wait()

		resp, _ := finish(req, map[string]any{
			"transactions": txs,
			"pagination": map[string]any{
				"current_page": page,
				"per_page":     limit,
				"total_pages":  totalPagesOfInt(total, limit),
				"total_items":  total,
				"has_next":     offset+limit < total,
				"has_prev":     page > 1,
			},
		}, nil)
		logRPCResponse(ctx, req.Method, resp)
		return resp, nil

	case "eth_getTransactionByHash":
		if len(req.Params) < 1 {
			resp, _ := invalidParams(req, "missing tx hash")
			logRPCResponse(ctx, req.Method, resp)
			return resp, nil
		}
		tx, err := handler.service.TxByHash(ctx, mustString(req.Params[0]))
		if err != nil {
			resp, _ := finish(req, nil, err)
			logRPCResponse(ctx, req.Method, resp)
			return resp, err
		}
		if tx == nil {
			// Unknown hash. eth_getTransactionByHash is specified to return
			// null, not an error — an error makes wallets and libraries treat
			// the call as a transport failure and retry, instead of concluding
			// the transaction is not known. marshalTx would dereference tx, so
			// this must short-circuit before it.
			resp, _ := finish(req, nil, nil)
			logRPCResponse(ctx, req.Method, resp)
			return resp, nil
		}
		resp, _ := finish(req, marshalTx(tx, handler.service.GetChainIDValue()), nil)
		logRPCResponse(ctx, req.Method, resp)
		return resp, nil

	case "jmdt_getTransactionStatus":
		// Non-standard method, deliberately. Rich pending state cannot go on
		// eth_getTransactionByHash (which has a fixed response shape) and MUST
		// NOT go on eth_getTransactionReceipt (where a non-null receipt is read
		// as proof of mining). jmdn already has non-standard precedent with
		// eth_getTransactionsByAddress, so this fits the existing surface.
		if len(req.Params) < 1 {
			resp, _ := invalidParams(req, "missing tx hash")
			logRPCResponse(ctx, req.Method, resp)
			return resp, nil
		}
		hash := mustString(req.Params[0])
		if hash == "" {
			resp, _ := invalidParams(req, "tx hash must be a string")
			return resp, nil
		}

		status, err := handler.service.TxStatus(ctx, hash)
		if errors.Is(err, txstatus.ErrDisabled) {
			// -32601 (method not found) rather than a server error: from the
			// caller's point of view this node does not offer the method.
			resp := RespErr(req.ID, -32601, "jmdt_getTransactionStatus is not enabled on this node")
			logRPCResponse(ctx, req.Method, resp)
			return resp, nil
		}
		if err != nil {
			resp, _ := finish(req, nil, err)
			logRPCResponse(ctx, req.Method, resp)
			return resp, nil
		}

		resp, _ := finish(req, marshalTxStatus(status), nil)
		logRPCResponse(ctx, req.Method, resp)
		return resp, nil

	case "eth_getTransactionReceipt":
		if len(req.Params) < 1 {
			resp, _ := invalidParams(req, "missing tx hash")
			logRPCResponse(ctx, req.Method, resp)
			return resp, nil
		}
		rcpt, err := handler.service.ReceiptByHash(ctx, mustString(req.Params[0]))
		resp, _ := finish(req, rcpt, err)
		logRPCResponse(ctx, req.Method, resp)
		return resp, err

	case "eth_getLogs":
		if len(req.Params) < 1 {
			resp, _ := invalidParams(req, "missing filter")
			logRPCResponse(ctx, req.Method, resp)
			return resp, nil
		}
		q, err := toFilterQuery(req.Params[0])
		if err != nil {
			resp, _ := finish(req, nil, err)
			logRPCResponse(ctx, req.Method, resp)
			return resp, err
		}
		// Resolve block tags ("latest", "earliest", "pending") and the EIP-234
		// blockHash form to concrete numbers; toFilterQuery leaves them nil.
		if err := resolveFilterRange(ctx, handler.service, req.Params[0], q); err != nil {
			resp, _ := finish(req, nil, err)
			logRPCResponse(ctx, req.Method, resp)
			return resp, err
		}
		logs, err := handler.service.GetLogs(ctx, *q)
		if err != nil {
			resp, _ := finish(req, nil, err)
			logRPCResponse(ctx, req.Method, resp)
			return resp, err
		}
		resp, _ := finish(req, marshalLogs(logs), nil)
		logRPCResponse(ctx, req.Method, resp)
		return resp, nil

	case "eth_getCode":
		if len(req.Params) < 1 {
			resp, _ := invalidParams(req, "missing address")
			logRPCResponse(ctx, req.Method, resp)
			return resp, nil
		}
		addr, _ := req.Params[0].(string)
		// The block tag is optional: some clients call eth_getCode(address) with
		// no second param. parseBlockTag maps "" to "latest" (ported from main #132).
		blockTag := ""
		if len(req.Params) >= 2 {
			// Same parameter shapes as eth_getTransactionCount: a non-string
			// value used to become "" (latest) and skip the head-only check
			// below (pushproof PP-e6eb5e).
			b, perr := blockParamString(req.Params[1])
			if perr != nil {
				resp, _ := invalidParams(req, perr.Error())
				return resp, nil
			}
			blockTag = b
		}
		if ferr := refuseFinalityTag(req.Method, blockTag); ferr != nil {
			resp, _ := invalidParams(req, ferr.Error())
			return resp, nil
		}
		if bad, herr := requireHeadBlock(ctx, handler.service, blockTag); herr != nil {
			if bad {
				resp, _ := invalidParams(req, herr.Error())
				return resp, nil
			}
			resp, _ := finish(req, nil, herr)
			return resp, herr
		}
		num, err := parseBlockTag(ctx, handler.service, blockTag)
		if err != nil {
			resp, _ := finish(req, nil, err)
			logRPCResponse(ctx, req.Method, resp)
			return resp, err
		}
		code, err := handler.service.GetCode(ctx, addr, num)
		if err != nil {
			resp, _ := finish(req, nil, err)
			logRPCResponse(ctx, req.Method, resp)
			return resp, err
		}
		resp, _ := finish(req, code, nil)
		logRPCResponse(ctx, req.Method, resp)
		return resp, nil

	case "eth_getStorageAt":
		if len(req.Params) < 2 {
			resp, _ := invalidParams(req, "missing address and slot")
			return resp, nil
		}
		address, _ := req.Params[0].(string)
		slot, _ := req.Params[1].(string)
		blockNum := "latest"
		if len(req.Params) > 2 {
			// A non-string value used to fall back to "latest" and skip the
			// head-only check below (pushproof PP-e6eb5e).
			b, perr := blockParamString(req.Params[2])
			if perr != nil {
				resp, _ := invalidParams(req, perr.Error())
				return resp, nil
			}
			if b != "" {
				blockNum = b
			}
		}
		if ferr := refuseFinalityTag(req.Method, blockNum); ferr != nil {
			resp, _ := invalidParams(req, ferr.Error())
			return resp, nil
		}
		if bad, herr := requireHeadBlock(ctx, handler.service, blockNum); herr != nil {
			if bad {
				resp, _ := invalidParams(req, herr.Error())
				return resp, nil
			}
			resp, _ := finish(req, nil, herr)
			return resp, herr
		}
		result, err := handler.service.GetStorageAt(ctx, address, slot, blockNum)
		resp, _ := finish(req, result, err)
		return resp, err

	case "eth_gasPrice":
		result, err := handler.service.GetGasPrice(ctx)
		resp, _ := finish(req, result, err)
		return resp, err

	case "eth_feeHistory":
		if len(req.Params) < 2 {
			resp, _ := invalidParams(req, "missing blockCount and newestBlock")
			logRPCResponse(ctx, req.Method, resp)
			return resp, nil
		}

		// Parse blockCount (can be string hex or number)
		var blockCount uint64
		switch v := req.Params[0].(type) {
		case string:
			if strings.HasPrefix(v, "0x") {
				bigVal := new(big.Int)
				bigVal.SetString(v[2:], 16)
				blockCount = bigVal.Uint64()
			} else {
				fmt.Sscanf(v, "%d", &blockCount)
			}
		case float64:
			blockCount = uint64(v)
		case int:
			blockCount = uint64(v)
		default:
			resp, _ := invalidParams(req, "invalid blockCount type")
			logRPCResponse(ctx, req.Method, resp)
			return resp, nil
		}

		// Parse newestBlock (block tag)
		newestBlock, err := parseBlockTag(ctx, handler.service, mustString(req.Params[1]))
		if err != nil {
			resp, _ := finish(req, nil, err)
			logRPCResponse(ctx, req.Method, resp)
			return resp, err
		}

		// Parse rewardPercentiles (optional, third parameter)
		var rewardPercentiles []float64
		if len(req.Params) > 2 {
			if percArray, ok := req.Params[2].([]any); ok {
				rewardPercentiles = make([]float64, 0, len(percArray))
				for _, p := range percArray {
					switch v := p.(type) {
					case float64:
						rewardPercentiles = append(rewardPercentiles, v)
					case string:
						var val float64
						fmt.Sscanf(v, "%f", &val)
						rewardPercentiles = append(rewardPercentiles, val)
					}
				}
			}
		}

		history, err := handler.service.FeeHistory(ctx, blockCount, newestBlock, rewardPercentiles)
		if err != nil {
			resp, _ := finish(req, nil, err)
			logRPCResponse(ctx, req.Method, resp)
			return resp, err
		}
		resp, _ := finish(req, history, nil)
		logRPCResponse(ctx, req.Method, resp)
		return resp, nil

	case "jmdt_getCertifiedBlock":
		// params: [height] (hex quantity or decimal number)
		if len(req.Params) < 1 {
			resp, _ := invalidParams(req, "missing block height")
			return resp, nil
		}
		height, perr := parseHeightParam(req.Params[0])
		if perr != nil {
			resp, _ := invalidParams(req, perr.Error())
			return resp, nil
		}
		result, err := handler.service.CertifiedBlock(ctx, height)
		resp, _ := finish(req, result, err)
		return resp, err

	case "jmdt_getBlockHashes":
		// params: [from, to] (each a hex quantity, a JSON number or a decimal
		// string), inclusive, at most DB_OPs.MaxBlockHashRange heights. Result:
		// [{"number","hash"}] ascending, heights without a block omitted. Reads
		// only block_number and block_hash (one range scan), never the proof,
		// transactions or L1 finality that eth_getBlockByNumber reads.
		if len(req.Params) < 2 {
			resp, _ := invalidParams(req, "need from and to block heights")
			return resp, nil
		}
		from, perr := parseRangeHeightParam(req.Params[0])
		if perr != nil {
			resp, _ := invalidParams(req, "from: "+perr.Error())
			return resp, nil
		}
		to, perr := parseRangeHeightParam(req.Params[1])
		if perr != nil {
			resp, _ := invalidParams(req, "to: "+perr.Error())
			return resp, nil
		}
		if from > to {
			resp, _ := invalidParams(req, fmt.Sprintf("from (%d) is above to (%d)", from, to))
			return resp, nil
		}
		if to-from >= DB_OPs.MaxBlockHashRange {
			resp, _ := invalidParams(req, fmt.Sprintf("range %d..%d spans more than %d heights", from, to, DB_OPs.MaxBlockHashRange))
			return resp, nil
		}
		entries, err := handler.service.BlockHashes(ctx, from, to)
		if err != nil {
			resp, _ := finish(req, nil, err)
			return resp, err
		}
		resp, _ := finish(req, marshalBlockHashes(entries), nil)
		return resp, nil

	case "jmdt_getDID":
		// params: [did]. Result: the account the DID names, or null. See
		// docs/rpc-jmdt.md. One indexed account read by the address the DID
		// ends in (the read eth_getBalance makes), not GetDID's
		// GetAccountByDID table scan; a read failure is -32000, never null.
		if len(req.Params) < 1 {
			resp, _ := invalidParams(req, "missing DID")
			return resp, nil
		}
		did, perr := parseDIDParam(req.Params[0])
		if perr != nil {
			resp, _ := invalidParams(req, perr.Error())
			return resp, nil
		}
		rec, err := handler.service.DIDAccount(ctx, did)
		if err != nil {
			resp, _ := finish(req, nil, err)
			return resp, nil
		}
		resp, _ := finish(req, marshalDIDRecord(rec), nil)
		logRPCResponse(ctx, req.Method, resp)
		return resp, nil

	case "eth_maxPriorityFeePerGas":
		result, err := handler.service.GetMaxPriorityFeePerGas(ctx)
		resp, _ := finish(req, result, err)
		return resp, err

	case "net_listening":
		result, err := handler.service.IsListening(ctx)
		resp, _ := finish(req, result, err)
		return resp, err

	case "net_peerCount":
		result, err := handler.service.GetPeerCount(ctx)
		resp, _ := finish(req, result, err)
		return resp, err

	case "debug_traceTransaction":
		// Re-executes a transaction with a tracer: off unless enabled,
		// admin-only when on.
		if err := adminMethodAllowed(ctx, req.Method, func(f settings.FeatureSettings) bool { return f.EnableDebugTrace }); err != nil {
			return RespErr(req.ID, errMethodNotAvailable, err.Error()), nil
		}
		if len(req.Params) < 1 {
			resp, _ := invalidParams(req, "missing tx hash")
			logRPCResponse(ctx, req.Method, resp)
			return resp, nil
		}
		txHash, _ := req.Params[0].(string)
		result, err := handler.service.TraceTransaction(ctx, txHash)
		if err != nil {
			resp, _ := finish(req, nil, err)
			logRPCResponse(ctx, req.Method, resp)
			return resp, err
		}
		resp, _ := finish(req, result, nil)
		logRPCResponse(ctx, req.Method, resp)
		return resp, nil

	// txpool_content disabled for now — will be revisited in a future release.
	// case "txpool_content":
	// 	content, err := handler.service.TxPoolContent(ctx)
	// 	if err != nil {
	// 		resp, _ := finish(req, nil, err)
	// 		log.Printf("📤 RPC Response: %s -> %+v", req.Method, resp)
	// 		return resp, err
	// 	}
	// 	resp, _ := finish(req, content, nil)
	// 	var pendingCount int
	// 	if p, ok := content["pending"].(map[string]map[string]any); ok {
	// 		pendingCount = len(p)
	// 	}
	// 	log.Printf("📤 RPC Response: %s -> [%d pending senders]", req.Method, pendingCount)
	// 	return resp, nil

	default:
		resp := RespErr(req.ID, -32601, "Method not found")
		logRPCResponse(ctx, req.Method, resp)
		return resp, nil
	}
}

func parseBlockTag(ctx context.Context, be Service.Service, tag string) (*big.Int, error) {
	switch strings.ToLower(strings.TrimSpace(tag)) {
	case "latest", "":
		return be.BlockNumber(ctx)
	case "pending":
		// map to latest for now; refine if you track pending state
		return be.BlockNumber(ctx)
	case "safe", "finalized":
		// The highest block with a verified certificate and a certified child
		// (docs/finality.md), never the head. "safe" is served the same,
		// stronger answer rather than the head.
		return be.FinalizedBlockNumber(ctx)
	default:
		if strings.HasPrefix(tag, "0x") {
			// big.Int accepts a sign, so "0x-40000000" parses as a negative
			// height; callers turn that into a huge uint64 range (eth_feeHistory
			// allocated one entry per block of it). A height is a uint64, and a
			// tag that does not parse is an error, not block 0.
			n, ok := new(big.Int).SetString(tag[2:], 16)
			if !ok || n.Sign() < 0 || !n.IsUint64() {
				return nil, errors.New("invalid block number")
			}
			return n, nil
		}
		return nil, errors.New("unsupported block tag")
	}
}

func finish(req Request, v any, err error) (Response, error) {
	if err != nil {
		// An error that carries its own JSON-RPC code and data (an EVM revert)
		// is answered with them, as go-ethereum does: code 3, the reason in the
		// message and the revert data in "data".
		var de dataError
		if errors.As(err, &de) {
			r := RespErr(req.ID, de.ErrorCode(), de.Error())
			r.Error.Data = de.ErrorData()
			return r, nil
		}
		return RespErr(req.ID, -32000, publicErrorMessage(context.Background(), err)), nil
	}
	return RespOK(req.ID, v), nil
}

// dataError is an error with its own JSON-RPC code and data
// (Service.RevertError).
type dataError interface {
	error
	ErrorCode() int
	ErrorData() interface{}
}

func invalidParams(req Request, msg string) (Response, error) {
	return RespErr(req.ID, -32602, msg), nil
}

func mustString(v any) string {
	s, _ := v.(string)
	return s
}

// totalPagesOfInt computes the page count for a given total item count and page size.
func totalPagesOfInt(total, limit int) int {
	if total <= 0 || limit <= 0 {
		return 0
	}
	return (total + limit - 1) / limit
}

func toCallMsg(p any) (Types.CallMsg, error) {
	// Parse call object from JSON-RPC params
	if callObj, ok := p.(map[string]any); ok {
		msg := Types.CallMsg{}

		if from, ok := callObj["from"].(string); ok {
			msg.From = from
		}
		if to, ok := callObj["to"].(string); ok {
			msg.To = to
		}
		// Calldata may arrive as "data" (legacy) or "input" (EIP-1474 wording;
		// go-ethereum ≥ 1.13 ethclient, viem and ethers v6 send ONLY "input").
		// Reading just "data" made those clients hit the contract's fallback()
		// with empty calldata and revert. Use "input" when present, else "data".
		if data, ok := callObj["input"].(string); ok && data != "" {
			msg.Data, _ = hex.DecodeString(strings.TrimPrefix(data, "0x"))
		} else if data, ok := callObj["data"].(string); ok {
			msg.Data, _ = hex.DecodeString(strings.TrimPrefix(data, "0x"))
		}
		if value, ok := callObj["value"].(string); ok {
			if strings.HasPrefix(value, "0x") {
				bigVal := new(big.Int)
				bigVal.SetString(value[2:], 16)
				msg.Value = bigVal
			}
		}
		if gas, ok := callObj["gas"].(string); ok {
			if strings.HasPrefix(gas, "0x") {
				bigGas := new(big.Int)
				bigGas.SetString(gas[2:], 16)
				msg.Gas = bigGas
			}
		}
		if gasPrice, ok := callObj["gasPrice"].(string); ok {
			if strings.HasPrefix(gasPrice, "0x") {
				bigGasPrice := new(big.Int)
				bigGasPrice.SetString(gasPrice[2:], 16)
				msg.GasPrice = bigGasPrice
			}
		}
		if maxFee, ok := callObj["maxFeePerGas"].(string); ok {
			if strings.HasPrefix(maxFee, "0x") {
				v := new(big.Int)
				v.SetString(maxFee[2:], 16)
				msg.MaxFeePerGas = v
			}
		}
		if maxTip, ok := callObj["maxPriorityFeePerGas"].(string); ok {
			if strings.HasPrefix(maxTip, "0x") {
				v := new(big.Int)
				v.SetString(maxTip[2:], 16)
				msg.MaxPriorityFeePerGas = v
			}
		}

		return msg, nil
	}
	return Types.CallMsg{}, errors.New("invalid call object")
}

// resolveFilterRange fills FromBlock/ToBlock for eth_getLogs from the raw
// filter object: hex numbers are already parsed by toFilterQuery; this resolves
// the tag forms ("latest", "pending", "earliest") and the mutually exclusive
// EIP-234 "blockHash" form (from == to == that block). Defaults: fromBlock
// "latest", toBlock "latest" — same as geth.
func resolveFilterRange(ctx context.Context, be Service.Service, raw any, q *Types.FilterQuery) error {
	obj, _ := raw.(map[string]any)
	if bh, ok := obj["blockHash"].(string); ok && bh != "" {
		blk, err := be.BlockByHash(ctx, bh, false)
		if err != nil || blk == nil || blk.Header == nil {
			return fmt.Errorf("blockHash %s not found", bh)
		}
		n := new(big.Int).SetUint64(blk.Header.Number)
		q.FromBlock, q.ToBlock = n, new(big.Int).Set(n)
		return nil
	}
	resolve := func(v any, cur *big.Int) (*big.Int, error) {
		if cur != nil {
			return cur, nil // hex already parsed
		}
		tag, _ := v.(string)
		switch strings.ToLower(strings.TrimSpace(tag)) {
		case "earliest":
			return big.NewInt(0), nil
		case "", "latest", "pending":
			return be.BlockNumber(ctx)
		case "safe", "finalized":
			// Certified with a certified child (docs/finality.md), not the head.
			return be.FinalizedBlockNumber(ctx)
		}
		return nil, fmt.Errorf("unsupported block tag %q", tag)
	}
	var err error
	if q.FromBlock, err = resolve(obj["fromBlock"], q.FromBlock); err != nil {
		return err
	}
	if q.ToBlock, err = resolve(obj["toBlock"], q.ToBlock); err != nil {
		return err
	}
	return nil
}

// defaultMaxFilterAddresses is the compiled default for rpc.logs.max_addresses.
// Public providers commonly allow 10-100 addresses per eth_getLogs filter.
const defaultMaxFilterAddresses = 100

// maxFilterAddresses returns the address-list cap in force. Config wins; a zero
// or negative value falls back to the compiled default, so a malformed config
// cannot remove the cap.
func maxFilterAddresses() int {
	if !settings.IsLoaded() {
		return defaultMaxFilterAddresses
	}
	if n := settings.Get().RPC.Logs.MaxAddresses; n > 0 {
		return n
	}
	return defaultMaxFilterAddresses
}

func toFilterQuery(p any) (*Types.FilterQuery, error) {
	// Parse filter object from JSON-RPC params
	if filterObj, ok := p.(map[string]any); ok {
		query := &Types.FilterQuery{}

		if fromBlock, ok := filterObj["fromBlock"].(string); ok {
			if strings.HasPrefix(fromBlock, "0x") {
				bigFromBlock := new(big.Int)
				bigFromBlock.SetString(fromBlock[2:], 16)
				query.FromBlock = bigFromBlock
			}
		}
		if toBlock, ok := filterObj["toBlock"].(string); ok {
			if strings.HasPrefix(toBlock, "0x") {
				bigToBlock := new(big.Int)
				bigToBlock.SetString(toBlock[2:], 16)
				query.ToBlock = bigToBlock
			}
		}
		// "address" is a single string in most client libraries (ethers, viem,
		// go-ethereum FilterQuery with one address) and an array otherwise.
		//
		// The list is deduplicated and capped. Each address is a separate index
		// scan in logstore.GetLogs, and the result map deduplicates RESULTS but
		// not SCANS — so listing one address N times cost N full scans of the
		// same contract, from one unauthenticated request, multiplied again by
		// the batch endpoint.
		//
		// Duplicates are collapsed on the PARSED address, not on the input
		// string. The scan key is built downstream with common.HexToAddress
		// (DB_OPs/BlockLogs.go filterQueryToStoreFilter), which left-pads short
		// hex, tolerates a missing 0x and keeps only the last 20 bytes — so
		// "0xa1", "a1" and "0xff..a1" are different strings but one contract.
		// Keying the dedupe on the raw string let all of them through and cost
		// a scan each, up to the cap. Malformed entries are rejected rather
		// than silently folded onto the zero address, which is a real account.
		switch a := filterObj["address"].(type) {
		case string:
			if a != "" {
				if !common.IsHexAddress(a) {
					return nil, fmt.Errorf("invalid address in filter: %q", a)
				}
				query.Addresses = []string{common.HexToAddress(a).Hex()}
			}
		case []any:
			seen := make(map[string]struct{}, len(a))
			for _, addr := range a {
				addrStr, ok := addr.(string)
				if !ok || addrStr == "" {
					continue
				}
				if !common.IsHexAddress(addrStr) {
					return nil, fmt.Errorf("invalid address in filter: %q", addrStr)
				}
				canonical := common.HexToAddress(addrStr).Hex()
				if _, dup := seen[canonical]; dup {
					continue
				}
				seen[canonical] = struct{}{}
				query.Addresses = append(query.Addresses, canonical)
			}
		}
		if limit := maxFilterAddresses(); len(query.Addresses) > limit {
			return nil, fmt.Errorf("too many addresses in filter: %d, max %d", len(query.Addresses), limit)
		}
		// "topics" rows: string, array of strings, or null (wildcard → empty row).
		if topics, ok := filterObj["topics"].([]any); ok {
			query.Topics = make([][]string, len(topics))
			for i, topic := range topics {
				switch t := topic.(type) {
				case []any:
					for _, tt := range t {
						if topicStr, ok := tt.(string); ok {
							query.Topics[i] = append(query.Topics[i], topicStr)
						}
					}
				case string:
					query.Topics[i] = []string{t}
				default: // nil → wildcard
					query.Topics[i] = nil
				}
			}
		}

		return query, nil
	}
	return &Types.FilterQuery{}, errors.New("invalid filter object")
}

// sha3UnclesEmpty is the Keccak-256 of an empty uncle list — standard constant for PoS/non-PoW chains.
const sha3UnclesEmpty = "0x1dcc4de8dec75d7aab85b567b6ccd41ad312451b948a7413f0a142fd40d49347"

func marshalBlock(b *Types.Block, full bool, globalChainID *big.Int) map[string]any {
	result := map[string]any{
		// Core identity
		"number":     "0x" + new(big.Int).SetUint64(b.Header.Number).Text(16),
		"hash":       "0x" + hex.EncodeToString(b.Header.Hash),
		"parentHash": "0x" + hex.EncodeToString(b.Header.ParentHash),
		"timestamp":  "0x" + new(big.Int).SetUint64(b.Header.Timestamp).Text(16),

		// Gas
		"gasLimit": "0x" + new(big.Int).SetUint64(b.Header.GasLimit).Text(16),
		"gasUsed":  "0x" + new(big.Int).SetUint64(b.Header.GasUsed).Text(16),

		// State / receipts — all stored in ZKBlock, surfaced via BlockHeader
		"stateRoot":        "0x" + hex.EncodeToString(b.Header.StateRoot),
		"receiptsRoot":     "0x" + hex.EncodeToString(b.Header.ReceiptsRoot),
		"transactionsRoot": "0x" + hex.EncodeToString(b.Header.TxnsRoot), // required by alloy/cast/viem
		"logsBloom":        "0x" + hex.EncodeToString(b.Header.LogsBloom),
		"extraData":        "0x" + hex.EncodeToString(b.Header.ExtraData),

		// Miner / sequencer address (ZKVMAddr in ZKBlock → Miner in BlockHeader)
		"miner": "0x" + hex.EncodeToString(b.Header.Miner),

		// EIP-1559 base fee — computed at read time (35 gwei constant) in ConvertZKBlockToblockheader.
		// Guard against nil/empty for blocks written before this field existed.
		"baseFeePerGas": func() string {
			if len(b.Header.BaseFee) > 0 {
				return "0x" + new(big.Int).SetBytes(b.Header.BaseFee).Text(16)
			}
			return "0x" + big.NewInt(config.BaseFeeWei).Text(16) // fallback: 35 gwei
		}(),

		// PoW fields — this chain has no PoW; use standard empty/zero values
		// so EIP-3675 (PoS) compatible clients don't reject the block envelope
		"sha3Uncles":      sha3UnclesEmpty,
		"nonce":           "0x0000000000000000",
		"difficulty":      "0x0",
		"totalDifficulty": "0x0",
		"mixHash":         "0x" + strings.Repeat("0", 64),
		"uncles":          []string{},

		"transactions": []any{},
	}

	// L1 commit data — present when this block's range has been committed to L1.
	if b.L1TxHash != "" {
		result["l1TxHash"] = b.L1TxHash
		result["l1BlockNumber"] = "0x" + new(big.Int).SetUint64(b.L1BlockNumber).Text(16)
	}

	if full && len(b.Transactions) > 0 {
		blockHashHex := "0x" + hex.EncodeToString(b.Header.Hash)
		blockNumHex := "0x" + new(big.Int).SetUint64(b.Header.Number).Text(16)
		txs := make([]any, len(b.Transactions))
		for i, tx := range b.Transactions {
			m := marshalTx(tx, globalChainID)
			// Override block-context fields with values from the parent block.
			// Done here rather than mutating the *Types.Tx so this stays safe
			// if a block cache is added in future.
			m["blockHash"] = blockHashHex
			m["blockNumber"] = blockNumHex
			m["transactionIndex"] = "0x" + new(big.Int).SetUint64(uint64(i)).Text(16)
			txs[i] = m
		}
		result["transactions"] = txs
	} else if len(b.Transactions) > 0 {
		txHashes := make([]string, len(b.Transactions))
		for i, tx := range b.Transactions {
			txHashes[i] = "0x" + hex.EncodeToString(tx.Hash)
		}
		result["transactions"] = txHashes
	}

	return result
}

// marshalTxStatus renders a resolved status for jmdt_getTransactionStatus.
//
// Field notes:
//   - `status` is one of mined | queued | processing | failed | unknown.
//   - `degraded` is the field a caller must not ignore. It means the resolver
//     could not complete — a shard was unreachable, a deadline expired, a
//     breaker was open. A degraded `unknown` is "we could not tell", NOT "this
//     transaction does not exist", so a client should keep polling rather than
//     conclude anything from it.
//   - optional fields are omitted rather than emitted null, so a caller can tell
//     "not applicable" from "known to be empty".
func marshalTxStatus(res *txstatus.Result) map[string]any {
	if res == nil {
		// No result and no error should not happen, but if it does, the only
		// safe rendering is an inconclusive unknown — never a clean one.
		return map[string]any{
			"status":   string(txstatus.StatusUnknown),
			"source":   string(txstatus.SourceNone),
			"degraded": true,
			"detail":   "resolver returned no result",
		}
	}

	out := map[string]any{
		"hash":     res.Hash,
		"status":   string(res.Status),
		"source":   string(res.Source),
		"degraded": res.Degraded,
	}
	if res.Detail != "" {
		out["detail"] = res.Detail
	}
	if res.SubmittedAt != nil {
		out["submitted_at"] = res.SubmittedAt.UTC().Format(time.RFC3339Nano)
	}
	if res.MempoolNode != "" {
		out["mempool_node"] = res.MempoolNode
	}
	if res.ShardID != nil {
		out["shard_id"] = *res.ShardID
	}
	if res.Reason != "" {
		out["reason"] = res.Reason
	}
	return out
}

func marshalTx(tx *Types.Tx, globalChainID *big.Int) map[string]any {
	// to: null for contract deployments, hex address otherwise
	var to any
	if len(tx.To) > 0 {
		to = "0x" + hex.EncodeToString(tx.To)
	}

	// gasPrice: for type 2 use effectiveGasPrice = min(maxFeePerGas, baseFee+tip)
	// For legacy/type1 use GasPrice directly.
	var gasPriceHex string
	if tx.Type == 2 && len(tx.MaxFeePerGas) > 0 {
		maxFee := new(big.Int).SetBytes(tx.MaxFeePerGas)
		tip := new(big.Int)
		if len(tx.MaxPriorityFeePerGas) > 0 {
			tip.SetBytes(tx.MaxPriorityFeePerGas)
		}
		basePlusTip := new(big.Int).Add(big.NewInt(config.BaseFeeWei), tip)
		effective := maxFee
		if maxFee.Cmp(basePlusTip) > 0 {
			effective = basePlusTip
		}
		gasPriceHex = "0x" + effective.Text(16)
	} else if len(tx.GasPrice) > 0 {
		gasPriceHex = "0x" + new(big.Int).SetBytes(tx.GasPrice).Text(16)
	} else {
		gasPriceHex = "0x0"
	}

	// chainId — always emit; fall back to global chain ID if not set on the tx
	chainID := new(big.Int).SetBytes(tx.ChainID)
	if len(tx.ChainID) == 0 {
		chainID = globalChainID
	}

	// v/r/s — always emit; zero-value v is valid for EIP-1559 type 2
	vHex := "0x0"
	if tx.V > 0 {
		vHex = "0x" + new(big.Int).SetUint64(uint64(tx.V)).Text(16)
	}
	rHex := "0x0"
	if len(tx.R) > 0 {
		rHex = "0x" + hex.EncodeToString(tx.R)
	}
	sHex := "0x0"
	if len(tx.S) > 0 {
		sHex = "0x" + hex.EncodeToString(tx.S)
	}

	// blockHash/blockNumber/transactionIndex: null for pending, hex for confirmed
	var blockHash, blockNumber, transactionIndex any
	if len(tx.BlockHash) > 0 {
		blockHash = "0x" + hex.EncodeToString(tx.BlockHash)
	}
	if tx.BlockNumber != nil {
		blockNumber = "0x" + new(big.Int).SetUint64(*tx.BlockNumber).Text(16)
	}
	if tx.TransactionIndex != nil {
		transactionIndex = "0x" + new(big.Int).SetUint64(*tx.TransactionIndex).Text(16)
	}

	result := map[string]any{
		"blockHash":        blockHash,
		"blockNumber":      blockNumber,
		"transactionIndex": transactionIndex,
		"hash":             "0x" + hex.EncodeToString(tx.Hash),
		"from":             "0x" + hex.EncodeToString(tx.From),
		"to":               to,
		"nonce":            "0x" + new(big.Int).SetUint64(tx.Nonce).Text(16),
		"value":            "0x" + new(big.Int).SetBytes(tx.Value).Text(16),
		"gas":              "0x" + new(big.Int).SetUint64(tx.Gas).Text(16),
		"gasPrice":         gasPriceHex,
		"input":            "0x" + hex.EncodeToString(tx.Input),
		"type":             "0x" + new(big.Int).SetUint64(uint64(tx.Type)).Text(16),
		"chainId":          "0x" + chainID.Text(16),
		// accessList added below for type 1/2; omitted for legacy type 0 per spec
		"v": vHex,
		"r": rHex,
		"s": sHex,
	}

	// EIP-1559 fields (type 2)
	switch tx.Type {
	case 2:
		maxFeeHex := "0x0"
		if len(tx.MaxFeePerGas) > 0 {
			maxFeeHex = "0x" + new(big.Int).SetBytes(tx.MaxFeePerGas).Text(16)
		}
		maxPrioHex := "0x0"
		if len(tx.MaxPriorityFeePerGas) > 0 {
			maxPrioHex = "0x" + new(big.Int).SetBytes(tx.MaxPriorityFeePerGas).Text(16)
		}
		result["maxFeePerGas"] = maxFeeHex
		result["maxPriorityFeePerGas"] = maxPrioHex
		result["accessList"] = []any{}
		// yParity: recovery bit, same value as v for type 2 (0x0 or 0x1)
		result["yParity"] = vHex
	case 1:
		result["accessList"] = []any{}
		result["yParity"] = vHex
	}

	return result
}

func marshalLogs(logs []Types.Log) []map[string]any {
	result := make([]map[string]any, len(logs))
	for i, log := range logs {
		// Convert topics from [][]byte to []string
		topics := make([]string, len(log.Topics))
		for j, topic := range log.Topics {
			topics[j] = "0x" + hex.EncodeToString(topic)
		}

		result[i] = map[string]any{
			"address":          "0x" + hex.EncodeToString(log.Address),
			"topics":           topics,
			"data":             "0x" + hex.EncodeToString(log.Data),
			"blockNumber":      "0x" + new(big.Int).SetUint64(log.BlockNumber).Text(16),
			"transactionHash":  "0x" + hex.EncodeToString(log.TxHash),
			"logIndex":         "0x" + new(big.Int).SetUint64(log.LogIndex).Text(16),
			"blockHash":        "0x" + hex.EncodeToString(log.BlockHash),
			"transactionIndex": "0x" + new(big.Int).SetUint64(log.TxIndex).Text(16),
			"removed":          log.Removed,
		}
	}
	return result
}

// logger returns the ion logger instance for the Facade package
func logger() *ion.Ion {
	logInstance, err := log.NewAsyncLogger().Get().NamedLogger(log.Facade, "")
	if err != nil {
		return nil
	}
	return logInstance.GetNamedLogger()
}

// parseHeightParam reads a block height given as a hex quantity ("0x1a") or a
// JSON number. Tags are not accepted: the caller asks about one height.
func parseHeightParam(v any) (uint64, error) {
	switch x := v.(type) {
	case string:
		if !strings.HasPrefix(x, "0x") {
			return 0, errors.New("height must be a hex quantity or a number")
		}
		n, ok := new(big.Int).SetString(x[2:], 16)
		if !ok || n.Sign() < 0 || !n.IsUint64() {
			return 0, errors.New("invalid block height")
		}
		return n.Uint64(), nil
	case float64:
		if x < 0 || x != float64(uint64(x)) {
			return 0, errors.New("invalid block height")
		}
		return uint64(x), nil
	default:
		return 0, errors.New("height must be a hex quantity or a number")
	}
}

// parseRangeHeightParam is parseHeightParam that also accepts a decimal
// string ("31"), for jmdt_getBlockHashes. jmdt_getCertifiedBlock keeps
// parseHeightParam unchanged.
func parseRangeHeightParam(v any) (uint64, error) {
	if x, ok := v.(string); ok && x != "" && !strings.HasPrefix(x, "0x") {
		for _, c := range x {
			if c < '0' || c > '9' {
				return 0, errors.New("height must be a hex quantity, a number or a decimal string")
			}
		}
		// bitSize 63: a decimal height must fit in blocks.block_number (BIGINT),
		// so it converts to int64 without loss further down.
		n, err := strconv.ParseUint(x, 10, 63)
		if err != nil {
			return 0, errors.New("invalid block height")
		}
		return n, nil
	}
	return parseHeightParam(v)
}

// blockHashJSON is one jmdt_getBlockHashes result element.
type blockHashJSON struct {
	Number string `json:"number"`
	Hash   string `json:"hash"`
}

// marshalBlockHashes renders jmdt_getBlockHashes' result with the same
// encodings as marshalBlock's "number" and "hash". Never null: no blocks is [].
func marshalBlockHashes(entries []Types.BlockHashEntry) []blockHashJSON {
	out := make([]blockHashJSON, len(entries))
	for i, e := range entries {
		out[i] = blockHashJSON{
			Number: "0x" + new(big.Int).SetUint64(e.Number).Text(16),
			Hash:   "0x" + hex.EncodeToString(e.Hash),
		}
	}
	return out
}

// blockParamString reads a block parameter: a tag or hex number string, or an
// EIP-1898 object carrying "blockNumber". JSON null counts as omitted. A
// "blockHash" object or any other type is refused: it used to be read as
// "latest" without a word.
func blockParamString(v any) (string, error) {
	switch x := v.(type) {
	case nil:
		return "", nil
	case string:
		return x, nil
	case map[string]any:
		if _, ok := x["blockHash"]; ok {
			return "", errors.New("block parameter by hash (EIP-1898 blockHash) is not supported; pass a block number or tag")
		}
		if bn, ok := x["blockNumber"].(string); ok {
			return bn, nil
		}
		return "", errors.New(`block parameter object needs a "blockNumber" string`)
	default:
		return "", errors.New(`block parameter must be a tag, a hex block number or {"blockNumber": "0x..."}`)
	}
}

// requireHeadBlock accepts a block parameter that names the head ("latest",
// "pending", empty, or the tip's number) for methods that answer from head
// state only (eth_getCode, eth_getStorageAt). Any other height is an error,
// never head state presented as history (2026-11-30 RPC review, D9): a past
// block is "not available", one above the tip is "not found", as in
// eth_getBalance. invalidParam is true when the parameter does not parse.
// Finality tags are refused before this by refuseFinalityTag.
func requireHeadBlock(ctx context.Context, be Service.Service, tag string) (invalidParam bool, err error) {
	t := strings.ToLower(strings.TrimSpace(tag))
	switch t {
	case "", "latest", "pending":
		return false, nil
	case "earliest":
		t = "0x0"
	}
	if !strings.HasPrefix(t, "0x") {
		return true, fmt.Errorf("invalid block number %q", tag)
	}
	n, perr := parseBlockTag(ctx, be, t)
	if perr != nil {
		return true, fmt.Errorf("invalid block number %q", tag)
	}
	tip, terr := be.BlockNumber(ctx)
	if terr != nil {
		return false, fmt.Errorf("block %s: read tip: %w", n, terr)
	}
	switch n.Cmp(tip) {
	case 1:
		return false, fmt.Errorf("block %s not found (tip %s)", n, tip)
	case -1:
		return false, fmt.Errorf("state at block %s is not available: this node serves the latest block only (tip %s)", n, tip)
	}
	return false, nil
}

// refuseFinalityTag rejects the "finalized" and "safe" tags for methods that
// serve the latest state whatever block is asked for (eth_call, eth_getCode,
// eth_getStorageAt). Those tags promise a certified block (docs/finality.md);
// answering them with head state would claim that promise for data that does
// not keep it. (eth_getTransactionCount answers them from history.)
func refuseFinalityTag(method, tag string) error {
	switch strings.ToLower(strings.TrimSpace(tag)) {
	case "safe", "finalized":
		return fmt.Errorf("%s serves the latest state only; block tag %q is not supported", method, tag)
	}
	return nil
}
