package Block

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	BlockCommon "gossipnode/Block/common"
	"gossipnode/DB_OPs"
	Publisher "gossipnode/Pubsub/Publish"
	"gossipnode/Security"
	"gossipnode/Sequencer"
	"gossipnode/config"
	"gossipnode/config/GRO"
	PubSubMessages "gossipnode/config/PubSubMessages"
	"gossipnode/config/settings"
	"gossipnode/explorer/lifecycle"
	"gossipnode/internal/proposalguard"
	"gossipnode/internal/txrules"
	"gossipnode/l1finality"
	"gossipnode/messaging/BlockProcessing"
	"gossipnode/metrics"
	"gossipnode/pkg/gatekeeper"

	"github.com/JupiterMetaLabs/ion"
	"github.com/ethereum/go-ethereum/common"
	"github.com/gin-gonic/gin"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"go.opentelemetry.io/otel/attribute"
)

// isAllowedHTTPOrigin reports whether a browser Origin may be reflected in the
// CORS Access-Control-Allow-Origin header. Defaults to loopback only; an empty
// Origin (non-browser client) is treated as not-a-CORS-request and returns false
// so no CORS header is emitted.
//
// TODO: replace with a config-driven allowlist when that field exists.
func isAllowedHTTPOrigin(origin string) bool {
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		return true
	default:
		return false
	}
}

// addrHex safely converts a *common.Address to its hex string.
// Returns the fallback string when the pointer is nil (e.g. contract creation has To == nil).
func addrHex(addr *common.Address, fallback string) string {
	if addr == nil {
		return fallback
	}
	return addr.Hex()
}

func submitRawTransaction(c *gin.Context) {
	// Record trace span and close it
	spanCtx, span := logger().Tracer("BlockServer").Start(c.Request.Context(), "BlockServer.submitRawTransaction")
	defer span.End()

	startTime := time.Now().UTC()
	span.SetAttributes(
		attribute.String("client_ip", c.ClientIP()),
		attribute.String("method", c.Request.Method),
		attribute.String("path", c.Request.URL.Path),
	)

	logger().Info(spanCtx, "Received submit raw transaction request",
		ion.String("client_ip", c.ClientIP()),
		ion.String("method", c.Request.Method),
		ion.String("path", c.Request.URL.Path),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", FILENAME),
		ion.String("topic", TOPIC),
		ion.String("function", "BlockServer.submitRawTransaction"))

	var tx config.Transaction

	// 1. Bind and validate request
	if err := c.ShouldBindJSON(&tx); err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "bind_failed"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		// A body that is not a transaction is the client's input, not a fault.
		logger().Warn(spanCtx, "Invalid transaction format",
			ion.String("error", err.Error()),
			ion.String("client_ip", c.ClientIP()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", FILENAME),
			ion.String("topic", TOPIC),
			ion.String("function", "BlockServer.submitRawTransaction"))
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid transaction format: " + err.Error()})
		return
	}

	txHash, err := SubmitRawTransaction(spanCtx, &tx, OriginHTTP(c.Request.RemoteAddr))
	if err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "validation_failed"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		// SubmitRawTransaction already logged this failure once (WARN for a
		// rejected transaction, ERROR for a fault).
		logger().Debug(spanCtx, "Transaction validation failed",
			ion.Err(err),
			ion.String("client_ip", c.ClientIP()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", FILENAME),
			ion.String("topic", TOPIC),
			ion.String("function", "BlockServer.submitRawTransaction"))
		c.JSON(http.StatusBadRequest, gin.H{"error": "Transaction validation failed: " + err.Error()})
		return
	}

	span.SetAttributes(attribute.String("tx_hash", txHash))
	duration := time.Since(startTime).Seconds()
	span.SetAttributes(attribute.Float64("duration", duration), attribute.String("status", "success"))
	logger().Info(spanCtx, "Transaction submitted successfully",
		ion.String("tx_hash", txHash),
		ion.String("client_ip", c.ClientIP()),
		ion.Float64("duration", duration),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", FILENAME),
		ion.String("topic", TOPIC),
		ion.String("function", "BlockServer.submitRawTransaction"))

	c.JSON(http.StatusOK, gin.H{
		"status":           "success",
		"transaction_hash": txHash,
		"message":          "Transaction submitted successfully",
	})
}

// checkTxGasRulesAtIngress refuses, at submission, a transaction that could
// never be valid in a block: its gas limit is below its intrinsic gas, or its
// creation code is over the EIP-3860 limit (txrules.CheckStatic). Once
// consensus.tx_gas_rules_height is reached by the next block it also applies
// the gas price floor. Admission only: block validity is decided by
// Security.CheckZKBlockValidation.
func checkTxGasRulesAtIngress(tx *config.Transaction) error {
	if err := txrules.CheckStatic(tx); err != nil {
		return fmt.Errorf("invalid transaction: %w", err)
	}
	// With tx_gas_rules_height = 0 (never active) the tip is not needed.
	if !txrules.Configured() {
		return nil
	}
	if tip, err := ingressTip(); err == nil && txrules.Active(tip+1) {
		if err := txrules.CheckPrice(tx); err != nil {
			return fmt.Errorf("invalid transaction: %w", err)
		}
	}
	return nil
}

// Seams for tests.
var (
	cachedTipFn = DB_OPs.CachedCommittedTip
	storedTipFn = DB_OPs.GetLatestDataCompleteBlock
)

// ingressTip is the committed tip for admission checks: the in-memory tip
// when this process knows one (no store access per submission), else the
// store's data-complete tip. The cached tip follows the latest_block marker
// and can trail the store's tip briefly; admission tolerates that, because
// block validity is checked again at apply.
func ingressTip() (uint64, error) {
	if tip, known := cachedTipFn(); known {
		return tip, nil
	}
	return storedTipFn()
}

// checkTransferBasics refuses a transaction the apply path cannot read: a
// missing value. A remote submission can omit value entirely, and a nil value
// would be dereferenced later.
func checkTransferBasics(tx *config.Transaction) error {
	if tx.Value == nil {
		return errors.New("transaction value must not be nil")
	}
	return nil
}

// allChecksFn is Security.AllChecks; a variable so tests can prove that every
// submitted transaction, contract creation included, goes through it.
var allChecksFn = Security.AllChecks

// SubmitRawTransaction handles pre-signed raw transactions with security validations.
//
// It is the one place a failed submission is logged: a transaction refused for
// its own content (Security.ErrTxRejected) once at WARN, with the reason and
// the origin; anything else (a fault of this node) at ERROR. Callers return
// the error to their client without logging it again.
func SubmitRawTransaction(logger_ctx context.Context, tx *config.Transaction, origin TxOrigin) (string, error) {
	// Record trace span and close it; the failure line below is logged inside
	// it so it carries the submission's trace.
	spanCtx, span := logger().Tracer("BlockServer").Start(logger_ctx, "BlockServer.SubmitRawTransaction")
	defer span.End()

	hash, err := validateAndSubmitRawTransaction(spanCtx, span, tx, origin)
	if err != nil {
		logSubmitFailure(spanCtx, tx, origin, err)
	}
	return hash, err
}

