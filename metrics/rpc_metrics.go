package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
)

// Public JSON-RPC request metrics.
//
// What these are for: the facade writes one access line per call, which is
// the only per-method record of RPC traffic today and costs a journal line per
// call. These two series answer the usual questions (which methods are called,
// how often, how many fail, how long they take) from /metrics instead.
//
// Both labels are bounded by the caller (gETH/Facade/rpc): "method" is one of
// the methods the facade dispatches, or OtherLabel for anything else, and
// "outcome" comes from a fixed set derived from the JSON-RPC error code:
//
//	ok           no error
//	reverted     code 3, an EVM revert answered with its reason
//	client_error -32700 parse, -32600 invalid request, -32601 method not
//	             found, -32602 invalid params, -32001 method not available,
//	             -32005 limit exceeded
//	server_error -32603 internal error
//	error        -32000 and any other code: a service error the facade does
//	             not classify further (for example a rejected transaction)
var (
	// RPCRequestsCounter counts JSON-RPC calls by method and outcome. Each
	// member of a batch is one call.
	RPCRequestsCounter = factory.NewCounterVec(
		prometheus.CounterOpts{
			Name: "jmdn_rpc_requests_total",
			Help: "Public JSON-RPC calls by method and outcome (ok, reverted, client_error, server_error, error); each batch member counts once",
		},
		[]string{"method", "outcome"},
	)

	// RPCRequestDuration is the time the facade spent answering one call.
	// Few buckets on purpose: one histogram per method, on every node that
	// serves RPC.
	RPCRequestDuration = factory.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "jmdn_rpc_request_duration_seconds",
			Help:    "Time to answer one public JSON-RPC call, by method, in seconds",
			Buckets: []float64{.001, .005, .01, .025, .1, .5, 1, 5},
		},
		[]string{"method"},
	)
)

// RPC outcome label values for RPCRequestsCounter.
const (
	RPCOutcomeOK          = "ok"
	RPCOutcomeReverted    = "reverted"
	RPCOutcomeClientError = "client_error"
	RPCOutcomeServerError = "server_error"
	RPCOutcomeError       = "error"
)
