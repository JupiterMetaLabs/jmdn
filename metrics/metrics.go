package metrics

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"

	"gossipnode/config/GRO"
	"gossipnode/logging"
	"gossipnode/metrics/common"

	"github.com/JupiterMetaLabs/goroutine-orchestrator/manager/interfaces"
	"github.com/JupiterMetaLabs/ion"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	LocalGRO interfaces.LocalGoroutineManagerInterface
)

// DefaultRegistry is the default Prometheus registry used by the application
var DefaultRegistry = prometheus.NewRegistry()

// Create a factory that uses our DefaultRegistry
var factory = promauto.With(DefaultRegistry)

// Verification sites for ConsensusLegacyVotesTotal's "site" label. Fixed
// strings chosen here, never derived from a message, so the label is bounded.
const (
	LegacyVoteSiteSequencer   = "sequencer"    // Sequencer per-vote alerting loop
	LegacyVoteSiteCommitteeV2 = "committee_v2" // seated-committee certificate tally
	LegacyVoteSitePoolTally   = "pool_tally"   // countEligibleYes: legacy and pool-wide tallies
)

// GetLibp2pRegisterer returns a registerer suitable for libp2p metrics
func GetLibp2pRegisterer() prometheus.Registerer {
	// This creates a registerer that will add the "libp2p_" prefix to all metrics
	return prometheus.WrapRegistererWithPrefix("libp2p_", DefaultRegistry)
}