// logSubmitFailure writes the single log line for a failed submission.
func logSubmitFailure(ctx context.Context, tx *config.Transaction, origin TxOrigin, err error) {
	var (
		txHash = "<none>"
		from   = "<nil>"
		nonce  uint64
	)
	if tx != nil {
		txHash = tx.Hash.Hex()
		from = addrHex(tx.From, "<nil>")
		nonce = tx.Nonce
	}
	fields := []ion.Field{
		ion.String("tx_hash", txHash),
		ion.String("from", from),
		ion.Uint64("nonce", nonce),
		ion.String("origin_transport", origin.Transport),
		ion.String("origin_peer", origin.RemoteAddr),
		ion.String("topic", TOPIC),
		ion.String("function", "BlockServer.SubmitRawTransaction"),
	}
	if reason, ok := Security.RejectionReason(err); ok {
		logger().Warn(ctx, "Transaction rejected",
			append([]ion.Field{ion.String("reason", reason), ion.String("error", err.Error())}, fields...)...)
		return
	}
	logger().Error(ctx, "Transaction submission failed", err, fields...)
}

// validateAndSubmitRawTransaction is SubmitRawTransaction without its span and
// failure log.
func validateAndSubmitRawTransaction(spanCtx context.Context, span ion.Span, tx *config.Transaction, origin TxOrigin) (string, error) {
	// Reject a transaction with no sender before anything dereferences tx.From.
	if err := Security.CheckTransactionShape(tx); err != nil {
		return "", Security.NewRejection(Security.RejectMalformed, fmt.Errorf("invalid transaction: %w", err))
	}

	startTime := time.Now().UTC()

	if LocalGRO == nil {
		var err error
		LocalGRO, err = BlockCommon.InitializeGRO(GRO.BlockGRPCServerLocal)
		if err != nil {
			span.RecordError(err)
			span.SetAttributes(attribute.String("status", "gro_init_failed"))
			duration := time.Since(startTime).Seconds()
			span.SetAttributes(attribute.Float64("duration", duration))
			return "", fmt.Errorf("failed to initialize local gro: %v", err)
		}
	}

	logger().Info(spanCtx, "Processing raw transaction",
		ion.String("from", addrHex(tx.From, "<nil>")),
		ion.String("to", addrHex(tx.To, "<contract creation>")),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", FILENAME),
		ion.String("topic", TOPIC),
		ion.String("function", "BlockServer.SubmitRawTransaction"))

	// Transaction hash must be present - it should be provided by the client
	if tx.Hash == (common.Hash{}) {
		span.RecordError(errors.New("hash is required"))
		span.SetAttributes(attribute.String("status", "hash_missing"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		return "", Security.NewRejection(Security.RejectMalformed, errors.New("invalid transaction: hash is required and must be provided by the client"))
	}

	// Every transaction, contract creation included, must pass the full
	// security checks (signature + hash). The unsigned contract-creation bypass
	// for same-host callers is removed: its only producer, DeployContract through
	// the gETH gRPC server, is gone, so no caller may submit an unsigned
	// deployment attributed to an arbitrary `from`.
	status, err := allChecksFn(tx)
	if !status || err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "security_check_failed"), attribute.Bool("security_status", status))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		if err == nil {
			// AllChecks reports failure with an error; a bare false is a
			// contract break in this node, not the client's doing.
			err = errors.New("security checks failed")
		}
		return "", err
	}

	span.SetAttributes(attribute.Bool("security_checks_passed", true))

	// Basic transaction validation. A zero-value transfer with no data and a
	// transfer to the sender's own address are valid, as on Ethereum, and pay
	// gas like any other transfer. (A same-nonce transaction does not replace
	// a pending one here: the orchestrator keeps the first per sender and
	// nonce, and refuses a nonce below the account's.)
	if err := checkTransferBasics(tx); err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "validation_failed"))
		return "", Security.NewRejection(Security.RejectMalformed, err)
	}
	if err := checkTxGasRulesAtIngress(tx); err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "gas_rules_failed"))
		return "", Security.NewRejection(Security.RejectGasRules, err)
	}

	txHash := tx.Hash.Hex()
	span.SetAttributes(
		attribute.String("tx_hash", txHash),
		attribute.String("from", addrHex(tx.From, "<nil>")),
		attribute.String("to", addrHex(tx.To, "<contract creation>")),
		attribute.String("value", tx.Value.String()),
		attribute.Int("tx_type", int(tx.Type)),
	)

	logger().Info(spanCtx, "Transaction validated, submitting to mempool",
		ion.String("tx_hash", txHash),
		ion.String("from", addrHex(tx.From, "<nil>")),
		ion.String("to", addrHex(tx.To, "<contract creation>")),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", FILENAME),
		ion.String("topic", TOPIC),
		ion.String("function", "BlockServer.SubmitRawTransaction"))

	// Asynchronously submit to mempool with context
	// Create a link to the current span to preserve the trace chain
	link := ion.LinkFromContext(spanCtx)

	LocalGRO.Go(GRO.SubmitRawTransactionThread, func(_ context.Context) error {
		// Use a fresh context background but link it to the original request
		asyncCtx, asyncSpan := logger().Tracer("BlockServer").Start(context.Background(), "AsyncSubmitRawTransaction", ion.WithLinks(link))
		defer asyncSpan.End()

		if err := SubmitToMempool(tx, txHash); err != nil {
			logger().Error(asyncCtx, "Error submitting raw transaction to mempool",
				err,
				ion.String("tx_hash", txHash),
				ion.String("from", addrHex(tx.From, "<nil>")),
				ion.String("to", addrHex(tx.To, "<contract creation>")),
				ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
				ion.String("log_file", FILENAME),
				ion.String("topic", TOPIC),
				ion.String("function", "BlockServer.SubmitRawTransaction"))
		} else {
			logger().Info(asyncCtx, "Raw transaction successfully submitted to mempool",
				ion.String("tx_hash", txHash),
				ion.String("from", addrHex(tx.From, "<nil>")),
				ion.String("to", addrHex(tx.To, "<contract creation>")),
				ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
				ion.String("log_file", FILENAME),
				ion.String("topic", TOPIC),
				ion.String("function", "BlockServer.SubmitRawTransaction"))
		}
		return nil
	})

	duration := time.Since(startTime).Seconds()
	span.SetAttributes(attribute.Float64("duration", duration), attribute.String("status", "success"))

	// Return success response
	return txHash, nil
}

// Global host variable to store the libp2p host instance for network operations
var globalHost host.Host

// SetHostInstance sets the global host instance for transaction propagation
func SetHostInstance(h host.Host) {
	globalHost = h // Uncommented - host is needed for consensus
}

// globalGPS holds the GossipPubSub instance for broadcasting L1 finality to peers.
var globalGPS *PubSubMessages.GossipPubSub

// latestL1CommitCache stores the highest block number known to have L1 commit data.
// Updated atomically by receiveL1Commit and receiveL1CommitRange so that the gETH
// RPC facade can do a single point-lookup instead of a backwards scan.
var latestL1CommitCache atomic.Uint64

