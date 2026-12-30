package rpc

import (
	"time"

	"gossipnode/metrics"
)

// knownRPCMethods is every method Handlers.handle dispatches. It bounds the
// "method" label of the request metrics: a client can send any string as the
// method name, so anything outside this set is recorded as metrics.OtherLabel.
// TestKnownRPCMethods_MatchDispatcher keeps it equal to the dispatcher's case
// list, so a method added there without being added here fails the build's
// tests rather than silently landing in "other".
var knownRPCMethods = map[string]struct{}{
	"web3_clientVersion":           {},
	"solc_compile":                 {},
	"net_version":                  {},
	"net_listening":                {},
	"net_peerCount":                {},
	"eth_accounts":                 {},
	"eth_requestAccounts":          {},
	"eth_chainId":                  {},
	"eth_blockNumber":              {},
	"eth_getTransactionCount":      {},
	"eth_getBlockByNumber":         {},
	"eth_getBlockByHash":           {},
	"eth_getBalance":               {},
	"eth_call":                     {},
	"eth_estimateGas":              {},
	"eth_sendRawTransaction":       {},
	"eth_getTransactionsByAddress": {},
	"eth_getTransactionByHash":     {},
	"eth_getTransactionReceipt":    {},
	"eth_getLogs":                  {},
	"eth_getCode":                  {},
	"eth_getStorageAt":             {},
	"eth_gasPrice":                 {},
	"eth_feeHistory":               {},
	"eth_maxPriorityFeePerGas":     {},
	"jmdt_getTransactionStatus":    {},
	"jmdt_getCertifiedBlock":       {},
	"jmdt_getBlockHashes":          {},
	"jmdt_getDID":                  {},
	"debug_traceTransaction":       {},
}

// rpcMethodLabel returns method when the facade dispatches it, and
// metrics.OtherLabel otherwise.
func rpcMethodLabel(method string) string {
	if _, ok := knownRPCMethods[method]; ok {
		return method
	}
	return metrics.OtherLabel
}

// rpcOutcome maps a response to the fixed outcome label set documented on
// metrics.RPCRequestsCounter.
func rpcOutcome(resp Response) string {
	if resp.Error == nil {
		return metrics.RPCOutcomeOK
	}
	switch resp.Error.Code {
	case 3:
		return metrics.RPCOutcomeReverted
	case -32700, -32600, -32601, -32602, errMethodNotAvailable, -32005:
		return metrics.RPCOutcomeClientError
	case -32603:
		return metrics.RPCOutcomeServerError
	default:
		return metrics.RPCOutcomeError
	}
}

// observeRPC records one answered call. It runs next to the access line in
// Handle, so single calls, each batch member and RPC calls over WebSocket are
// all counted exactly once. In-memory only: no I/O, no allocation beyond the
// label lookup.
func observeRPC(method string, resp Response, took time.Duration) {
	m := rpcMethodLabel(method)
	metrics.RPCRequestsCounter.WithLabelValues(m, rpcOutcome(resp)).Inc()
	metrics.RPCRequestDuration.WithLabelValues(m).Observe(took.Seconds())
}