var (
	// HandlerPanicsCounter counts panics recovered at a network-ingress boundary
	// (libp2p stream handler, pubsub message handler, HTTP/RPC worker). Label
	// "where" is a fixed handler name / protocol ID — bounded, never taken from
	// a message.
	HandlerPanicsCounter = factory.NewCounterVec(
		prometheus.CounterOpts{
			Name: "jmdn_handler_panics_recovered_total",
			Help: "Panics recovered at a network-ingress boundary, by handler",
		},
		[]string{"where"},
	)

	// PubsubHandlersGauge is the number of handlers the SubscriptionManager has
	// registered on pubsub topics, by topic. Steady state on the consensus
	// topic is 1 per pubsub instance; growth with uptime is a handler leak
	// (2026-12-10 mainnet: 459 after ~47 h, found from logs days late). Label
	// "topic" is a fixed enum from Subscription.topicLabel; topics sharing a
	// label value are summed.
	PubsubHandlersGauge = factory.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "jmdn_pubsub_handlers",
			Help: "Handlers registered on pubsub topics, by topic; growth with uptime means a handler leak",
		},
		[]string{"topic"},
	)

	// PubsubMessagesReceivedTotal counts messages taken off a pubsub
	// subscription, once per message whatever the handler count. No sender or
	// peer label: per-peer metrics are banned (CONTRIBUTING.md, "Logging and metrics").
	PubsubMessagesReceivedTotal = factory.NewCounterVec(
		prometheus.CounterOpts{
			Name: "jmdn_pubsub_messages_received_total",
			Help: "Pubsub messages received, once per message, by topic",
		},
		[]string{"topic"},
	)

	// PubsubHandlerInvocationsTotal counts handler calls on pubsub messages.
	// Its rate divided by PubsubMessagesReceivedTotal's is the per-message
	// fan-out (1 per pubsub instance on the consensus topic).
	PubsubHandlerInvocationsTotal = factory.NewCounterVec(
		prometheus.CounterOpts{
			Name: "jmdn_pubsub_handler_invocations_total",
			Help: "Pubsub handler invocations, by topic; the ratio to messages received is the per-message fan-out",
		},
		[]string{"topic"},
	)

	// Node connection metrics
	ConnectedPeersGauge = factory.NewGauge(prometheus.GaugeOpts{
		Name: "p2p_connected_peers_total",
		Help: "The total number of currently connected peers",
	})

	ManagedPeersGauge = factory.NewGauge(prometheus.GaugeOpts{
		Name: "p2p_managed_peers_total",
		Help: "The total number of managed peers",
	})

	ActivePeersGauge = factory.NewGauge(prometheus.GaugeOpts{
		Name: "p2p_active_peers_total",
		Help: "The number of active (responding) peers",
	})

	// ConsensusLegacyVotesTotal counts BLS votes that verified only as a legacy
	// unbound "vote:<v>" signature instead of the block-bound v3 message.
	//
	// It counts DETECTION, not acceptance. With reject_legacy_votes on (the
	// default) such a vote is counted here and then refused — that is the
	// point: the metric is how an operator finds validators still signing the
	// legacy domain, and a metric that only fired once the flag was already
	// off would arrive too late to be used for anything.
	//
	// The "site" label names the verification layer that saw the vote, because
	// the three layers do not see the same traffic: only a sequencer runs
	// "sequencer", and only a node checking a certificate runs the other two.
	// A vote seen by two layers is counted once under each, so read the
	// per-site series rather than summing them.
	ConsensusLegacyVotesTotal = factory.NewCounterVec(prometheus.CounterOpts{
		Name: "consensus_legacy_votes_total",
		Help: "BLS votes that verified only as a legacy unbound signature, by verification site",
	}, []string{"site"})

	// Heartbeat metrics
	HeartbeatSentCounter = factory.NewCounter(prometheus.CounterOpts{
		Name: "p2p_heartbeats_sent_total",
		Help: "The total number of heartbeats sent",
	})

	HeartbeatReceivedCounter = factory.NewCounter(prometheus.CounterOpts{
		Name: "p2p_heartbeats_received_total",
		Help: "The total number of heartbeats received",
	})

	HeartbeatFailedCounter = factory.NewCounter(prometheus.CounterOpts{
		Name: "p2p_heartbeats_failed_total",
		Help: "The total number of failed heartbeats",
	})

	HeartbeatLatency = factory.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "p2p_heartbeat_latency_seconds",
			Help:    "Latency of heartbeat responses in seconds",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"peer_id"},
	)

	// Message metrics
	MessagesSentCounter = factory.NewCounterVec(
		prometheus.CounterOpts{
			Name: "p2p_messages_sent_total",
			Help: "The total number of messages sent",
		},
		[]string{"protocol", "peer_id"},
	)

	MessagesReceivedCounter = factory.NewCounterVec(
		prometheus.CounterOpts{
			Name: "p2p_messages_received_total",
			Help: "The total number of messages received",
		},
		[]string{"protocol", "peer_id"},
	)

	MessageSizeHistogram = factory.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "p2p_message_size_bytes",
			Help:    "Size of messages in bytes",
			Buckets: []float64{64, 256, 1024, 4096, 16384, 65536, 262144, 1048576},
		},
		[]string{"protocol", "direction"},
	)

	// BlocksRejectedCounter counts remotely-received blocks dropped by the
	// fail-closed validation gate before any forwarding, mutation, or
	// persistence. The "reason" label identifies which check failed
	// (e.g. no_certificate, quorum_not_met, bad_signature, bad_nonce) and is a
	// key signal for monitoring rejected blocks.
	BlocksRejectedCounter = factory.NewCounterVec(
		prometheus.CounterOpts{
			Name: "p2p_blocks_rejected_total",
			Help: "The total number of remote blocks rejected by validation before processing",
		},
		[]string{"reason", "peer_id"},
	)

	// BlockGossipFallbackCounter counts finalized blocks the sequencer sent
	// directly to every connected peer because the gossip publish did not reach
	// the mesh (publisher not wired, or the publish failed). Any increase means
	// gossip is not carrying blocks on this node.
	BlockGossipFallbackCounter = factory.NewCounter(prometheus.CounterOpts{
		Name: "jmdn_block_gossip_fallback_total",
		Help: "Finalized blocks sent directly to every peer because the gossip publish failed or was not wired",
	})

	// RPCQueryRefusedCounter counts public JSON-RPC requests refused by a
	// configured cost bound or submission policy rather than by a client error.
	// This is the signal for tuning them: without it an operator cannot tell
	// whether a limit is doing security work or quietly breaking an integrator.
	// The reason label is the bound or policy that fired, from a fixed set,
	// never a client-supplied value, so cardinality stays fixed:
	//   eth_getLogs:            "logs_span", "logs_results", "logs_scan"
	//   eth_sendRawTransaction: "new_recipient_gas"
	RPCQueryRefusedCounter = factory.NewCounterVec(
		prometheus.CounterOpts{
			Name: "rpc_query_refused_total",
			Help: "Public JSON-RPC requests refused by a configured cost bound or submission policy, by method and reason",
		},
		[]string{"method", "reason"},
	)

	// (File transfer metrics are not registered.)

	// Database metrics
	DatabaseOperations = factory.NewCounterVec(
		prometheus.CounterOpts{
			Name: "p2p_database_operations_total",
			Help: "The total number of database operations",
		},
		[]string{"operation", "result"},
	)

	DatabaseLatency = factory.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "p2p_database_operation_latency_seconds",
			Help:    "Latency of database operations in seconds",
			Buckets: []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1},
		},
		[]string{"operation"},
	)

	LogEntries = factory.NewCounterVec(
		prometheus.CounterOpts{
			Name: "p2p_log_entries_total",
			Help: "Total number of log entries",
		},
		[]string{"level", "component"},
	)
)