// GetLatestL1CommitBlockNum returns the cached latest L1-committed block number.
// Returns 0 if no commit has been received since startup (gETH falls back to scan).
func GetLatestL1CommitBlockNum() uint64 { return latestL1CommitCache.Load() }

// SetGossipPubSubInstance registers the pubsub instance so the /api/l1-commit
// endpoint can broadcast finality data to all connected peers via gossip.
func SetGossipPubSubInstance(gps *PubSubMessages.GossipPubSub) {
	globalGPS = gps
}

// getPublishGPS returns the best GossipPubSub instance for broadcasting.
// Prefers the global PubSubNode's PubSub (the same instance the subscription
// handlers are listening on) so publisher and subscribers share one GossipSub.
// Falls back to globalGPS if the PubSubNode isn't initialised yet.
func getPublishGPS() *PubSubMessages.GossipPubSub {
	if node := PubSubMessages.NewGlobalVariables().Get_PubSubNode(); node != nil && node.PubSub != nil {
		return node.PubSub
	}
	return globalGPS
}

// StartserverWithContext starts the transaction/block API server and shuts it down when ctx is cancelled.
func StartserverWithContext(ctx context.Context, bindAddr string, port int, h host.Host, chainID int) error {
	// Create logs directory if it doesn't exist
	if err := os.MkdirAll("logs", 0750); err != nil {
		return fmt.Errorf("failed to create logs directory: %w", err)
	}

	// Set up Gin writers
	gin.DefaultWriter = io.MultiWriter(os.Stdout)
	gin.DefaultErrorWriter = io.MultiWriter(os.Stderr)

	// Configure metrics for Prometheus
	metrics.DatabaseOperations.WithLabelValues("init", "success").Inc()

	router := gin.Default()
	SetHostInstance(h)
	// expectedChainID is now set globally in main.go at startup,
	// independent of whether BlockGen is active. See main.go after ResolveTokens().

	// Add logging middleware
	router.Use(func(c *gin.Context) {
		// CORS headers. Previously this reflected "*" alongside an Authorization
		// header on state-mutating POSTs, letting any web origin drive the API.
		// Restrict to loopback origins by default (echoing the specific Origin so
		// it composes with credentialed requests, which browsers forbid under "*").
		// TODO: source an explicit allowlist from config once a field exists.
		if origin := c.Request.Header.Get("Origin"); isAllowedHTTPOrigin(origin) {
			c.Writer.Header().Set("Access-Control-Allow-Origin", origin)
			c.Writer.Header().Set("Vary", "Origin")
			c.Writer.Header().Set("Access-Control-Allow-Methods", "POST, GET, OPTIONS")
			c.Writer.Header().Set("Access-Control-Allow-Headers", "Content-Type, Content-Length, Accept-Encoding, Authorization")
		}

		if c.Request.Method == "OPTIONS" {
			c.AbortWithStatus(204)
			return
		}

		// Start timing
		start := time.Now().UTC()
		path := c.Request.URL.Path
		clientIP := c.ClientIP()
		method := c.Request.Method

		// Create span for request
		spanCtx, span := logger().Tracer("BlockServer").Start(c.Request.Context(), "BlockServer.HTTPRequest")
		span.SetAttributes(
			attribute.String("client_ip", clientIP),
			attribute.String("method", method),
			attribute.String("path", path),
		)

		// Process request
		c.Next()

		// Log after request with structured data
		latency := time.Since(start)
		statusCode := c.Writer.Status()

		span.SetAttributes(
			attribute.Int("status_code", statusCode),
			attribute.Float64("latency_seconds", latency.Seconds()),
		)

		// Count requests for Prometheus
		metrics.DatabaseOperations.WithLabelValues("api_request", fmt.Sprintf("%d", statusCode)).Inc()

		// Log request details with structured format
		logger().Info(spanCtx, "API Request",
			ion.String("client_ip", clientIP),
			ion.String("method", method),
			ion.String("path", path),
			ion.Int("status", statusCode),
			ion.Float64("latency_seconds", latency.Seconds()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", FILENAME),
			ion.String("topic", TOPIC),
			ion.String("function", "BlockServer.HTTPRequest"))

		span.End()
	})

	// Initialize Security Components
	secCfg := &settings.Get().Security

	// Rate Limiter
	rl, err := gatekeeper.NewRateLimiter(secCfg, secCfg.IPCacheSize)
	if err != nil {
		logger().Error(ctx, "Failed to init rate limiter", err)
		return err
	} else {
		// Middleware
		middleware := gatekeeper.NewGinMiddleware(secCfg, rl, logger())
		// Apply Gatekeeper Middleware
		router.Use(middleware.Middleware(settings.ServiceBlockIngestHTTP))
	}

	// Transaction endpoints
	router.POST("/api/submit-raw-tx", submitRawTransaction)
	router.POST("/api/process-block", processZKBlock)
	router.POST("/api/l1-commit", receiveL1Commit)
	router.POST("/api/l1-commit-range", receiveL1CommitRange)
	router.GET("/api/block/:number", getBlockByNumber)
	router.GET("/api/block/hash/:hash", getBlockByHash)
	router.GET("/api/tx/:hash", getTransactionInfo)
	router.GET("/api/latest-block", getLatestBlock)

	// router.POST("/api/contract/compile", compileContract) // retired on main — SmartContract service owns compilation
	// router.POST("/api/contract/deploy", deployContract)   // retired — deploy with a signed contract-creation transaction (eth_sendRawTransaction or /api/submit-raw-tx)
	// router.POST("/api/contract/execute", executeContract) // retired on main — SmartContract service owns execution

	// Add a health check endpoint
	router.GET("/health", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	// Start server
	portStr := fmt.Sprintf("%s:%d", bindAddr, port)
	logger().Info(ctx, "Starting transaction generator API",
		ion.Int("port", port),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", FILENAME),
		ion.String("topic", TOPIC),
		ion.String("function", "BlockServer.StartserverWithContext"))

	srv := &http.Server{
		Addr:              portStr,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		// ReadTimeout bounds a slow body (a /api/process-block body carries the
		// multi-MB proof). IdleTimeout closes idle keep-alive connections: with
		// neither set, a client that opens a connection per poll and never closes
		// it pins one server goroutine per connection for the process lifetime.
		// WriteTimeout is deliberately left unset — process-block responds after
		// consensus.Start, and cutting that response would make the orchestrator
		// retry a block that was already accepted.
		ReadTimeout: 60 * time.Second,
		IdleTimeout: 120 * time.Second,
	}

	// --- TLS CONFIGURATION ---
	tlsLoader := gatekeeper.NewTLSLoader(secCfg, logger())
	// Configure TLS if enabled
	tlsConfig, err := tlsLoader.LoadServerTLS(settings.ServiceBlockIngestHTTP)
	if err != nil {
		// FAIL HARD: If TLS is enabled in policy but fails to load, we must not start insecurely.
		logger().Error(ctx, "Failed to load TLS config for Sequencer", err)
		return fmt.Errorf("failed to load TLS config for Sequencer: %w", err)
	}

	if tlsConfig != nil {
		srv.TLSConfig = tlsConfig
		logger().Info(ctx, "TLS Enabled for Sequencer API")
	}

	errCh := make(chan error, 1)
	go func() {
		if tlsConfig != nil {
			errCh <- srv.ListenAndServeTLS("", "")
		} else {
			errCh <- srv.ListenAndServe()
		}
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		return nil
	case err := <-errCh:
		if err == nil || errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func processZKBlock(c *gin.Context) {
	// Record trace span and close it
	spanCtx, span := logger().Tracer("BlockServer").Start(c.Request.Context(), "BlockServer.processZKBlock")
	defer span.End()

	startTime := time.Now().UTC()
	span.SetAttributes(
		attribute.String("client_ip", c.ClientIP()),
		attribute.String("method", c.Request.Method),
		attribute.String("path", c.Request.URL.Path),
	)

	logger().Info(spanCtx, "Received process ZK block request",
		ion.String("client_ip", c.ClientIP()),
		ion.String("method", c.Request.Method),
		ion.String("path", c.Request.URL.Path),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", FILENAME),
		ion.String("topic", BLOCKTOPIC),
		ion.String("function", "BlockServer.processZKBlock"))

	// Parse the block data from the request
	var block config.ZKBlock
	if err := c.ShouldBindJSON(&block); err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "parse_failed"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(spanCtx, "Invalid block data",
			err,
			ion.String("client_ip", c.ClientIP()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", FILENAME),
			ion.String("topic", BLOCKTOPIC),
			ion.String("function", "BlockServer.processZKBlock"))
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("invalid block data: %v", err)})
		return
	}

	// CodeQL go/incorrect-integer-conversion (alerts #3-#7): block.BlockNumber
	// is uint64, populated straight from the submitted request body
	// (c.ShouldBindJSON above) with no upper bound, and every log/span call
	// in this function narrows it to int64 unchecked. Clamp once here and
	// reuse below instead of repeating the check at each of the six sites.
	blockNumberAttr := int64(block.BlockNumber)
	if block.BlockNumber > math.MaxInt64 {
		blockNumberAttr = math.MaxInt64
	}

	span.SetAttributes(
		attribute.Int64("block_number", blockNumberAttr),
		attribute.String("block_hash", block.BlockHash.Hex()),
		attribute.Int("tx_count", len(block.Transactions)),
		attribute.String("block_status", block.Status),
	)

	// Validate block data
	if len(block.Transactions) == 0 {
		span.RecordError(errors.New("block contains no transactions"))
		span.SetAttributes(attribute.String("status", "validation_failed"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		c.JSON(http.StatusBadRequest, gin.H{"error": "block contains no transactions"})
		return
	}

	if block.Status != "verified" {
		span.RecordError(fmt.Errorf("block status is %s, not verified", block.Status))
		span.SetAttributes(attribute.String("status", "validation_failed"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		c.JSON(http.StatusBadRequest, gin.H{"error": "block has not been verified by ZKVM"})
		return
	}

	// D-858 item 2: duplicate-height ingress guard. The block-858 incident admitted
	// a SECOND candidate for a height while the first was still in consensus (the
	// orchestrator recomputed tip+1 because /api/latest-block still showed the old
	// tip). Reject fail-closed, BEFORE any consensus work, when:
	//   (a) the height is already committed (<= tip), or
	//   (b) a consensus round for this height is already in flight (proposalguard).
	// The 409 + reason is a DISTINCT, non-retryable signal the orchestrator treats as
	// "already proposed" (item 4). proposalguard is claimed here and released on the
	// consensus terminal (ProcessBlockLocally, or the rejected-round branch of
	// BroadcastAndProcessBlock), with a TTL backstop for a dead round.
	if tip, terr := DB_OPs.GetLatestDataCompleteBlock(); terr != nil {
		span.RecordError(terr)
		span.SetAttributes(attribute.String("status", "tip_read_failed"))
		logger().Error(spanCtx, "Refusing proposal — committed-tip read failed (fail closed)", terr,
			ion.Int64("block_number", int64(block.BlockNumber)),
			ion.String("function", "BlockServer.processZKBlock"))
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "cannot read committed tip", "reason": "tip_unavailable"})
		return
	} else if block.BlockNumber <= tip {
		// CodeQL go/incorrect-integer-conversion: tip (uint64, from
		// GetLatestDataCompleteBlock) narrowed to int64 unchecked for a log
		// field. Gate the conversion itself behind the bound check rather
		// than converting then overwriting, so the check actually guards it.
		var tipAttr int64
		if tip > math.MaxInt64 {
			tipAttr = math.MaxInt64
		} else {
			tipAttr = int64(tip)
		}
		span.SetAttributes(attribute.String("status", "duplicate_height_committed"))
		logger().Warn(spanCtx, "Rejecting proposal for an already-committed height (duplicate/stale)",
			ion.Int64("block_number", int64(block.BlockNumber)),
			ion.Int64("committed_tip", tipAttr),
			ion.String("function", "BlockServer.processZKBlock"))
		c.JSON(http.StatusConflict, gin.H{
			"error":  fmt.Sprintf("height %d already committed (tip %d)", block.BlockNumber, tip),
			"reason": "height_already_committed",
		})
		return
	}
	if !proposalguard.Default.Claim(block.BlockNumber) {
		span.SetAttributes(attribute.String("status", "duplicate_height_inflight"))
		logger().Warn(spanCtx, "Rejecting proposal for a height already in consensus (in-flight)",
			ion.Int64("block_number", int64(block.BlockNumber)),
			ion.String("function", "BlockServer.processZKBlock"))
		c.JSON(http.StatusConflict, gin.H{
			"error":  fmt.Sprintf("height %d already in consensus", block.BlockNumber),
			"reason": "height_in_flight",
		})
		return
	}
	// Release the in-flight claim on ANY early return before consensus is handed to
	// its async flow; once consensus.Start succeeds, the consensus terminal
	// (ProcessBlockLocally, or the rejected-round branch) owns the release, with
	// proposalguard's TTL as backstop.
	consensusHandedOff := false
	defer func() {
		if !consensusHandedOff {
			proposalguard.Default.Release(block.BlockNumber)
		}
	}()

	if err := checkProposalHeader(&block); err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "header_binding_failed"))
		logger().Warn(spanCtx, "Refusing proposal: header binding check failed",
			ion.String("error", err.Error()),
			ion.Int64("block_number", blockNumberAttr),
			ion.String("function", "BlockServer.processZKBlock"))
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error(), "reason": "header_binding"})
		return
	}

	// Account-nonce enrichment (EnrichBlockAccountNonces) now runs AFTER
	// attachAVCConsensusFields below, not here: attach populates block.FeeRecipients
	// (buddy reward-split recipients), and enrichment must see them so a never-funded
	// reward address gets a block-carried ART identity in the SAME deterministic
	// ordinal pass as tx senders/receivers — otherwise the reward credit at apply
	// fails ("account must exist before transfer"). ConsensusHash never folds
	// AccountNonces, but from consensus.header_binding_from_height on it folds
	// FeeRecipients (Security/consensus_fields_hash.go): FeeRecipients must not
	// change after attachAVCConsensusFields computes the hash. See the enrichment
	// call below.

	// M2b (Architecture §8) + VDF-Implementation-Handoff.md §6's corrected
	// attachment point — set Slot/Period from jmdn's own live tracking and
	// compute the separate ConsensusHash that binds them. BlockHash is NOT
	// touched (corrected 2026-09-15: this said "when the rollout flag is on,
	// recompute BlockHash"; no flag gates this path and BlockHash is never
	// rewritten here). Must run after all other validation/enrichment above
	// and before consensus.Start below — see Block/consensus_fields.go for the
	// full rationale. Fails closed (docs/COMMITTEE-SNAPSHOT-FREEZE-TODO.md
	// item 8) if this node's slot/epoch clock has not been recovered from its
	// committed history.
	if err := attachAVCConsensusFields(&block); err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "consensus_fields_attach_failed"))
		logger().Error(spanCtx, "Refusing to propose — consensus-field attach failed (reason in error: slot recovery, reward source, VDF proof, or committee snapshot)",
			err,
			ion.Int64("block_number", blockNumberAttr),
			ion.String("log_file", FILENAME),
			ion.String("topic", BLOCKTOPIC),
			ion.String("function", "BlockServer.processZKBlock"))
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
		return
	}

	// Stamp every distinct sender/receiver AND buddy reward-split recipient with its
	// canonical ART identity nonce (existing account → stored nonce; account this
	// block creates → the next monotonic ordinal). Runs AFTER attach so FeeRecipients
	// is populated: a never-funded reward address needs a block-carried identity to be
	// created from at apply, exactly like a first-time tx receiver. Advisory field —
	// not part of BlockHash or ConsensusHash — so this does not invalidate either.
	// Fail-closed: without carried identities the fleet falls back to per-node nonce
	// minting (the exact divergence this prevents), so a failed enrichment rejects the
	// block (the orchestrator retries/requeues the batch).
	//
	//
	// Contract txs can also create accounts DURING execution (internal CALL{value}
	// to a fresh address, SELFDESTRUCT beneficiary, value-funded CREATE/CREATE2);
	// stampProposalAccountNonces predicts those too. It is the SAME step the gRPC
	// ingress (grpc_server.go) runs — do not inline it here.
	if err := stampProposalAccountNonces(spanCtx, &block); err != nil {
		span.RecordError(err)
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		var refused *BlockProcessing.RefusedTxsError
		if errors.As(err, &refused) {
			// The orchestrator drops the listed transactions, requeues the ones
			// marked retry (acceptable in a later block), and proposes the rest.
			span.SetAttributes(attribute.String("status", "tx_refused"))
			logger().Warn(spanCtx, "Refusing proposal: block carries transactions that cannot be proposed",
				ion.Int64("block_number", blockNumberAttr),
				ion.Int("refused", len(refused.Txs)),
				ion.String("first_tx", refused.Txs[0].Hash.Hex()),
				ion.String("first_reason", refused.Txs[0].Reason),
				ion.String("function", "BlockServer.processZKBlock"))
			c.JSON(http.StatusUnprocessableEntity, gin.H{
				"error":       err.Error(),
				"reason":      "tx_refused",
				"refused_txs": refusedTxsJSON(refused),
			})
			return
		}
		code, stat := http.StatusInternalServerError, "account_nonce_enrichment_failed"
		if errors.Is(err, errProposalPrediction) {
			code, stat = http.StatusServiceUnavailable, "execution_prediction_failed"
		}
		span.SetAttributes(attribute.String("status", stat))
		logger().Error(spanCtx, "Failed to stamp block account nonces — block rejected",
			err,
			ion.Int64("block_number", blockNumberAttr),
			ion.String("block_hash", block.BlockHash.Hex()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", FILENAME),
			ion.String("topic", BLOCKTOPIC),
			ion.String("function", "BlockServer.processZKBlock"))
		c.JSON(code, gin.H{"error": err.Error()})
		return
	}

	logger().Info(spanCtx, "Block validated, starting consensus process",
		ion.Int64("block_number", blockNumberAttr),
		ion.String("block_hash", block.BlockHash.Hex()),
		ion.Int("tx_count", len(block.Transactions)),
		ion.Int("account_nonces", len(block.AccountNonces)),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", FILENAME),
		ion.String("topic", BLOCKTOPIC),
		ion.String("function", "BlockServer.processZKBlock"))

	// Create consensus instance and start consensus process
	peerList := Sequencer.PeerList{
		MainPeers:   []peer.ID{},
		BackupPeers: []peer.ID{},
	}
	// Explorer lifecycle: PENDING — this block (and its txs) has been proposed and
	// is about to enter consensus. Best-effort, guarded; never affects consensus.
	{
		txHashes := make([]string, 0, len(block.Transactions))
		for i := range block.Transactions {
			txHashes = append(txHashes, block.Transactions[i].Hash.Hex())
		}
		lifecycle.MarkProposed(block.BlockNumber, block.BlockHash.Hex(), txHashes)
	}

	consensus := Sequencer.NewConsensus(peerList, globalHost)

	consensusStartTime := time.Now().UTC()
	if err := consensus.Start(&block); err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "consensus_failed"))
		consensusDuration := time.Since(consensusStartTime).Seconds()
		span.SetAttributes(attribute.Float64("consensus_duration", consensusDuration))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(spanCtx, "Failed to start consensus process",
			err,
			ion.Int64("block_number", blockNumberAttr),
			ion.String("block_hash", block.BlockHash.Hex()),
			ion.Float64("consensus_duration", consensusDuration),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", FILENAME),
			ion.String("topic", BLOCKTOPIC),
			ion.String("function", "BlockServer.processZKBlock"))
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": fmt.Sprintf("failed to start consensus process: %v", err),
		})
		return
	}

	// Consensus is now running in its async flow; its terminal (ProcessBlockLocally)
	// owns the in-flight claim release. Suppress the defer's early-return release.
	consensusHandedOff = true

	consensusDuration := time.Since(consensusStartTime).Seconds()
	span.SetAttributes(attribute.Float64("consensus_duration", consensusDuration))

	for _, tx := range block.Transactions {
		LogTransaction(
			tx.Hash.Hex(),
			addrHex(tx.From, "<nil>"),
			addrHex(tx.To, "<contract creation>"),
			tx.Value.String(),
			fmt.Sprintf("%d", tx.Type),
		)
	}

	duration := time.Since(startTime).Seconds()
	span.SetAttributes(attribute.Float64("duration", duration), attribute.String("status", "success"))
	logger().Info(spanCtx, "Block processed successfully",
		ion.Int64("block_number", blockNumberAttr),
		ion.String("block_hash", block.BlockHash.Hex()),
		ion.Int("tx_count", len(block.Transactions)),
		ion.Float64("consensus_duration", consensusDuration),
		ion.Float64("total_duration", duration),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", FILENAME),
		ion.String("topic", BLOCKTOPIC),
		ion.String("function", "BlockServer.processZKBlock"))

	// Return success
	c.JSON(http.StatusOK, gin.H{
		"status": "success",
		"message": fmt.Sprintf("Block %d with %d transactions processed and propagated successfully",
			block.BlockNumber, len(block.Transactions)),
		"block_hash":   block.BlockHash.Hex(),
		"block_number": block.BlockNumber,
	})
}

// getBlockByNumber retrieves a block by its number
func getBlockByNumber(c *gin.Context) {
	// Record trace span and close it
	spanCtx, span := logger().Tracer("BlockServer").Start(c.Request.Context(), "BlockServer.getBlockByNumber")
	defer span.End()

	startTime := time.Now().UTC()
	span.SetAttributes(
		attribute.String("client_ip", c.ClientIP()),
		attribute.String("method", c.Request.Method),
		attribute.String("path", c.Request.URL.Path),
	)

	blockNumberStr := c.Param("number")
	blockNumber, err := strconv.ParseUint(blockNumberStr, 10, 64)
	if err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "parse_failed"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(spanCtx, "Invalid block number",
			err,
			ion.String("block_number_str", blockNumberStr),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", FILENAME),
			ion.String("topic", BLOCKTOPIC),
			ion.String("function", "BlockServer.getBlockByNumber"))
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid block number"})
		return
	}

	// PR #160 review, Task 3 (follow-up): same unguarded uint64->int64
	// narrowing CodeQL flagged in processZKBlock (alerts #3-#7) —
	// telemetry-only, so clamp rather than error. The convert-then-overwrite
	// shape used here originally still left the conversion itself unguarded
	// as far as CodeQL's analysis is concerned; gate it behind the check.
	var blockNumberAttr int64
	if blockNumber > math.MaxInt64 {
		blockNumberAttr = math.MaxInt64
	} else {
		blockNumberAttr = int64(blockNumber)
	}

	span.SetAttributes(attribute.Int64("block_number", blockNumberAttr))

	logger().Info(spanCtx, "Getting block by number",
		ion.Int64("block_number", blockNumberAttr),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", FILENAME),
		ion.String("topic", BLOCKTOPIC),
		ion.String("function", "BlockServer.getBlockByNumber"))

	_, cancel := context.WithTimeout(spanCtx, 15*time.Second)
	defer cancel()

	block, err := DB_OPs.GetZKBlockByNumber(nil, blockNumber)
	if err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "block_not_found"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(spanCtx, "Block not found",
			err,
			ion.Int64("block_number", blockNumberAttr),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", FILENAME),
			ion.String("topic", BLOCKTOPIC),
			ion.String("function", "BlockServer.getBlockByNumber"))
		c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("block not found: %v", err)})
		return
	}

	duration := time.Since(startTime).Seconds()
	span.SetAttributes(attribute.Float64("duration", duration), attribute.String("status", "success"))
	logger().Info(spanCtx, "Block lookup by number successful",
		ion.Int64("block_number", blockNumberAttr),
		ion.String("block_hash", block.BlockHash.Hex()),
		ion.Float64("duration", duration),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", FILENAME),
		ion.String("topic", BLOCKTOPIC),
		ion.String("function", "BlockServer.getBlockByNumber"))

	c.JSON(http.StatusOK, block)
}