var PeerRemovedCounter = factory.NewCounterVec(
	prometheus.CounterOpts{
		Name: "p2p_peers_removed_total",
		Help: "Total number of peers removed by reason",
	},
	[]string{"reason"},
)

// errorLogger is the part of the telemetry logger the metrics server uses.
type errorLogger interface {
	Error(ctx context.Context, msg string, err error, fields ...ion.Field)
}

// metricsErrLog returns the logger for metrics-server failures, or nil when
// the telemetry logger is not available. A variable so tests can capture the
// lines it writes.
var metricsErrLog = func() errorLogger {
	al := logging.NewAsyncLogger().Get()
	if al == nil {
		return nil
	}
	l, err := al.NamedLogger(logging.Metrics, "")
	if err != nil || l == nil {
		return nil
	}
	if n := l.GetNamedLogger(); n != nil {
		return n
	}
	return nil
}

// initMetricsGRO creates the metrics goroutine manager. A variable so tests can
// make it fail.
var initMetricsGRO = common.InitializeGRO

// logMetricsError writes one ERROR line with the listen address.
func logMetricsError(msg, addr string, err error) {
	if l := metricsErrLog(); l != nil {
		l.Error(context.Background(), msg, err, ion.String("addr", addr))
	}
}

// StartMetricsServer starts the HTTP server for Prometheus metrics on addr.
// The listener is bound before it returns: when addr cannot be bound (for
// example, another process already holds the port) it logs one ERROR line
// with the address and the error and returns that error, and /metrics is not
// served. A server that stops later with an error is logged the same way.
func StartMetricsServer(addr string) error {
	if LocalGRO == nil {
		mgr, err := initMetricsGRO(GRO.MetricsLocal)
		if err != nil {
			logMetricsError("Metrics server cannot start; /metrics is not served", addr, err)
			return fmt.Errorf("metrics server: %w", err)
		}
		LocalGRO = mgr
	}
	// Use our custom registry instead of the default one.
	//
	// SECURITY: serve a PRIVATE mux, never http.DefaultServeMux. The profiler's
	// `net/http/pprof` import registers its handlers on DefaultServeMux as an
	// import side effect, so a metrics server that inherited it would expose
	// /debug/pprof/* (heap contents, goroutine stacks, process cmdline) on the
	// metrics port — unauthenticated, and regardless of ports.profiler.
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(DefaultRegistry, promhttp.HandlerOpts{}))

	server := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	// Bind here, not inside the serving goroutine: a bind error there only
	// reached the monitor goroutine's return value, which nothing reads, so a
	// port held by another process left the node without /metrics and no log.
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		logMetricsError("Metrics server cannot listen; /metrics is not served", addr, err)
		return fmt.Errorf("metrics server: %w", err)
	}

	serverErr := make(chan error, 1)

	// Start server in a separate goroutine managed by orchestrator. If it
	// cannot be started, nothing would ever serve ln: close it and report.
	if err := GoTracked(LocalGRO, GRO.MetricsApp, GRO.MetricsLocal, GRO.MetricsServerThread, func(ctx context.Context) error {
		err := server.Serve(ln)
		select {
		case serverErr <- err:
		case <-ctx.Done():
			// Context cancelled, channel receiver may be gone
		}
		return nil
	}); err != nil {
		_ = ln.Close()
		logMetricsError("Metrics server cannot start; /metrics is not served", addr, err)
		return fmt.Errorf("metrics server: %w", err)
	}

	// Monitor context cancellation and server errors
	_ = GoTracked(LocalGRO, GRO.MetricsApp, GRO.MetricsLocal, GRO.RecordMetricsThread, func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			// Context cancelled - shutdown gracefully with timeout
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			server.Shutdown(shutdownCtx)
			// Drain the error channel if server sent one
			select {
			case <-serverErr:
			default:
			}
			return ctx.Err()
		case err := <-serverErr:
			// Server stopped (error or normal shutdown)
			if err != nil && err != http.ErrServerClosed {
				logMetricsError("Metrics server stopped; /metrics is not served", addr, err)
				return err
			}
			return nil
		}
	})
	return nil
}