// getBlockByHash retrieves a block by its hash
func getBlockByHash(c *gin.Context) {
	// Record trace span and close it
	spanCtx, span := logger().Tracer("BlockServer").Start(c.Request.Context(), "BlockServer.getBlockByHash")
	defer span.End()

	startTime := time.Now().UTC()
	blockHash := c.Param("hash")
	span.SetAttributes(
		attribute.String("client_ip", c.ClientIP()),
		attribute.String("method", c.Request.Method),
		attribute.String("path", c.Request.URL.Path),
		attribute.String("block_hash", blockHash),
	)

	logger().Info(spanCtx, "Getting block by hash",
		ion.String("block_hash", blockHash),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", FILENAME),
		ion.String("topic", BLOCKTOPIC),
		ion.String("function", "BlockServer.getBlockByHash"))

	_, cancel := context.WithTimeout(spanCtx, 15*time.Second)
	defer cancel()

	block, err := DB_OPs.GetZKBlockByHash(nil, blockHash)
	if err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "block_not_found"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(spanCtx, "Block not found",
			err,
			ion.String("block_hash", blockHash),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", FILENAME),
			ion.String("topic", BLOCKTOPIC),
			ion.String("function", "BlockServer.getBlockByHash"))
		c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("block not found: %v", err)})
		return
	}

	// PR #160 review, Task 3 (follow-up): same class as alerts #3-#7,
	// unflagged here — telemetry-only, so clamp rather than error.
	blockNumberAttr := int64(block.BlockNumber)
	if block.BlockNumber > math.MaxInt64 {
		blockNumberAttr = math.MaxInt64
	}

	duration := time.Since(startTime).Seconds()
	span.SetAttributes(attribute.Float64("duration", duration), attribute.String("status", "success"))
	logger().Info(spanCtx, "Block lookup by hash successful",
		ion.String("block_hash", blockHash),
		ion.Int64("block_number", blockNumberAttr),
		ion.Float64("duration", duration),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", FILENAME),
		ion.String("topic", BLOCKTOPIC),
		ion.String("function", "BlockServer.getBlockByHash"))

	c.JSON(http.StatusOK, block)
}

// getTransactionInfo gets detailed information about a transaction
func getTransactionInfo(c *gin.Context) {
	// Record trace span and close it
	spanCtx, span := logger().Tracer("BlockServer").Start(c.Request.Context(), "BlockServer.getTransactionInfo")
	defer span.End()

	startTime := time.Now().UTC()
	txHash := c.Param("hash")
	span.SetAttributes(
		attribute.String("client_ip", c.ClientIP()),
		attribute.String("method", c.Request.Method),
		attribute.String("path", c.Request.URL.Path),
		attribute.String("tx_hash", txHash),
	)

	logger().Info(spanCtx, "Getting transaction info",
		ion.String("tx_hash", txHash),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", FILENAME),
		ion.String("topic", TOPIC),
		ion.String("function", "BlockServer.getTransactionInfo"))

	_, cancel := context.WithTimeout(spanCtx, 15*time.Second)
	defer cancel()

	block, err := DB_OPs.GetTransactionBlock(spanCtx, nil, txHash)
	if err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "transaction_not_found"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(spanCtx, "Transaction not found",
			err,
			ion.String("tx_hash", txHash),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", FILENAME),
			ion.String("topic", TOPIC),
			ion.String("function", "BlockServer.getTransactionInfo"))
		c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("transaction not found: %v", err)})
		return
	}

	// Find the specific transaction
	var foundTx *config.Transaction
	for _, tx := range block.Transactions {
		if tx.Hash == common.HexToHash(txHash) {
			foundTx = &tx
			break
		}
	}

	if foundTx == nil {
		span.RecordError(errors.New("transaction found in block but details missing"))
		span.SetAttributes(attribute.String("status", "transaction_details_missing"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(spanCtx, "Transaction found in block but details missing",
			fmt.Errorf("transaction found in block but details missing"),
			ion.String("tx_hash", txHash),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", FILENAME),
			ion.String("topic", TOPIC),
			ion.String("function", "BlockServer.getTransactionInfo"))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "transaction found in block but details missing"})
		return
	}

	// PR #160 review, Task 3 (follow-up): same class as alerts #3-#7,
	// unflagged here — telemetry-only, so clamp rather than error.
	blockNumberAttr := int64(block.BlockNumber)
	if block.BlockNumber > math.MaxInt64 {
		blockNumberAttr = math.MaxInt64
	}

	span.SetAttributes(
		attribute.Int64("block_number", blockNumberAttr),
		attribute.String("block_hash", block.BlockHash.Hex()),
	)

	duration := time.Since(startTime).Seconds()
	span.SetAttributes(attribute.Float64("duration", duration), attribute.String("status", "success"))
	logger().Info(spanCtx, "Transaction info retrieved successfully",
		ion.String("tx_hash", txHash),
		ion.Int64("block_number", blockNumberAttr),
		ion.String("block_hash", block.BlockHash.Hex()),
		ion.Float64("duration", duration),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", FILENAME),
		ion.String("topic", TOPIC),
		ion.String("function", "BlockServer.getTransactionInfo"))

	// Return transaction with block details
	c.JSON(http.StatusOK, gin.H{
		"transaction":  foundTx,
		"block_number": block.BlockNumber,
		"block_hash":   block.BlockHash.Hex(),
		"timestamp":    block.Timestamp,
		"confirmed":    true,
	})
}

// getLatestBlock returns information about the latest block
func getLatestBlock(c *gin.Context) {
	// Record trace span and close it
	spanCtx, span := logger().Tracer("BlockServer").Start(c.Request.Context(), "BlockServer.getLatestBlock")
	defer span.End()

	startTime := time.Now().UTC()
	span.SetAttributes(
		attribute.String("client_ip", c.ClientIP()),
		attribute.String("method", c.Request.Method),
		attribute.String("path", c.Request.URL.Path),
	)

	logger().Info(spanCtx, "Getting latest block",
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", FILENAME),
		ion.String("topic", BLOCKTOPIC),
		ion.String("function", "BlockServer.getLatestBlock"))

	_, cancel := context.WithTimeout(spanCtx, 15*time.Second)
	defer cancel()

	// D-858 review B7: this endpoint MUST report the data-complete tip, not
	// MAX(block_number). The orchestrator polls /api/latest-block to compute the next
	// height (see internal/proposalguard header), and the three D-858 gates now read
	// GetLatestDataCompleteBlock. After a store failure at height N the skeleton
	// blocks row advances MAX to N while the data-complete marker holds N-1; returning
	// MAX here would make the orchestrator propose N+1 (skipping the failed N) and
	// every validator reject it as non-contiguous — the exact divergence this PR
	// fixes. Reading the data-complete tip keeps all four readers in agreement and
	// also avoids serving a skeleton (txless) block body below.
	latestBlockNumber, err := DB_OPs.GetLatestDataCompleteBlock()
	if err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "get_latest_failed"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(spanCtx, "Failed to get latest block number",
			err,
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", FILENAME),
			ion.String("topic", BLOCKTOPIC),
			ion.String("function", "BlockServer.getLatestBlock"))
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to get latest block: %v", err)})
		return
	}

	if latestBlockNumber == 0 {
		span.SetAttributes(attribute.String("status", "no_blocks"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		logger().Info(spanCtx, "No blocks in chain yet",
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", FILENAME),
			ion.String("topic", BLOCKTOPIC),
			ion.String("function", "BlockServer.getLatestBlock"))
		c.JSON(http.StatusOK, gin.H{"message": "no blocks in the chain yet"})
		return
	}

	// CodeQL go/incorrect-integer-conversion: latestBlockNumber (uint64, from
	// GetLatestDataCompleteBlock) narrowed to int64 unchecked at 3 log/span
	// sites below — telemetry-only. Gate the conversion behind the bound
	// check once and reuse, instead of repeating an unguarded cast per site.
	var latestBlockNumberAttr int64
	if latestBlockNumber > math.MaxInt64 {
		latestBlockNumberAttr = math.MaxInt64
	} else {
		latestBlockNumberAttr = int64(latestBlockNumber)
	}

	span.SetAttributes(attribute.Int64("latest_block_number", latestBlockNumberAttr))

	block, err := DB_OPs.GetZKBlockByNumber(nil, latestBlockNumber)
	if err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "get_block_data_failed"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(spanCtx, "Failed to get latest block data",
			err,
			ion.Int64("latest_block_number", latestBlockNumberAttr),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", FILENAME),
			ion.String("topic", BLOCKTOPIC),
			ion.String("function", "BlockServer.getLatestBlock"))
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to get latest block data: %v", err)})
		return
	}

	duration := time.Since(startTime).Seconds()
	span.SetAttributes(attribute.Float64("duration", duration), attribute.String("status", "success"))
	logger().Info(spanCtx, "Latest block lookup successful",
		ion.Int64("latest_block_number", latestBlockNumberAttr),
		ion.String("block_hash", block.BlockHash.Hex()),
		ion.Float64("duration", duration),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", FILENAME),
		ion.String("topic", BLOCKTOPIC),
		ion.String("function", "BlockServer.getLatestBlock"))

	c.JSON(http.StatusOK, block)
}

// receiveL1Commit is called by the orchestrator after commitRollup is mined on L1.
// It updates the local block record with L1 finality data and broadcasts to peers.
// Apply logic is shared with the gossip receivers via the l1finality package —
// see that package's doc comment for why.
func receiveL1Commit(c *gin.Context) {
	spanCtx, span := logger().Tracer("BlockServer").Start(c.Request.Context(), "BlockServer.receiveL1Commit")
	defer span.End()

	var payload l1finality.CommitPayload
	if err := c.ShouldBindJSON(&payload); err != nil {
		logger().Error(spanCtx, "Invalid l1-commit payload", err,
			ion.String("function", "BlockServer.receiveL1Commit"))
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("invalid payload: %v", err)})
		return
	}

	if err := payload.Validate(); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	span.SetAttributes(
		attribute.Int64("block_number", int64(payload.BlockNumber)),
		attribute.String("l1_tx_hash", payload.L1TxHash),
		attribute.Int64("l1_block_number", int64(payload.L1BlockNumber)),
	)

	ctx, cancel := context.WithTimeout(spanCtx, 15*time.Second)
	defer cancel()

	conn, err := DB_OPs.GetMainDBConnectionandPutBack(ctx)
	if err != nil {
		logger().Error(spanCtx, "DB connection failed", err,
			ion.String("function", "BlockServer.receiveL1Commit"))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "db connection failed"})
		return
	}

	found, err := l1finality.ApplyCommit(conn, payload)
	if err != nil {
		// S3: a regressing (replay/rollback) commit is rejected fail-closed.
		status := http.StatusInternalServerError
		if errors.Is(err, l1finality.ErrL1Regression) {
			status = http.StatusConflict
		}
		logger().Error(spanCtx, "Failed to update block with L1 finality", err,
			ion.Int64("block_number", int64(payload.BlockNumber)),
			ion.String("function", "BlockServer.receiveL1Commit"))
		c.JSON(status, gin.H{"error": fmt.Sprintf("failed to update block: %v", err)})
		return
	}
	if !found {
		logger().Error(spanCtx, "Block not found", nil,
			ion.Int64("block_number", int64(payload.BlockNumber)),
			ion.String("function", "BlockServer.receiveL1Commit"))
		c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("block %d not found", payload.BlockNumber)})
		return
	}

	logger().Info(spanCtx, "L1 finality stored",
		ion.Int64("block_number", int64(payload.BlockNumber)),
		ion.String("l1_tx_hash", payload.L1TxHash),
		ion.Int64("l1_block_number", int64(payload.L1BlockNumber)),
		ion.String("function", "BlockServer.receiveL1Commit"))

	// Update in-memory cache so gETH facade can skip the backwards scan.
	if cur := latestL1CommitCache.Load(); payload.BlockNumber > cur {
		latestL1CommitCache.Store(payload.BlockNumber)
	}

	// Broadcast to peers via gossip so all nodes update their copy.
	if gps := getPublishGPS(); gps != nil {
		logger().Info(spanCtx, "Broadcasting L1 commit to peers",
			ion.Int64("block_number", int64(payload.BlockNumber)),
			ion.String("l1_tx_hash", payload.L1TxHash),
			ion.String("gps_host", gps.Host.ID().String()),
			ion.String("function", "BlockServer.receiveL1Commit"))
		msgJSON, marshalErr := json.Marshal(payload)
		if marshalErr != nil {
			logger().Error(spanCtx, "Failed to marshal L1 commit for broadcast", marshalErr,
				ion.Int64("block_number", int64(payload.BlockNumber)),
				ion.String("function", "BlockServer.receiveL1Commit"))
		} else {
			msg := &PubSubMessages.Message{
				// Sender must be a valid peer.ID: an empty one marshals to "" and
				// receivers fail unmarshalling with "invalid cid: cid too short".
				Sender:  gps.Host.ID(),
				Message: string(msgJSON),
				ACK:     PubSubMessages.NewACKBuilder().True_ACK_Message(gps.Host.ID(), config.Type_L1Commit),
			}
			if pubErr := Publisher.Publish(spanCtx, gps, config.PubSub_L1CommitChannel, msg, nil); pubErr != nil {
				logger().Warn(spanCtx, "Failed to broadcast L1 commit to peers (non-fatal)",
					ion.String("error", pubErr.Error()),
					ion.String("function", "BlockServer.receiveL1Commit"))
			}
		}
	} else {
		logger().Warn(spanCtx, "No GPS instance available — broadcast skipped",
			ion.Int64("block_number", int64(payload.BlockNumber)),
			ion.String("function", "BlockServer.receiveL1Commit"))
	}

	c.JSON(http.StatusOK, gin.H{
		"status":          "ok",
		"block_number":    payload.BlockNumber,
		"l1_tx_hash":      payload.L1TxHash,
		"l1_block_number": payload.L1BlockNumber,
	})
}

// receiveL1CommitRange handles a batched L1 commit covering start_block..end_block
// (bounded by l1finality.MaxRangeSpan). All blocks in the range share the same L1
// tx hash. After updating all local records, ONE gossip broadcast is sent so peers
// apply the range atomically. Apply logic is shared via the l1finality package.
func receiveL1CommitRange(c *gin.Context) {
	spanCtx, span := logger().Tracer("BlockServer").Start(c.Request.Context(), "BlockServer.receiveL1CommitRange")
	defer span.End()

	var payload l1finality.RangePayload
	if err := c.ShouldBindJSON(&payload); err != nil {
		logger().Error(spanCtx, "Invalid l1-commit-range payload", err,
			ion.String("function", "BlockServer.receiveL1CommitRange"))
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("invalid payload: %v", err)})
		return
	}

	if err := payload.Validate(); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	span.SetAttributes(
		attribute.Int64("start_block", int64(payload.StartBlock)),
		attribute.Int64("end_block", int64(payload.EndBlock)),
		attribute.String("l1_tx_hash", payload.L1TxHash),
	)

	ctx, cancel := context.WithTimeout(spanCtx, 30*time.Second)
	defer cancel()

	conn, err := DB_OPs.GetMainDBConnectionandPutBack(ctx)
	if err != nil {
		logger().Error(spanCtx, "DB connection failed", err,
			ion.String("function", "BlockServer.receiveL1CommitRange"))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "db connection failed"})
		return
	}

	updated, skipped, applyErr := l1finality.ApplyRange(conn, payload)
	if applyErr != nil {
		// S3: a regressing (replay/rollback) range is rejected fail-closed.
		status := http.StatusInternalServerError
		if errors.Is(applyErr, l1finality.ErrL1Regression) {
			status = http.StatusConflict
		}
		logger().Error(spanCtx, "L1 range finality rejected", applyErr,
			ion.Int64("start_block", int64(payload.StartBlock)),
			ion.Int64("end_block", int64(payload.EndBlock)),
			ion.String("function", "BlockServer.receiveL1CommitRange"))
		c.JSON(status, gin.H{"error": applyErr.Error()})
		return
	}

	logger().Info(spanCtx, "L1 range finality stored",
		ion.Int64("start_block", int64(payload.StartBlock)),
		ion.Int64("end_block", int64(payload.EndBlock)),
		ion.String("l1_tx_hash", payload.L1TxHash),
		ion.Int64("updated", int64(updated)),
		ion.Int64("skipped", int64(skipped)),
		ion.String("function", "BlockServer.receiveL1CommitRange"))

	// Update in-memory cache to the end of the committed range.
	if cur := latestL1CommitCache.Load(); payload.EndBlock > cur {
		latestL1CommitCache.Store(payload.EndBlock)
	}

	// ONE broadcast for the entire range — peers apply all blocks in a single message.
	if gps := getPublishGPS(); gps != nil {
		logger().Info(spanCtx, "Broadcasting L1 commit range to peers",
			ion.Int64("start_block", int64(payload.StartBlock)),
			ion.Int64("end_block", int64(payload.EndBlock)),
			ion.String("gps_host", gps.Host.ID().String()),
			ion.String("function", "BlockServer.receiveL1CommitRange"))
		msgJSON, marshalErr := json.Marshal(payload)
		if marshalErr != nil {
			logger().Error(spanCtx, "Failed to marshal L1 commit range for broadcast", marshalErr,
				ion.Int64("start_block", int64(payload.StartBlock)),
				ion.String("function", "BlockServer.receiveL1CommitRange"))
		} else {
			msg := &PubSubMessages.Message{
				// Sender must be a valid peer.ID (see receiveL1Commit).
				Sender:  gps.Host.ID(),
				Message: string(msgJSON),
				ACK:     PubSubMessages.NewACKBuilder().True_ACK_Message(gps.Host.ID(), config.Type_L1CommitRange),
			}
			if pubErr := Publisher.Publish(spanCtx, gps, config.PubSub_L1CommitChannel, msg, nil); pubErr != nil {
				logger().Warn(spanCtx, "Failed to broadcast L1 commit range to peers (non-fatal)",
					ion.String("error", pubErr.Error()),
					ion.String("function", "BlockServer.receiveL1CommitRange"))
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"status":          "ok",
		"start_block":     payload.StartBlock,
		"end_block":       payload.EndBlock,
		"l1_tx_hash":      payload.L1TxHash,
		"l1_block_number": payload.L1BlockNumber,
		"updated":         updated,
		"skipped":         skipped,
	})
}
