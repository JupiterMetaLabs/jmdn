package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"

	"gossipnode/internal/locking"
	"gossipnode/internal/roundlock"
	"gossipnode/internal/saferun"

	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"gossipnode/config/GRO"
	"gossipnode/shutdown"

	thebedb "github.com/JupiterMetaLabs/ThebeDB"
	"github.com/JupiterMetaLabs/ThebeDB/pkg/builder"
	thebeconfig "github.com/JupiterMetaLabs/ThebeDB/pkg/config"
	"github.com/JupiterMetaLabs/ThebeDB/pkg/kv"
	"github.com/JupiterMetaLabs/ThebeDB/pkg/profile"
	thebeSql "github.com/JupiterMetaLabs/ThebeDB/pkg/sql"
	orchestratorGlobal "github.com/JupiterMetaLabs/goroutine-orchestrator/manager/global"
	"github.com/JupiterMetaLabs/goroutine-orchestrator/manager/interfaces"
	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"

	MessagePassing "gossipnode/AVC/BuddyNodes/MessagePassing"
	MsgPassingService "gossipnode/AVC/BuddyNodes/MessagePassing/Service"
	Structs "gossipnode/AVC/BuddyNodes/MessagePassing/Structs"
	"gossipnode/Block"
	"gossipnode/CA/tlsca"
	cli "gossipnode/CLI"
	"gossipnode/DB_OPs"
	NodeInfo "gossipnode/DB_OPs/Nodeinfo"
	"gossipnode/DB_OPs/backend"
	"gossipnode/DB_OPs/cassata"
	"gossipnode/DB_OPs/contractDB"
	"gossipnode/DB_OPs/logstore"
	"gossipnode/DB_OPs/thebegateway"
	"gossipnode/DB_OPs/thebeprofile"
	"gossipnode/DID"
	"gossipnode/FastsyncV2"
	"gossipnode/Pubsub"
	"gossipnode/Security"
	"gossipnode/Sequencer"
	"gossipnode/SmartContract"
	"gossipnode/SmartContract/evmexec"
	"gossipnode/Vote"
	"gossipnode/blockgossip"
	"gossipnode/config"
	"gossipnode/config/settings"
	"gossipnode/config/version"
	"gossipnode/consensushash"
	"gossipnode/explorer"
	"gossipnode/gETH"
	"gossipnode/gETH/Facade/Service"
	"gossipnode/gETH/Facade/rpc"
	"gossipnode/helper"
	"gossipnode/internal/sequencerid"
	"gossipnode/internal/syncmonitor"
	"gossipnode/messaging"
	"gossipnode/messaging/directMSG"
	"gossipnode/metrics"
	"gossipnode/node"
	"gossipnode/pkg/diskguard"
	"gossipnode/profiler"
	"gossipnode/seednode"
	seedcommittee "gossipnode/seednode/committee"
	"gossipnode/thebesync"

	ion "github.com/JupiterMetaLabs/ion"
	"github.com/redis/go-redis/v9"

	"github.com/libp2p/go-libp2p/core/host"
	_ "github.com/mattn/go-sqlite3"
	"github.com/rs/zerolog/log"
	"go.uber.org/zap"
)

// exitStoreDiverged is the exit code for a store that thebedb.New refuses as
// diverged (thebedb.ErrDiverged). The systemd unit lists it in
// RestartPreventExitStatus (Scripts/install_services.sh): a restart cannot
// fix the store, so systemd leaves the node stopped for a rebuild. 65 is
// EX_DATAERR in sysexits.h.
const exitStoreDiverged = 65

var (
	MainAM interfaces.AppGoroutineManagerInterface
	MainLM interfaces.LocalGoroutineManagerInterface
)

var groTrackingEnabled bool

func shouldEnableGROTracking(grotrack bool, metricsEnabled bool) bool {
	if !grotrack {
		return false
	}
	if !metricsEnabled {
		return false
	}
	return true
}

func goMaybeTracked(
	localMgr interfaces.LocalGoroutineManagerInterface,
	appName string,
	localName string,
	threadName string,
	fn func(ctx context.Context) error,
	opts ...interfaces.GoroutineOption,
) error {
	if localMgr == nil {
		return fmt.Errorf("local manager is nil (thread=%s)", threadName)
	}
	if groTrackingEnabled {
		return metrics.GoTracked(localMgr, appName, localName, threadName, fn, opts...)
	}
	return localMgr.Go(threadName, fn, opts...)
}

// Global variables for easier access
var (
	// legacyFastsyncServer retains the FastsyncV2 /fastsync/v1 serving engine when
	// serve_legacy=true (sequencer only), keeping its stream handlers alive.
	// Write-only by design (held for lifetime, never read).
	legacyFastsyncServer *FastsyncV2.FastsyncV2 //nolint:unused // retained on purpose, see comment
)

// Global connection pools
var (
	cas *cassata.Cassata
)

func initGlobalGRO() {
	// This is the creation an setting of the global GRO manager
	GRO.InitGlobal()

	// Ensure global manager is initialized before we mutate metadata.
	if _, err := GRO.GlobalGRO.Init(); err != nil {
		if logger := mainLogger(); logger != nil {
			logger.Error(context.Background(), "Failed to initialize global GRO manager", err)
		}
		os.Exit(1)
	}

	// Set the global shutdown timeout to 10 seconds.
	if _, err := GRO.GlobalGRO.UpdateMetadata(
		orchestratorGlobal.SET_SHUTDOWN_TIMEOUT,
		10*time.Second,
	); err != nil {
		if logger := mainLogger(); logger != nil {
			logger.Error(context.Background(), "Failed to set GRO shutdown timeout metadata", err)
		}
		os.Exit(1)
	}
}

func initAppandLocalGRO() {

	var err error
	// Also pull up new app manager - main for the main package
	err = GRO.EagerLoading()
	if err != nil {
		if logger := mainLogger(); logger != nil {
			logger.Error(context.Background(), "Failed to eager load GRO", err)
		}
		os.Exit(1)
	}

	MainAM = GRO.GetApp(GRO.MainAM)

	MainLM, err = MainAM.NewLocalManager(GRO.MainLM)
	if err != nil {
		if logger := mainLogger(); logger != nil {
			logger.Error(context.Background(), "Failed to create local manager", err)
		}
		os.Exit(1)
	}
}

// stopEarly derives a context from ctx that the shutdown's early phase cancels
// (before GRO's shutdown and long before ThebeDB closes), and returns it with
// a function the caller must call once serving has returned. The early closer
// cancels the context and waits for that call, so the RPC server's graceful
// Shutdown (in-flight requests allowed to finish) completes before the rest
// of the node winds down. Without it the servers stopped only when GRO
// cancelled them, and nothing waited for them.
func stopEarly(ctx context.Context, name string) (context.Context, func()) {
	sctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	var once sync.Once
	served := func() { once.Do(func() { close(done) }) }
	shutdown.RegisterEarly(name, 3*time.Second, func() error {
		cancel()
		<-done
		return nil
	})
	return sctx, served
}

func StartFacadeServer(bindAddr string, port int, debugBindAddr string, debugPort int, chainID int, smartRPC int, mon *syncmonitor.Monitor) {
	if MainLM == nil {
		if logger := mainLogger(); logger != nil {
			logger.Error(context.Background(), "MainLM not initialized. Call initAppandLocalGRO() first", nil)
		}
		os.Exit(1)
	}

	if err := goMaybeTracked(MainLM, GRO.MainAM, GRO.MainLM, GRO.FacadeThread, func(ctx context.Context) error {
		if logger := mainLogger(); logger != nil {
			logger.Info(ctx, "Starting facade server")
		}

		handler := rpc.NewHandlers(Service.NewService(chainID, smartRPC))
		httpServer := rpc.NewHTTPServer(handler)
		if cas != nil {
			httpServer = httpServer.WithCassata(cas)
		}
		if mon != nil {
			httpServer.WithSyncMonitor(mon)
		}

		if debugPort > 0 {
			debugAddr := fmt.Sprintf("%s:%d", debugBindAddr, debugPort)
			go func() {
				dctx, served := stopEarly(ctx, "facade debug rpc")
				defer served()
				if err := httpServer.ServeDebugWithContext(dctx, debugAddr); err != nil {
					if logger := mainLogger(); logger != nil {
						logger.Error(ctx, "Facade debug server stopped", err, ion.String("addr", debugAddr))
					}
				}
			}()
		}

		addr := fmt.Sprintf("%s:%d", bindAddr, port)
		sctx, served := stopEarly(ctx, "facade rpc")
		defer served()
		if err := httpServer.ServeWithContext(sctx, addr); err != nil {
			if logger := mainLogger(); logger != nil {
				logger.Error(ctx, "Facade server stopped", err, ion.String("addr", addr))
			}
			return fmt.Errorf("facade server failed: %w", err)
		}
		return nil
	}); err != nil {
		if logger := mainLogger(); logger != nil {
			logger.Error(context.Background(), "Failed to start GRO goroutine", err, ion.String("thread", GRO.FacadeThread))
		}
	}
}

func StartWSServer(bindAddr string, port int, chainID int, smartRPC int) {
	if err := goMaybeTracked(MainLM, GRO.MainAM, GRO.MainLM, GRO.WSServerThread, func(ctx context.Context) error {
		if logger := mainLogger(); logger != nil {
			logger.Info(ctx, "Starting WSServer")
		}
		// Get the Http Server
		HTTPServer := rpc.NewHandlers(Service.NewService(chainID, smartRPC))

		WSServer := rpc.NewWSServer(HTTPServer, Service.NewService(chainID, smartRPC))
		sctx, served := stopEarly(ctx, "ws rpc")
		defer served()
		if err := WSServer.ServeWithContext(sctx, fmt.Sprintf("%s:%d", bindAddr, port)); err != nil {
			if logger := mainLogger(); logger != nil {
				logger.Error(ctx, "Failed to start WSServer", err)
			}
			return fmt.Errorf("WSServer failed: %w", err)
		}
		return nil
	}); err != nil {
		if logger := mainLogger(); logger != nil {
			logger.Error(context.Background(), "Failed to start GRO goroutine", err, ion.String("thread", GRO.WSServerThread))
		}
	}
}

// formatTimestamp formats a time.Time as "DD-MM-YYYY HH:MM:SS" (readable format)
// Converts UTC time to local time before formatting
func formatTimestamp(t time.Time) string {
	// Convert UTC to local time
	localTime := t.Local()
	return localTime.Format("02-01-2006 15:04:05")
}

func maskDSN(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid>"
	}
	if u.User != nil {
		username := u.User.Username()
		if username != "" {
			u.User = url.UserPassword(username, "***")
		} else {
			u.User = url.UserPassword("***", "***")
		}
	}
	return u.String()
}

func maskRedisURL(raw string) string {
	return maskDSN(raw)
}

// runCommand executes a CLI command via gRPC to the running service
func runCommand(command string, args []string, grpcPort int) {
	// Special handling for version command - we want it to work even if node is offline
	if command == "version" {
		fmt.Println("Local Binary Version:")
		fmt.Println(version.String())
		fmt.Println("----------------------------------------")

		client, err := cli.NewClient(fmt.Sprintf("localhost:%d", grpcPort))
		if err == nil {
			defer client.Close()
			v, err := client.GetNodeVersion()
			if err == nil {
				fmt.Println("Remote Node Version (Running):")
				fmt.Printf("Tag: %s, Branch: %s, Commit: %s, Built: %s, Go: %s\n",
					v.GitTag, v.GitBranch, v.GitCommit, v.BuildTime, v.GoVersion)
			} else {
				// Connected but call failed
				fmt.Printf("Could not fetch remote version: %v\n", err)
			}
		} else {
			// Could not connect
			fmt.Println("Could not connect to running node (Offline?).")
		}
		os.Exit(0)
	}

	client, err := cli.NewClient(fmt.Sprintf("localhost:%d", grpcPort))
	if err != nil {
		fmt.Printf("Error connecting to gRPC server: %v\n", err)
		fmt.Println("Make sure the service is running.")
		os.Exit(1)
	}
	defer client.Close()

	switch command {

	case "help":
		fmt.Println("\nAvailable CLI Commands:")
		fmt.Println("  listpeers, list     - List all managed peers")
		fmt.Println("  addrs                - Show node addresses")
		fmt.Println("  stats                - Show messaging statistics")
		fmt.Println("  dbstate              - Show database state")
		fmt.Println("  addpeer <addr>       - Add a peer")
		fmt.Println("  removepeer <id>      - Remove a peer")
		fmt.Println("  cleanpeers           - Clean offline peers")
		fmt.Println("  sendmsg <tgt> <msg>  - Send message")
		fmt.Println("  broadcast <msg>      - Broadcast message")
		fmt.Println("  getdid <did>         - Get DID document")
		fmt.Println("  propagatedid                      - (retired) an account is created by its first incoming transfer") //nolint:forbidigo // CLI output: retired-command notice for the operator.
		fmt.Println("  fastsync <peer>                   - Fast sync with peer (V2 Engine)")
		fmt.Println("  catchup <peer> [from_block]       - Catch up to chain tip; from_block defaults to auto-detect (localTip+1)")
		fmt.Println("  rebuildindex                      - (retired) tx-address index replaced by the ThebeDB SQL projection")
		fmt.Println("  rebuildrange <from> <to>          - (retired) see rebuildindex")
		fmt.Println("  txindexstatus                     - (retired) reports READY + chain head; lookups use the ThebeDB SQL projection")
		fmt.Println("  accountsync <peer>                - Sync missing accounts only (skip block sync)")
		fmt.Println("\nUsage: ./jmdn -cmd <command> [args...]")
		fmt.Println("\nNote: Some interactive commands (mempoolStats, seednodeStats, etc.)")
		fmt.Println("are only available in interactive mode.")

	case "listpeers", "list":
		peers, err := client.ListPeers()
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("\nPeers (%d):\n", len(peers.Peers))
		for _, peer := range peers.Peers {
			status := "OFFLINE"
			if peer.IsAlive {
				status = "ONLINE"
			}
			fmt.Printf("  %s - %s [%s] Last: %s\n",
				peer.Id, peer.Multiaddr, status, peer.LastSeen)
		}

	case "addrs":
		addrs, err := client.ReturnAddrs()
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("\nNode Addresses:\n")
		for _, addr := range addrs.Peers {
			fmt.Printf("  %s\n", addr)
		}

	case "stats":
		stats, err := client.GetMessageStats()
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("\nMessaging Statistics:\n")
		fmt.Printf("  Sent:     %d\n", stats.MessagesSent)
		fmt.Printf("  Received: %d\n", stats.MessagesReceived)
		fmt.Printf("  Failed:   %d\n", stats.MessagesFailed)

	case "dbstate":
		state, err := client.GetDatabaseState()
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("\nDatabase State:\n")
		fmt.Printf("  Main DB TxID:     %d\n", state.MainDb.TxId)
		fmt.Printf("  Accounts DB TxID: %d\n", state.AccountsDb.TxId)

	case "addpeer":
		if len(args) < 1 {
			fmt.Println("Usage: jmdn -cmd addpeer <peer_multiaddr>")
			os.Exit(1)
		}
		resp, err := client.AddPeer(args[0])
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Result: %s\n", resp.Message)

	case "removepeer":
		if len(args) < 1 {
			fmt.Println("Usage: jmdn -cmd removepeer <peer_id>")
			os.Exit(1)
		}
		resp, err := client.RemovePeer(args[0])
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Result: %s\n", resp.Message)

	case "cleanpeers":
		resp, err := client.CleanPeers()
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Cleaned %d peers\n", resp.CleanedCount)

	case "sendmsg":
		if len(args) < 2 {
			fmt.Println("Usage: jmdn -cmd sendmsg <target> <message>")
			os.Exit(1)
		}
		resp, err := client.SendMessage(args[0], strings.Join(args[1:], " "))
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Result: %s\n", resp.Message)

	case "broadcast":
		if len(args) < 1 {
			fmt.Println("Usage: jmdn -cmd broadcast <message>")
			os.Exit(1)
		}
		resp, err := client.BroadcastMessage(strings.Join(args, " "))
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Result: %s\n", resp.Message)

	case "getdid":
		if len(args) < 1 {
			fmt.Println("Usage: jmdn -cmd getdid <did>")
			os.Exit(1)
		}
		doc, err := client.GetDID(args[0])
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("\nDID Document:\n")
		fmt.Printf("  DID:       %s\n", doc.Did)
		fmt.Printf("  PublicKey: %s\n", doc.PublicKey)
		fmt.Printf("  Balance:   %s\n", doc.Balance)

		// Format CreatedAt timestamp as DD-MM-YYYY HH:MM:SS
		if doc.CreatedAt != nil {
			createdAt := doc.CreatedAt.AsTime()
			fmt.Printf("  CreatedAt: %s\n", formatTimestamp(createdAt))
		}

		// Format UpdatedAt timestamp as DD-MM-YYYY HH:MM:SS
		if doc.UpdatedAt != nil {
			updatedAt := doc.UpdatedAt.AsTime()
			fmt.Printf("  UpdatedAt: %s\n", formatTimestamp(updatedAt))
		}

	case "propagatedid":
		fmt.Println("propagatedid is retired: an account is created by its first incoming transfer") //nolint:forbidigo // CLI output: retired-command notice for the operator.
		os.Exit(1)
	case "fastsync", "fastsyncv2", "firstsync":
		if len(args) < 1 {
			fmt.Println("Usage: jmdn -cmd fastsync <peer_multiaddr>")
			os.Exit(1)
		}
		fmt.Println("Starting FastSync (V2 Engine)...")
		stats, err := client.FastSyncV2(args[0])
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			os.Exit(1)
		}
		if stats == nil {
			fmt.Println("FastSync returned no stats. The target peer may be unreachable.")
			os.Exit(1)
		}
		if stats.Error != "" {
			fmt.Printf("FastSync failed: %s\n", stats.Error)
			os.Exit(1)
		}
		fmt.Printf("Sync completed in %ds\n", stats.TimeTaken)
		if stats.MainState == nil {
			fmt.Println("  Main DB TxID: unavailable")
		} else {
			fmt.Printf("  Main DB TxID: %d\n", stats.MainState.TxId)
		}
		if stats.AccountsState == nil {
			fmt.Println("  Accounts DB TxID: unavailable")
		} else {
			fmt.Printf("  Accounts DB TxID: %d\n", stats.AccountsState.TxId)
		}

	case "catchup":
		if len(args) < 1 {
			fmt.Println("Usage: jmdn -cmd catchup <peer_multiaddr> [from_block]")
			fmt.Println("  from_block defaults to 0 (auto-detect from local DB tip)")
			os.Exit(1)
		}
		var fromBlock uint64
		if len(args) >= 2 {
			var err error
			fromBlock, err = strconv.ParseUint(args[1], 10, 64)
			if err != nil {
				fmt.Printf("Invalid from_block %q: %v\n", args[1], err)
				os.Exit(1)
			}
		}
		fmt.Printf("Starting CatchUpSync (from_block=%d)...\n", fromBlock)
		stats, err := client.CatchUpSync(args[0], fromBlock)
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			os.Exit(1)
		}
		if stats != nil && stats.Error != "" {
			fmt.Printf("CatchUpSync failed: %s\n", stats.Error)
			os.Exit(1)
		}
		if stats != nil {
			fmt.Printf("CatchUpSync completed in %ds\n", stats.TimeTaken)
		}

	case "rebuildindex":
		fmt.Println("Rebuilding tx-address index from genesis (this may take a while)...")
		resp, err := client.RebuildTxIndex()
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			os.Exit(1)
		}
		if resp.Error != "" {
			fmt.Printf("RebuildIndex failed: %s\n", resp.Error)
			os.Exit(1)
		}
		fmt.Printf("RebuildIndex complete in %v\n", time.Duration(resp.TimeTakenMs)*time.Millisecond)

	case "rebuildrange":
		if len(args) != 2 {
			fmt.Println("Usage: jmdn -cmd rebuildrange <from_block> <to_block>")
			os.Exit(1)
		}
		from, err := strconv.ParseUint(args[0], 10, 64)
		if err != nil {
			fmt.Printf("Invalid from_block %q: %v\n", args[0], err)
			os.Exit(1)
		}
		to, err := strconv.ParseUint(args[1], 10, 64)
		if err != nil {
			fmt.Printf("Invalid to_block %q: %v\n", args[1], err)
			os.Exit(1)
		}
		fmt.Printf("Re-indexing blocks [%d..%d]...\n", from, to)
		resp, err := client.RebuildTxIndexRange(from, to)
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			os.Exit(1)
		}
		if resp.Error != "" {
			fmt.Printf("RebuildRange failed: %s\n", resp.Error)
			os.Exit(1)
		}
		fmt.Printf("RebuildRange [%d..%d] complete in %v\n", from, to, time.Duration(resp.TimeTakenMs)*time.Millisecond)

	case "txindexstatus":
		resp, err := client.GetTxIndexStatus()
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			os.Exit(1)
		}
		if resp.Error != "" {
			fmt.Printf("txindex status: %s\n", resp.Error)
			os.Exit(1)
		}
		state := "SYNCING (catchup in progress)"
		if resp.Ready {
			state = "READY"
		}
		fmt.Printf("txindex status: %s — chain head: %d\n", state, resp.LastIndexedBlock)

	case "accountsync":
		if len(args) < 1 {
			fmt.Println("Usage: jmdn -cmd accountsync <peer_multiaddr>")
			os.Exit(1)
		}
		fmt.Println("Starting AccountSync (accounts only, no block sync)...")
		stats, err := client.AccountSync(args[0])
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			os.Exit(1)
		}
		if stats.Error != "" {
			fmt.Printf("AccountSync failed: %s\n", stats.Error)
			os.Exit(1)
		}
		fmt.Printf("AccountSync completed in %ds\n", stats.TimeTaken)
		if stats.AccountsState != nil {
			fmt.Printf("  Accounts DB TxID: %d\n", stats.AccountsState.TxId)
		}

	case "ygg":
		if len(args) < 2 {
			fmt.Println("Usage: jmdn -cmd ygg <target> <message>")
			os.Exit(1)
		}
		resp, err := client.SendYggdrasilMessage(args[0], strings.Join(args[1:], " "))
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Result: %s\n", resp.Message)

	default:
		fmt.Printf("Unknown command: %s\n", command)
		fmt.Println("\nAvailable commands:")
		fmt.Println("  help                 - Show this help message")
		fmt.Println("  listpeers, list      - List all managed peers")
		fmt.Println("  addrs                - Show node addresses")
		fmt.Println("  stats                - Show messaging statistics")
		fmt.Println("  dbstate              - Show database state")
		fmt.Println("  addpeer <addr>       - Add a peer")
		fmt.Println("  removepeer <id>     - Remove a peer")
		fmt.Println("  cleanpeers          - Clean offline peers")
		fmt.Println("  sendmsg <tgt> <msg>  - Send message via libp2p")
		fmt.Println("  ygg <tgt> <msg>      - Send message via Yggdrasil")
		fmt.Println("  broadcast <msg>      - Broadcast message")
		fmt.Println("  getdid <did>         - Get DID document")
		fmt.Println("  fastsync <peer>                   - Fast sync with peer (V2 Engine)")
		fmt.Println("  catchup <peer> [from_block]       - Catch up to chain tip; from_block defaults to auto-detect (localTip+1)")
		fmt.Println("  rebuildindex                      - (retired) tx-address index replaced by the ThebeDB SQL projection")
		fmt.Println("  rebuildrange <from> <to>          - (retired) see rebuildindex")
		fmt.Println("  txindexstatus                     - (retired) reports READY + chain head; lookups use the ThebeDB SQL projection")
		fmt.Println("  accountsync <peer>                - Sync missing accounts only (skip block sync)")
		os.Exit(1)
	}
}

func StartAPIServer(ctx context.Context, address string) error {
	// Create Explorer API server
	server, err := explorer.NewExplorerServer()
	if err != nil {
		return fmt.Errorf("failed to create Explorer API server: %w", err)
	}

	if err := goMaybeTracked(MainLM, GRO.MainAM, GRO.MainLM, GRO.BlockPollerThread, func(ctx context.Context) error {
		explorer.StartBlockPoller(ctx, server, 7*time.Second)
		return nil
	}); err != nil {
		if logger := mainLogger(); logger != nil {
			logger.Error(context.Background(), "Failed to start GRO goroutine", err, ion.String("thread", GRO.BlockPollerThread))
		}
	}

	if logger := mainLogger(); logger != nil {
		logger.Info(context.Background(), "Starting Explorer API server", ion.String("address", address))
	}
	return server.StartWithContext(ctx, address)
}

// Update this function:
func startDIDServer(ctx context.Context, h host.Host, address string) error {
	mainLogger().Info(context.Background(), "DID propagation initialized successfully")
	return DID.StartDIDServerWithContext(ctx, h, address, nil)
}

// initYggdrasilMessaging initializes the Yggdrasil messaging system
func initYggdrasilMessaging(ctx context.Context) {
	directMSG.StartYggdrasilListener(ctx)
	// Assign yggdraisl address to the config.Yggdrasil_Address

	fmt.Println(config.ColorGreen+"Yggdrasil messaging service started on port:"+config.ColorReset, directMSG.YggdrasilPort)
}

// slotStoreRecoveryGetTip reads this node's own latest LOCALLY committed
// block, for messaging.RecoverSlotStoreAtStartup / EnsureSlotStoreRecovered
// (docs/COMMITTEE-SNAPSHOT-FREEZE-TODO.md item 8 — the slot-restart
// fail-closed fix). Requires ThebeDB (DB_OPs.SetGlobalHandle already called
// by the caller) — see the cfg.Thebe.Enabled branch at this function's call
// site for the legacy-DB fallback.
//
// Returns messaging.ErrNoCommittedBlock (wrapped) when this node's local
// chain has no committed block at all — surfaced as sql.ErrNoRows from the
// underlying SQL MAX(block_number) lookup (DB_OPs/thebegateway/reader.go's
// sqlGetLatestBlock) and identified by errors.Is, which %w-wrapping preserves
// through every layer between here and that query (backend -> cache decorator
// -> DB_OPs shim). That is a legitimate state (true network genesis, or a
// brand-new/not-yet-synced node), never treated as a read failure. Any other
// error is returned as-is, so the caller fails closed rather than guessing.
func slotStoreRecoveryGetTip() (*config.ZKBlock, error) {
	ctx := context.Background()
	height, err := DB_OPs.GetLatestBlockNumber(ctx, nil)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("slot recovery: %w", messaging.ErrNoCommittedBlock)
		}
		return nil, fmt.Errorf("slot recovery: reading latest local block number: %w", err)
	}
	blk, err := DB_OPs.GetZKBlockByNumber(nil, height)
	if err != nil {
		return nil, fmt.Errorf("slot recovery: reading locally committed block %d: %w", height, err)
	}
	return blk, nil
}

// initPubSub initializes the PubSub system for the node
func initPubSub(n *config.Node) (*Pubsub.StructGossipPubSub, error) {
	fmt.Println("Initializing PubSub system...")

	// NOTE: three places register a handler for config.BuddyNodesMessageProtocol
	// (node.NewNode, Pubsub.NewGossipPubSub via initPubSub, MessagePassing.NewBuddyNode)
	// and libp2p keeps only the latest one. Between boot and the first
	// NewBuddyNode call the custom gossip handler owns the protocol; afterwards
	// the buddy handler does, and gossip-format messages on it (the custom-gossip
	// fallback in Publisher.Publish, and the currently unused AVC/BFT adapter)
	// are dropped. Live votes use SubmitMessageProtocol and consensus pubsub uses
	// libp2p GossipSub topics, so neither depends on which handler wins. Route both
	// formats through one handler before relying on either path.
	// Create a protocol ID for PubSub (using the consensus channel name as protocol)
	pubSubProtocol := config.BuddyNodesMessageProtocol

	// Initialize the GossipPubSub instance
	gossipPubSub, err := Pubsub.NewGossipPubSub(n.Host, pubSubProtocol)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize GossipPubSub: %w", err)
	}

	fmt.Printf("✅ PubSub system initialized successfully for host: %s\n", n.Host.ID())
	fmt.Printf("📡 PubSub protocol: %s\n", pubSubProtocol)

	return gossipPubSub, nil
}

func main() {
	logger_ctx, logger_cancel := context.WithCancel(context.Background())
	defer logger_cancel()

	// Command-line flags for node configuration
	seedNodeURL := flag.String("seednode", "", "Seed node gRPC URL for peer registration (e.g., localhost:9090)")
	peerAlias := flag.String("alias", "", "Peer alias for registration with seed node")
	heartbeatInterval := flag.Int("heartbeat", 120, "Heartbeat interval in seconds (default: 300)")
	metricsPort := flag.String("metrics", "", "Port for Prometheus metrics (empty disables metrics server)")
	profilerPort := flag.String("profiler", "", "Port for Go profiler (pprof) (empty disables profiler server)")
	grotrack := flag.Bool("grotrack", false, "Track GRO goroutines in Prometheus/Grafana (requires -metrics)")
	enableYggdrasil := flag.Bool("ygg", true, "Enable Yggdrasil direct messaging (default: true)")
	apiPort := flag.Int("api", 0, "Run Explorer API on specified port (0 = disabled)")
	blockgen := flag.Int("blockgen", 0, "Run Block creator API on specified port (0 = disabled)")
	blockgRPC := flag.Int("blockgrpc", 0, "Run Block gRPC server on specified port (0 = disabled)")
	mempoolgRPC := flag.String("mempool", "localhost:15051", "Mempool gRPC server address")
	cliGRPC := flag.Int("cli", 15053, "CLI gRPC server address")
	DIDPort := flag.Int("did", 15052, "DID gRPC server port")
	gETHgRPC := flag.Int("geth", 15054, "gETH gRPC server address")
	gETHFacade := flag.Int("facade", 8545, "gETH Facade server address")
	gETHWSServer := flag.Int("ws", 8546, "gETH WSServer address")
	smartRPC := flag.Int("smart", 15056, "Smart Contract gRPC server address")
	chainID := flag.Int("chainID", 7000700, "Chain ID for the blockchain network")
	explorerAPIKey := flag.String("explorer-api-key", "", "Explorer API key")
	jwtSecret := flag.String("jwt-secret", "", "JWT secret")
	command := flag.String("cmd", "", "Execute a CLI command (e.g., listpeers, addrs, stats, dbstate)")
	versionFlag := flag.Bool("version", false, "Print version information and exit")

	// Parse flags
	flag.Parse()

	// Exit immediately if version flag is set, before ANY initialization
	// This prevents any side effects from package imports or init() functions
	if *versionFlag {
		fmt.Println(version.String())
		return
	}

	// ----------------------------------------------------
	// Load unified configuration (defaults + yaml + env)
	// ----------------------------------------------------
	cfg, cfgErr := settings.Load()
	if cfgErr != nil {
		fmt.Printf("Failed to load configuration: %v\n", cfgErr)
		os.Exit(1)
	}
	// consensus.flags.* / reputation.* from YAML. Must run before any consensus
	// component (and before ValidateProductionConsensusPosture) reads the
	// package-level flag variables. A SET legacy env var still wins.
	applyConsensusFlags(cfg)

	// Apply CLI flag overrides (only flags explicitly passed on command line)
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "seednode":
			cfg.Network.SeedNode = *seedNodeURL
		case "alias":
			cfg.Node.Alias = *peerAlias
		case "heartbeat":
			cfg.Network.HeartbeatInterval = *heartbeatInterval
		case "metrics":
			cfg.Ports.Metrics, _ = strconv.Atoi(*metricsPort)
		case "profiler":
			cfg.Ports.Profiler, _ = strconv.Atoi(*profilerPort)
		case "grotrack":
			cfg.Features.GROTrack = *grotrack
		case "ygg":
			cfg.Network.Yggdrasil = *enableYggdrasil
		case "api":
			cfg.Ports.API = *apiPort
		case "blockgen":
			cfg.Ports.BlockGen = *blockgen
		case "blockgrpc":
			cfg.Ports.BlockGRPC = *blockgRPC
		case "mempool":
			cfg.Network.Mempool = *mempoolgRPC
		case "cli":
			cfg.Ports.CLI = *cliGRPC
		case "did":
			cfg.Ports.DID = *DIDPort
		case "geth":
			cfg.Ports.Geth = *gETHgRPC
		case "facade":
			cfg.Ports.Facade = *gETHFacade
		case "ws":
			cfg.Ports.WS = *gETHWSServer
		case "smart":
			cfg.Ports.Smart = *smartRPC
		case "chainID":
			cfg.Network.ChainID = *chainID
		case "explorer-api-key":
			cfg.Security.ExplorerAPIKey = *explorerAPIKey
		case "jwt-secret":
			cfg.Security.JWTSecret = *jwtSecret
		}
	})

	// RE-RESOLVE TOKENS: CLI flags might have updated secrets (ExplorerAPIKey, JWTSecret).
	// We must refresh the token cache so GetResolvedToken() returns the correct values.
	cfg.Security.ResolveTokens()

	// SEC-03: security posture check. Warn loudly for every gatekeeper HTTP
	// service left unauthenticated on a public (non-loopback) bind; when
	// security.strict_posture is set, REFUSE to boot (fail closed).
	for _, v := range cfg.InsecurePublicServices() {
		// NEW-5: surface v.Reason so the remedy matches the ACTUAL violation.
		// "security.enabled=false" → enable security; "auth_type=none" → set
		// token/mtls; "public RPC with no rate limit" → set a rate limit (the RPC
		// is intentionally unauthenticated). The old hardcoded
		// message told operators to token-gate the JSON-RPC, which is wrong for the
		// rate-limit case.
		log.Warn().
			Str("service", v.Service).
			Str("bind", v.Bind).
			Str("reason", v.Reason).
			Msg("SEC-03: insecure gatekeeper service on a public bind — remediate per 'reason' (security.enabled=false → set security.enabled: true; auth_type=none → set auth_type token/mtls; no rate limit → set a rate limit), restrict the bind to loopback, or enable security.strict_posture to fail closed")
	}
	if err := cfg.ValidateEnvironment(); err != nil {
		fmt.Printf("Refusing to start: %v\n", err)
		os.Exit(1)
	}
	if !cfg.ProductionPosture() {
		log.Warn().
			Str("environment", cfg.Network.Environment).
			Int("chain_id", cfg.Network.ChainID).
			Msg("production safety locks are OFF (network.environment is not mainnet and security.strict_posture is false): fail-open consensus flags and unauthenticated public services are only warned about")
	}
	if err := cfg.ValidateSecurityPosture(); err != nil {
		fmt.Printf("Refusing to start: %v\n", err)
		os.Exit(1)
	}
	if cfg.DefaultDBCredentialInUse() {
		log.Warn().Msg("thebe.sql_dsn uses a publicly known default password — set a unique Postgres password")
	}
	if err := cfg.ValidateDBCredentials(); err != nil {
		fmt.Printf("Refusing to start: %v\n", err)
		os.Exit(1)
	}
	// Buddy staking rewards: the reward address is optional, but a NON-empty one
	// must be well-formed (a malformed address would be silently padded by
	// common.HexToAddress and could mis-credit rewards). Fail closed at boot.
	if err := cfg.ValidateRewardAddress(); err != nil {
		fmt.Printf("Refusing to start: %v\n", err)
		os.Exit(1)
	}
	// Push the validated reward address into the seednode package (which does not
	// import config/settings) so it is stamped onto — and signed into — the peer
	// record when this node registers with the seed. Empty = no reward claim.
	seednode.SetRewardAddress(cfg.Consensus.RewardAddress)
	// Reward-split safety has no boot-time flag coupling. On the gossip receive
	// path (messaging.validateRemoteBlock) checkFeeRecipients recomputes
	// FeeRecipients from the stored parent block's certificate and rejects a
	// mismatch; FeeRecipients is NOT part of the ConsensusHash preimage, so that
	// recompute is its only defence there. (D-40: the former JMDN_M2B_HASH gate
	// checked nothing and was removed.)

	// SEC-03 (consensus extension): in a production posture, REFUSE to boot if
	// any fail-open consensus hardening flag has been disabled. "Production" here
	// = strict_posture set OR mainnet environment. The flags default ON; this
	// only fires when an operator explicitly turned one off (e.g. via a
	// JMDN_* env var) on a production node. Fail-closed by design.
	productionPosture := messaging.IsProductionPosture()
	if err := messaging.ValidateProductionConsensusPosture(productionPosture); err != nil {
		fmt.Printf("Refusing to start: %v\n", err)
		os.Exit(1)
	}
	if w := messaging.PeriodCapWarning(); w != "" {
		fmt.Fprintf(os.Stderr, "WARNING: %s\n", w) //nolint:forbidigo // CLI output: boot warning printed before the logger is up, like the posture refusal above.
	}
	// Committee locking rule preconditions (messaging/locking_wiring.go).
	// W2 vote rules: 2/3 of the pool needs the pool voter set (vote_rules_v2.go).
	if err := Structs.ValidateVoteRulesV2Config(); err != nil {
		fmt.Printf("Refusing to start: %v\n", err) //nolint:forbidigo // CLI output: boot refusal printed before the logger is up, like the posture refusal above.
		os.Exit(1)
	}
	if err := messaging.ValidateLockingConfig(); err != nil {
		fmt.Printf("Refusing to start: %v\n", err) //nolint:forbidigo // CLI output: boot refusal printed before the logger is up, like the posture refusal above.
		os.Exit(1)
	}
	// W1: chain-anchored committee pool preconditions (committee_anchor.go).
	if err := messaging.ValidateCommitteeAnchorConfig(); err != nil {
		fmt.Printf("Refusing to start: %v\n", err)
		os.Exit(1)
	}
	// W2: seed v2 pi preconditions (committee_pi.go).
	if err := messaging.ValidateSeedV2Config(); err != nil {
		fmt.Printf("Refusing to start: %v\n", err) //nolint:forbidigo // CLI output: boot refusal printed before the logger is up, like the posture refusal above.
		os.Exit(1)
	}
	if line := messaging.SeedV2StartupLine(); line != "" {
		fmt.Println(line) //nolint:forbidigo // CLI output: boot line printed before the logger is up, like the refusals above.
	}
	// W2 flag day: seed v2 = locking height, period-cap raise by then (w2_flagday.go).
	if err := messaging.ValidateW2FlagDay(); err != nil {
		fmt.Printf("Refusing to start: %v\n", err) //nolint:forbidigo // CLI output: boot refusal printed before the logger is up, like the posture refusal above.
		os.Exit(1)
	}
	if err := messaging.ValidateCommitteeSizeSchedule(); err != nil {
		fmt.Printf("Refusing to start: %v\n", err) //nolint:forbidigo // CLI output: boot refusal printed before the logger is up, like the posture refusal above.
		os.Exit(1)
	}
	for _, w := range messaging.W2FlagDayWarnings() {
		fmt.Fprintf(os.Stderr, "WARNING: %s\n", w) //nolint:forbidigo // CLI output: boot warning printed before the logger is up, like the posture refusal above.
	}

	// D-858 finding 4 (#154 empty-pin liveness trap): fail hard at boot — on every
	// node, not only in production posture — when committee-v2 is enabled but the
	// sequencer authority pin is empty, which would silently wedge finalization
	// (every seated validator refuses the sequencer, WARN-only). See
	// messaging.ValidateCommitteeV2Pin. No-op with the flag off (default).
	if err := messaging.ValidateCommitteeV2Pin(messaging.CommitteeV2Enabled, cfg.Consensus.SeedAuthorityBLSPub); err != nil {
		fmt.Printf("Refusing to start: %v\n", err)
		os.Exit(1)
	}

	log.Info().
		Bool("enabled", cfg.Thebe.Enabled).
		Str("kv_path", cfg.Thebe.KVPath).
		Str("sql_dsn", maskDSN(cfg.Thebe.SQLDSN)).
		Str("redis_url", maskRedisURL(cfg.Thebe.RedisURL)).
		Str("stream_name", cfg.Thebe.StreamName).
		Int64("max_len", cfg.Thebe.MaxLen).
		Str("group_name", cfg.Thebe.GroupName).
		Msg("Resolved Thebe config")

	// Chain ID global initialization — must happen before any Security validation.
	// Setting this globally here (rather than only inside Block/Server.go, gated behind
	// BlockGen > 0) keeps expectedChainID set on non-sequencer nodes. All nodes need it because
	// Security.allChecksWithConn validates chain ID on both direct tx submission
	// (Block/Server.go:188 → AllChecks) and broadcast vote triggers
	// (node/node.go:199 → messaging.HandleBroadcastStream → Vote.SubmitVote → CheckZKBlockValidation).
	if cfg.Network.ChainID <= 0 {
		fmt.Printf("FATAL: invalid chain_id %d in config — must be a positive integer\n", cfg.Network.ChainID)
		os.Exit(1)
	}
	Security.SetExpectedChainIDBig(big.NewInt(int64(cfg.Network.ChainID)))
	Security.SetAllowUnprotectedTxs(cfg.Security.AllowUnprotectedTxs)
	headerBinding, hbErr := headerBindingFromSettings(cfg.Consensus)
	if hbErr != nil {
		fmt.Fprintf(os.Stderr, "FATAL: %v\n", hbErr) //nolint:forbidigo // CLI output: fatal boot error printed before exit; the logger is not up yet.
		os.Exit(1)
	}
	Security.SetHeaderBinding(headerBinding)
	config.SetPeriodCapRaiseFrom(cfg.Consensus.PeriodCapRaiseFromHeight)
	config.SetNewRecipientGasFrom(cfg.Consensus.NewRecipientGasFromHeight)
	fmt.Printf("Global expected chain ID configured: %d\n", cfg.Network.ChainID)

	// Initialize Global Go Routine Orchestrator first
	initGlobalGRO()
	initAppandLocalGRO()

	// Initialize messaging cleanup routines
	messaging.StartBlockPropagationCleanup()
	messaging.StartBroadcastCleanup()

	var nodeManager *node.NodeManager
	if err := tlsca.EnsureTLSAssets(".immudb_state"); err != nil {
		if logger := mainLogger(); logger != nil {
			logger.Error(context.Background(), "Failed to ensure TLS assets", err)
		}
		os.Exit(1)
	}
	// fmt.Println("ImmuDB TLS assets generated.")

	// Handle command execution mode - if -cmd is provided, execute command via gRPC and exit
	if *command != "" {
		runCommand(*command, flag.Args(), cfg.Ports.CLI)
		return
	}

	groTrackingEnabled = shouldEnableGROTracking(cfg.Features.GROTrack, cfg.Ports.Metrics > 0)

	// jmdn_node_is_sequencer: read at scrape time from the registered
	// sequencer sign key (an uncontended read lock; no I/O).
	metrics.RegisterNodeIsSequencer(seednode.IsSequencer)

	// Start metrics server only when a metrics port is provided.
	if cfg.Ports.Metrics > 0 {
		metricsAddr := fmt.Sprintf("%s:%d", cfg.Binds.Metrics, cfg.Ports.Metrics)
		// A listen failure is logged at ERROR by StartMetricsServer; the node runs on without /metrics.
		if err := metrics.StartMetricsServer(metricsAddr); err == nil {
			fmt.Printf( //nolint:forbidigo // CLI output: startup banner, printed only when the metrics listener is bound
				config.ColorGreen+"\nMetrics available at "+config.ColorReset+"http://%s:%d/metrics\n",
				cfg.Binds.Metrics,
				cfg.Ports.Metrics,
			)
		}
	} else if cfg.Features.GROTrack {
		if logger := mainLogger(); logger != nil {
			logger.Warn(context.Background(), "grotrack enabled but metrics port is not set; GRO tracking disabled")
		}
	}

	// Start profiler server only when a profiler port is explicitly set (> 0).
	// Access profiles at http://localhost:<port>/debug/pprof/
	// Start profiler server only when a profiler port is provided.
	// Access profiles at http://localhost:<port>/debug/pprof/
	var profilerServer *http.Server
	if cfg.Ports.Profiler > 0 {
		// Fallback to the default pprof port if none specified.
		profilerPortStr := fmt.Sprintf("%d", cfg.Ports.Profiler)
		profilerServer = profiler.StartProfiler(cfg.Binds.Profiler, profilerPortStr)
		// Closed at the start of every shutdown (signal, CLI stopService, CLI
		// failure) as a best-effort action: concurrent and uncounted, so this
		// debug endpoint can neither fail the stop (exit code) nor slow it, and
		// an in-flight capture is simply cut. It used to be stopped by the
		// signal handler only.
		if srv := profilerServer; srv != nil {
			shutdown.RegisterBestEffort("profiler", func() { _ = srv.Close() })
		}
		fmt.Printf(
			config.ColorGreen+"\nProfiler available at "+config.ColorReset+"http://%s:%s/debug/pprof/\n",
			cfg.Binds.Profiler,
			profilerPortStr,
		)
	}

	// Log version on startup
	if logger := mainLogger(); logger != nil {
		logger.Info(context.Background(), "Starting JMDN node",
			ion.String("version", version.String()),
			ion.String("avc_version", avcModuleVersion()),
			ion.String("consensus_flags", consensusFlagsLine),
			ion.Uint64("locking_from_height", cfg.Consensus.LockingFromHeight),
			ion.Uint64("header_binding_from_height", cfg.Consensus.HeaderBindingFromHeight),
			ion.Uint64("committee_anchor_activation_height", cfg.Consensus.CommitteeAnchorActivationHeight),
			ion.Uint64("compact_certificate_from_height", cfg.Consensus.CompactCertificateFromHeight),
			ion.Uint64("committee_growth_from_height", cfg.Consensus.CommitteeGrowthFromHeight),
			ion.Uint64("period_cap_raise_from_height", cfg.Consensus.PeriodCapRaiseFromHeight),
			ion.Bool("sequencer_pinned", cfg.Consensus.SequencerPinnedPeerID != ""),
			ion.Int("max_validators", cfg.Consensus.MaxValidators),
			ion.Uint64("vote_rules_v2_from_height", cfg.Consensus.VoteRulesV2FromHeight),
			ion.String("vote_collection_wait", cfg.Consensus.VoteCollectionWait.String()),
			ion.Bool("vote_collection_early", cfg.Consensus.VoteCollectionEarly),
			ion.String("result_quorum_grace", cfg.Consensus.ResultQuorumGrace.String()),
			ion.Bool("crdt_sync_vote_reshare", cfg.Consensus.CRDTSyncVoteReshare),
			ion.Bool("crdt_sync_early_exit", cfg.Consensus.CRDTSyncEarlyExit),
			ion.String("crdt_sync_max_wait", cfg.Consensus.CRDTSyncMaxWait.String()),
			ion.String("crdt_sync_voter_wait", cfg.Consensus.CRDTSyncVoterWait.String()))
		// A short sequencer wait loses late votes unless the members re-share
		// them (design doc-W2 rule). This node can only check its own settings.
		if w := cfg.Consensus.VoteCollectionWait; w > 0 && w < 15*time.Second && !(cfg.Consensus.CRDTSyncVoteReshare && cfg.Consensus.CRDTSyncEarlyExit) {
			logger.Warn(context.Background(), "consensus.vote_collection_wait is below 15s while crdt_sync_vote_reshare / crdt_sync_early_exit are off on this node: lower it only on a network whose committee members run both",
				ion.String("vote_collection_wait", w.String()))
		}
	}

	// Create a cancellable context for clean shutdown
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Every shutdown path (signal, CLI stopService, CLI failure) cancels the
	// main context first, so components given ctx stop before the resource
	// closers run. Before this only the signal handler cancelled it.
	shutdown.SetMainCancel(cancel)

	// Handle signals for graceful shutdown
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	// shutdownSequenceBudget bounds the sequence below as a whole. Each step is
	// already individually bounded (shutdown.Shutdown(): ~0.4s of flush sleeps
	// + early closers 5s (host, RPC servers) + GRO ~10s + resource closers 13s,
	// cut short by shutdown.SetDeadline), but no single bound otherwise
	// caps the SEQUENCE — a stall anywhere in it could still run past Docker's
	// `stop_grace_period: 30s` (docker-compose.yml) and get SIGKILLed with no
	// log line explaining why. Kept under that 30s so this fires first, logs
	// why, and exits instead of being killed blind.
	const shutdownSequenceBudget = 25 * time.Second

	// The signal handler is a plain goroutine, NOT started through GRO: GRO's
	// own shutdown (inside shutdown.Shutdown) waits on every goroutine it
	// tracks, so a GRO-tracked handler would make the shutdown wait on itself.
	go func() {
		<-sigCh
		// Mark the shutdown as started before anything is cancelled, so main
		// sees it when the CLI returns (see the end of main).
		shutdown.Begin()

		fmt.Println("\nShutdown signal received, closing connections...")

		// The resource closers must finish before the watchdog below fires, so
		// its os.Exit cannot cut a close (Badger) in half. 2s of margin covers
		// the logger flush that follows the closers.
		shutdown.SetDeadline(time.Now().Add(shutdownSequenceBudget - 2*time.Second))

		// A second SIGINT/SIGTERM while this runs exits at once.
		go shutdown.ForceExitOnSignal(sigCh)

		shutdownDone := make(chan struct{})
		go func() {
			defer close(shutdownDone)

			// 1. Cancel the main context to stop context-aware components (e.g., Yggdrasil, API)
			cancel()

			// 2. The profiler is closed by shutdown.Shutdown as a best-effort
			// action (registered where it starts), on every stop path.

			// 3. Centralized shutdown (GRO, then resource closers, then logger),
			// then ALWAYS exit: 0 if everything stopped cleanly, 1 otherwise.
			// It used to exit only on success, so a timed-out shutdown left the
			// process parked in select {} until the supervisor killed it.
			ok := shutdown.Shutdown()
			logger_cancel()
			shutdown.Exit(ok)
		}()

		select {
		case <-shutdownDone:
			// Not reached in practice: step 3 always exits the process.
		case <-time.After(shutdownSequenceBudget):
			log.Error().Msg("shutdown sequence exceeded its budget — forcing exit so Docker's stop_grace_period doesn't SIGKILL blind")
			shutdown.OS_EXIT(1)
		}
	}()

	// Captured ThebeDB canonical KV handle, used AFTER the committee-eligibility
	// source is wired to run the chain-head checkpoint boot gate + signing hook
	// (config checkpoint.*). nil unless ThebeDB is enabled; the checkpoint block
	// below no-ops when nil, so this changes nothing when the feature is off.
	var checkpointKV kv.Store

	// Initialize ThebeDB + JMDN profile only when feature-flagged.
	if cfg.Thebe.Enabled {
		fmt.Fprintf(os.Stderr, "thebedb: init — kv_path=%s dsn=%s\n", cfg.Thebe.KVPath, maskDSN(cfg.Thebe.SQLDSN))

		reg := profile.NewRegistry()
		reg.Register(thebeprofile.NewJMDNProfile())

		kvStore, err := kv.NewStore(kv.Config{Backend: kv.BackendBadger, Path: cfg.Thebe.KVPath})
		if err != nil {
			fmt.Fprintf(os.Stderr, "FATAL thebedb: kv store init failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Fprintln(os.Stderr, "thebedb: kv store OK")

		// Task-wise Postgres pools (DB_OPs/task_pools.go): write / read / sync each
		// get their own *sql.DB and budget, so peer-sync serving cannot exhaust the
		// connections JSON-RPC and block apply need (accountsdb-pool-exhaustion RCA).
		// The write pool replaces thebeSql.NewSQLEngine's internal pool (same
		// open+ping), now sized by thebe.pools.write instead of PG_MAX_OPEN_CONNS.
		poolCtx, poolCancel := context.WithTimeout(context.Background(), 30*time.Second)
		writeDB, err := DB_OPs.OpenTaskDB(poolCtx, DB_OPs.TaskWrite, cfg.Thebe.SQLDSN, DB_OPs.TaskPoolOptions{MaxOpen: cfg.Thebe.Pools.Write})
		if err != nil {
			poolCancel()
			fmt.Fprintf(os.Stderr, "FATAL thebedb: sql engine init failed: %v\n", err)
			os.Exit(1)
		}
		readDB, err := DB_OPs.OpenTaskDB(poolCtx, DB_OPs.TaskRead, cfg.Thebe.SQLDSN, DB_OPs.TaskPoolOptions{MaxOpen: cfg.Thebe.Pools.Read})
		if err != nil {
			poolCancel()
			fmt.Fprintf(os.Stderr, "FATAL thebedb: read pool init failed: %v\n", err)
			os.Exit(1)
		}
		syncDB, err := DB_OPs.OpenTaskDB(poolCtx, DB_OPs.TaskSync, cfg.Thebe.SQLDSN, DB_OPs.TaskPoolOptions{MaxOpen: cfg.Thebe.Pools.Sync})
		if err != nil {
			poolCancel()
			fmt.Fprintf(os.Stderr, "FATAL thebedb: sync pool init failed: %v\n", err)
			os.Exit(1)
		}
		poolTotal := cfg.Thebe.Pools.Write + cfg.Thebe.Pools.Read + cfg.Thebe.Pools.Sync
		if berr := DB_OPs.CheckServerConnectionBudget(poolCtx, writeDB, poolTotal); berr != nil {
			// Warn, not fatal: the check cannot see other clients' real usage, and
			// pools open lazily — but a shortfall means a task can hit "too many
			// connections" under load.
			fmt.Fprintf(os.Stderr, "WARN thebedb: %v — lower thebe.pools.* or raise Postgres max_connections\n", berr)
		}
		poolCancel()
		// Closed at shutdown by the shutdown package, not defer: defer never runs
		// (main does not return; the process ends via os.Exit). See shutdown/closers.go.
		shutdown.Register("postgres read pool", 3*time.Second, readDB.Close)
		shutdown.Register("postgres sync pool", 3*time.Second, syncDB.Close)
		fmt.Fprintf(os.Stderr, "thebedb: task pools OK — write=%d read=%d sync=%d (total %d)\n",
			cfg.Thebe.Pools.Write, cfg.Thebe.Pools.Read, cfg.Thebe.Pools.Sync, poolTotal)
		metrics.RegisterDBTaskPools(func() []metrics.DBTaskPoolSample {
			stats := DB_OPs.TaskPoolStats()
			out := make([]metrics.DBTaskPoolSample, len(stats))
			for i, st := range stats {
				out[i] = metrics.DBTaskPoolSample{Task: string(st.Task), MaxOpen: st.MaxOpen, Stats: st.Stats}
			}
			return out
		})

		sqlEngine := thebeSql.NewSQLEngineFromDB(writeDB)
		fmt.Fprintln(os.Stderr, "thebedb: sql engine OK")

		// A startup that fails on a table lock is retried here, in this
		// process, with backoff (10s, 20s, 40s, then every 60s, no cap), not
		// by exiting. The schema migration rolled back as a whole (SQLSTATE
		// 55P03 or 40P01) because a session holds a lock on a jmdn table and
		// the 30s lock wait timed out or deadlocked, or because an index
		// build (CREATE INDEX [CONCURRENTLY], REINDEX) runs on one: the
		// migration then fails at once without waiting, since waiting would
		// deadlock with a CONCURRENTLY build and Postgres would cancel the
		// build. Exiting would not help: in docker mode every exit runs the
		// unit's ExecStopPost `docker compose stop`, which stops Postgres and
		// kills the session holding the lock (a pg_dump, a CONCURRENTLY
		// build). A deploy tool that times out and restarts or rolls back the
		// node still does (docs/audit/DB-TASK-POOLS.md, Rollout). thebedb.New
		// is safe to call again (DB_OPs.RetryOnStartupLockConflict); kvStore
		// and sqlEngine are reused, not reopened. Any other error ends startup
		// below as before. A stop signal during a wait ends the wait.
		// Each retry is logged with the sessions holding a conflicting lock
		// (one catalog query per failed attempt), at WARN, and at ERROR from
		// the 5th failure in a row on, so a node stuck here gets noticed; the
		// jmdn_startup_db_lock_failures gauge counts them (the metrics server
		// is already serving: it starts above).
		db, err := DB_OPs.RetryOnStartupLockConflict(ctx, DB_OPs.StartupRetryDelay,
			func() (*thebedb.ThebeDB, error) {
				return thebedb.New(kvStore, sqlEngine, thebedb.WithProfileRegistry(reg))
			},
			func(hctx context.Context) string { return DB_OPs.StartupLockHolders(hctx, writeDB) },
			func(r DB_OPs.StartupLockRetry) {
				level := "WARN"
				if r.Stuck {
					level = "ERROR"
				}
				fmt.Fprintf(os.Stderr, "%s thebedb: %s\n%s thebedb: %s\n", level, r.Message(), level, r.Hint) //nolint:forbidigo // CLI output during boot, like the other thebedb init lines; the logger may not be up yet.
				if logger := mainLogger(); logger != nil {
					fields := []ion.Field{ion.Int("attempt", r.Attempt), ion.Duration("retry_in", r.Wait),
						ion.Duration("blocked_for", r.Elapsed), ion.String("lock_holders", r.Holders)}
					if r.Stuck {
						logger.Error(context.Background(), "thebedb: startup stuck: db init keeps failing on a table lock (another session holds a lock on a jmdn table); still retrying. "+r.Hint,
							r.Err, fields...)
					} else {
						logger.Warn(context.Background(), "thebedb: db init failed on a table lock (another session holds a lock on a jmdn table); retrying. "+r.Hint,
							append(fields, ion.Err(r.Err))...)
					}
				}
			})
		if err != nil && ctx.Err() != nil && shutdown.InProgress() {
			// Stopped while waiting to retry: the signal handler's shutdown
			// ends the process with its own exit code; exiting here would cut
			// it short (as at the end of main).
			select {}
		}
		if errors.Is(err, thebedb.ErrDiverged) {
			// The store's KV log and SQL projection disagree (a KV commit
			// failed after its SQL commit). Restarting cannot fix it: exit
			// with exitStoreDiverged, which the systemd unit does not
			// restart (RestartPreventExitStatus), and rebuild the store.
			fmt.Fprintf(os.Stderr, "FATAL thebedb: the node's store diverged and must be rebuilt (see docs/block-apply-halt.md, \"Store diverged\"); not restarting: %v\n", err) //nolint:forbidigo // CLI output: fatal boot error printed before exit, like the other thebedb init failures; the logger may not be up yet.
			if logger := mainLogger(); logger != nil {
				logger.Error(context.Background(), "thebedb: the node's store diverged and must be rebuilt; refusing to start", err)
			}
			// Record the block-apply halt before exiting: a binary that
			// predates this check (a deploy rollback target) honours a
			// recorded halt and applies nothing on the diverged store.
			haltFile := cfg.Storage.HaltFile
			if haltFile == "" {
				haltFile = DB_OPs.DefaultApplyHaltFile(cfg.Thebe.KVPath)
			}
			if herr := DB_OPs.RecordApplyHaltAtBoot(kvStore, haltFile, "the node's store diverged (KV log and SQL projection disagree) and must be rebuilt: "+err.Error()); herr != nil {
				fmt.Fprintf(os.Stderr, "FATAL thebedb: the block-apply halt could not be recorded either (do not start an older binary on this store): %v\n", herr) //nolint:forbidigo // CLI output before exit, as above.
			}
			os.Exit(exitStoreDiverged)
		}
		if err != nil {
			// A lock failure was retried above and does not end up here,
			// except when the main context ended during a retry wait.
			fmt.Fprintf(os.Stderr, "FATAL thebedb: db init failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Fprintln(os.Stderr, "thebedb: db init OK")
		// Block apply, reconciliation and proposing refuse once the store
		// latches as diverged at runtime (BlockProcessing.HaltIfStoreDiverged).
		DB_OPs.SetStoreDivergedCheck(db.Diverged)
		// Closes Badger (KV) and the write pool (SQL), but only when no state
		// write is in flight (DB_OPs.CloseThebeDBGated). Within 3s it takes,
		// in this order (the order block apply takes them; keep it):
		//   1. the block-apply gate, held by every block apply for its whole
		//      duration (rollback and apply-halt record included);
		//   2. the state-apply lock (reconciliation, each block-apply commit);
		//   3. ThebeDB's single append slot (every 2PC append).
		// It keeps all three until exit, so nothing can start after the
		// close. If any of them cannot be taken it leaves the database open,
		// which is how every stop ended before graceful shutdown (SIGKILL).
		// 10s total: Close itself waits up to 5s for its CDC consumer.
		//
		// Producers are stopped first: the libp2p host and the RPC servers
		// close in the early phase, before GRO (RegisterEarly / stopEarly);
		// the outbox worker is waited for (StopAndWait, registered later so it
		// closes first). Not covered by the gate: the account sync worker's
		// BatchRestoreAccounts (it does not take the state-apply lock;
		// LWW-merged, replayed from Redis) and direct KV writes. A Badger call
		// of theirs that is already running when Close runs can panic (exit 2,
		// last log lines possibly lost); no committed data is lost, since
		// SyncWrites is on and Badger recovers on the next start.
		// After ThebeDB's close, the outbox store (created below) gets its WAL
		// checkpointed but stays OPEN: a gateway write that fails after the
		// close (from a writer the gate does not cover) is still enqueued
		// there, durably, and retried on the next start. Closing it would turn
		// that failure into a silent loss. The process exit releases the file.
		// Atomic: set during startup on this goroutine, read by the closer on
		// the shutdown goroutine.
		var outboxCheckpoint atomic.Pointer[func(context.Context) error]
		shutdown.Register("thebedb", 10*time.Second, func() error {
			closeErr := DB_OPs.CloseThebeDBGated(db, 3*time.Second)
			if cp := outboxCheckpoint.Load(); cp != nil {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				// Best effort: SQLite replays an unmerged WAL on the next open.
				_ = (*cp)(ctx)
				cancel()
			}
			return closeErr
		})

		// Capture the canonical KV handle for the chain-head checkpoint boot gate
		// + signing hook wired later (after the committee-eligibility source is
		// available). db.KV is the same kv.Store the checkpoint funcs operate on.
		checkpointKV = db.KV

		// Wire CDC if enabled.
		// IMPORTANT: pass cfg.Thebe.SQLDSN (direct Postgres DSN), never PgBouncer —
		// logical replication is session-level and breaks over transaction pooling.
		if cfg.Thebe.CDC.Enabled {
			omit, badOmit := cfg.Thebe.CDC.OmitColumnsByTable()
			if len(badOmit) > 0 {
				fmt.Fprintf(os.Stderr, "FATAL thebedb: thebe.cdc.omit_columns entries must be table.column: %v\n", badOmit) //nolint:forbidigo // CLI output: fatal boot error printed before exit, like the cdc-start failure below; the logger may not be up yet.
				if logger := mainLogger(); logger != nil {
					logger.Error(context.Background(), "thebedb: thebe.cdc.omit_columns entries must be table.column — refusing to start",
						fmt.Errorf("invalid entries: %v", badOmit))
				}
				os.Exit(1)
			}
			cdcCfg := thebeconfig.CDC{
				Enabled:     true,
				SlotName:    cfg.Thebe.CDC.SlotName,
				Publication: cfg.Thebe.CDC.Publication,
				LogPath:     cfg.Thebe.CDC.LogPath,
				DLQPath:     cfg.Thebe.CDC.DLQPath,
				MaxLagBytes: cfg.Thebe.CDC.MaxLagBytes,
				OmitColumns: omit,
			}
			if err := db.StartCDC(cdcCfg, cfg.Thebe.SQLDSN); err != nil {
				fmt.Fprintf(os.Stderr, "FATAL thebedb: cdc start failed: %v\n", err)
				os.Exit(1)
			}
			fmt.Fprintln(os.Stderr, "thebedb: CDC pipeline running")
		}

		// Disk guard (pkg/diskguard): say what is watched, so an operator whose
		// Postgres data lives on another volume sees it is not covered.
		if logger := mainLogger(); logger != nil {
			logger.Info(context.Background(), "disk guard: "+diskguard.Describe(cfg))
		}
		// Block-apply halt file (F2): allocate it now, before any block is
		// applied, so a halt recorded on a full disk is an in-place overwrite.
		haltFile := cfg.Storage.HaltFile
		if haltFile == "" {
			haltFile = DB_OPs.DefaultApplyHaltFile(cfg.Thebe.KVPath)
		}
		DB_OPs.SetApplyHaltFile(haltFile)
		if err := DB_OPs.PrepareApplyHaltFile(); err != nil {
			if logger := mainLogger(); logger != nil {
				logger.Error(context.Background(), "block-apply halt file could not be prepared; a halt recorded on a full disk may not survive a restart", err,
					ion.String("path", haltFile))
			}
		} else if logger := mainLogger(); logger != nil {
			if reason, rerr := DB_OPs.RecordedApplyHaltFile(); rerr == nil && reason != "" {
				logger.Warn(context.Background(), "block-apply halt file holds a recorded halt; block apply stays stopped until it is cleared (after a rebuild, remove this file with the store)",
					ion.String("path", haltFile), ion.String("reason", reason))
			} else {
				logger.Info(context.Background(), "block-apply halt file ready", ion.String("path", haltFile))
			}
		}

		// Report the CDC slot when it is inactive, lagging or invalidated, any
		// other replication slot nothing reads, and an unlimited slot WAL cap.
		// Postgres keeps every WAL segment behind a slot until the cap, so a
		// stalled or forgotten slot grows until the disk fills. Warn only.
		reportReplicationSlots(writeDB, cfg.Thebe.CDC.Enabled, cfg.Thebe.CDC.SlotName, cfg.Thebe.CDC.MaxLagBytes)

		// Keep cassata for backward-compat callers (SmartContract, gETH routes).
		cas = cassata.New(db, zap.NewNop())

		// EVM contract execution (audit EVM-01 wiring). Registered ONLY when
		// cfg.Contracts.Enabled; default-off leaves execbridge on its no-op so the
		// apply path is byte-identical (non-breaking). The executor reads balances
		// from the local committed ledger (deterministic, EVM-A16) and returns value
		// deltas for the centralized fold (config.FoldContractExecution).
		if cfg.Contracts.Enabled {
			// Derive hasCode from the SAME persistent repo passed to Register — its
			// GetCode reads cas.KV() (the store deploys commit to and eth_getCode
			// reads). The old contractDB.HasCode read a process-wide sharedKVStore
			// singleton that is never set (SetSharedKVStore has zero callers), so it
			// always returned false → IsContractTx gated every CALL (To != nil) onto
			// the value-transfer path and the EVM never ran for contract calls
			// (deploys bypass hasCode, which is why only deploys worked).
			contractRepo := contractDB.NewKVStateRepository(cas.KV(), cas)
			evmexec.Register(
				cfg.Network.ChainID,
				DB_OPs.ContractAccountSource{},
				contractRepo,
				func(addr common.Address) bool {
					code, err := contractRepo.GetCode(context.Background(), addr)
					if err != nil {
						// EVM-A16 fail-closed: a GENUINE code-read error must NOT degrade a
						// contract CALL onto the plain value-transfer path (silent chain
						// split). The repo maps absence to (nil, nil), so err != nil is a
						// real backend failure. Report presence=true to route the tx to the
						// EVM apply path, where the SAME contractRepo is read again by
						// ContractDB.getCode: it re-hits this error, sets the sticky lazy
						// dbErr, and the executor's DBError() check aborts the block.
						return true
					}
					return len(code) > 0
				},
			)
			// Give the RPC read path (eth_call / eth_estimateGas via
			// contractDB.InitializeStateDB) the SAME ledger balance source as the
			// apply path. Without this it read balances from the DID service, which
			// has no record for contract addresses → address(this).balance == 0 in
			// every simulation (see SetSharedAccountSource).
			contractDB.SetSharedAccountSource(DB_OPs.ContractAccountSource{})
			// P4: fold contract state into the P2.5 fingerprint so the
			// halt-on-divergence check covers contract storage, not just accounts.
			kvStore := cas.KV()
			DB_OPs.SetContractFoldHook(func(f *consensushash.StateFingerprinterV1) error {
				return contractDB.FoldAllContracts(kvStore, f)
			})
			// Fingerprint v2 (LtHash): the same contract state, as leaves.
			DB_OPs.SetContractFoldHookV2(func(acc *consensushash.LtHash) error {
				return contractDB.FoldAllContractsV2(kvStore, acc)
			})
			if cfg.Consensus.StateFingerprintV2Shadow {
				DB_OPs.EnableStateFingerprintV2()
				// Contract part kept incrementally (not folded in full per block).
				DB_OPs.SetContractsV2(contractDB.EnableContractsV2(kvStore))
				// Save both accumulators at a clean shutdown, so the next start
				// restores them instead of reading the whole state again.
				DB_OPs.SetBeforeThebeClose(func() {
					if err := DB_OPs.SaveStateFingerprintV2Snapshot(context.Background()); err != nil {
						mainLogger().Warn(context.Background(), "State fingerprint v2: shutdown snapshot not saved; the next start recomputes",
							ion.Err(err))
					}
				})
				// Restore the shutdown snapshot now, synchronously, before the
				// outbox worker and pending-apply recovery start writing
				// accounts; a write before it would make the snapshot stale.
				if ok, err := DB_OPs.RestoreStateFingerprintV2Snapshot(); err != nil {
					mainLogger().Warn(context.Background(), "State fingerprint v2: shutdown snapshot not restored; recomputing in full",
						ion.Err(err))
				} else if ok {
					mainLogger().Info(context.Background(), "State fingerprint v2: restored from the shutdown snapshot (no full recompute)")
				}
				go func() {
					h, st, err := DB_OPs.SeedStateFingerprintV2(context.Background())
					if err != nil {
						mainLogger().Warn(context.Background(), "State fingerprint v2: seeding failed; it will be recomputed at the next block",
							ion.Err(err))
						return
					}
					mainLogger().Info(context.Background(), "State fingerprint v2: seeded",
						ion.String("fingerprint_v2", h.Hex()),
						ion.String("how", st.Reason),
						ion.Bool("contracts_full", st.ContractsFull),
						ion.Int64("duration_ms", st.Duration.Milliseconds()))
				}()
				mainLogger().Info(context.Background(), "State fingerprint v2 (LtHash) shadow mode ON: tracking account writes; seeding in the background")
			}
			mainLogger().Info(context.Background(), "EVM contract execution ENABLED — execbridge executor + state-fingerprint contract fold registered")
		}

		// Construct the ThebeGateway (2PC writes + outbox retry) backing the
		// process-wide handle factory below. (The legacy ThebeShadowWriter hook
		// was removed with DualDB — migration Phase 7.)
		outbox, err := thebegateway.NewOutboxStore(cfg.Thebe.KVPath + "/outbox.db")
		if err != nil {
			fmt.Fprintf(os.Stderr, "FATAL thebedb: outbox store init failed: %v\n", err)
			os.Exit(1)
		}
		if c, ok := outbox.(interface {
			Checkpoint(context.Context) error
		}); ok {
			checkpoint := c.Checkpoint
			outboxCheckpoint.Store(&checkpoint) // run by the thebedb closer, after ThebeDB
		}
		gw := thebegateway.NewThebeGateway(builder.New(db), db.KV, nil, outbox)

		// Drain the outbox: any 2PC write failure is enqueued as a WAL row and
		// MUST be retried by this worker — without it, failed writes are
		// recorded and then never replayed (silent permanent write loss under
		// DB pressure; review finding R2).
		outboxWorker := thebegateway.NewOutboxWorker(outbox, gw, 5*time.Second)
		outboxWorker.Start()
		// StopAndWait, not Stop: Stop returns before the worker does, and the
		// next closer (ThebeDB) must not close Badger and the write pool under
		// an in-flight retry. Stop cancels an in-flight dispatch's context and
		// the drain stops between entries, so this returns as soon as the
		// write notices the cancellation. 2s is a backstop for a write that
		// ignores its context.
		shutdown.RegisterFunc("outbox worker", 2*time.Second, outboxWorker.StopAndWait)

		// Wire the outbox requeue hook for ReprojectRange (F / JMDN_REPROJECT_RANGE):
		// writing a missing snapshot does not un-skip tx rows that already exhausted
		// their retries, so reproject resets those exhausted entries and this worker
		// then drains them.
		DB_OPs.SetOutboxRequeuer(outbox.RequeueExhausted)

		// Wire the process-wide ThebeHandle: writes via the gateway (2PC SQL+KV),
		// reads via the reader (SQL).
		// Reads go to the READ task pool, not the write engine's pool.
		reader := thebegateway.NewThebeReader(readDB, db.KV, nil)
		// EVM event logs: KV-backed store so eth_getLogs works (it returned
		// "LogWriter not configured" while this was nil) and so the apply path
		// can index logs at commit time (BlockProcessing.applyContractTx).
		logStore := logstore.New(db.KV)
		// eth_getLogs cost bounds from config (rpc.logs.*). The package cannot
		// import config/settings without an import cycle, so they are injected
		// here, before any listener accepts traffic. A zero or negative value
		// keeps the compiled default, so a node with no rpc: section is
		// unchanged.
		logstore.SetLimits(
			cfg.RPC.Logs.MaxBlockSpan,
			cfg.RPC.Logs.MaxResults,
			cfg.RPC.Logs.MaxScanBlocks,
		)
		logSpan, logResults, logScan := logstore.Limits()
		mainLogger().Info(context.Background(), "eth_getLogs cost bounds",
			ion.Uint64("max_block_span", logSpan),
			ion.Int("max_results", logResults),
			ion.Uint64("max_scan_blocks", logScan))
		thebeHandleBackend := backend.New(gw, reader, logStore)
		// SYNC task handle: identical backend over the sync pool. Peer-sync serving
		// paths select it with DB_OPs.TaskConn(DB_OPs.TaskSync); writes made through
		// it still go via the gateway (write pool).
		syncReader := thebegateway.NewThebeReader(syncDB, db.KV, nil)
		DB_OPs.SetTaskHandle(DB_OPs.TaskSync, backend.NewComposite(backend.New(gw, syncReader, logStore), nil))
		// Also wire the process-wide ThebeHandle used by DB_OPs shim functions
		// (GetLatestBlockNumber, GetBlock, etc.) which call getHandle() directly
		// without going through a PooledConnection.
		DB_OPs.SetGlobalHandle(backend.NewComposite(thebeHandleBackend, nil))

		// Per-round signing records (buddy block results, and this node's
		// ACCEPT votes) live in the sync-state KV, so a restart cannot be
		// used to sign a different block at a round already signed.
		roundlock.Default.SetStore(DB_OPs.ConsensusLockStore{}, "roundlock:")
		roundlock.Votes.SetStore(DB_OPs.ConsensusLockStore{}, "votelock:")
		// The time each height was first proposed, so the period bound does
		// not restart at a restart (roundlock.Pace).
		roundlock.DefaultPace.SetStore(DB_OPs.ConsensusLockStore{}, "pacelock:")
		// Committee locking rule (internal/locking): this member's prepares,
		// commits, timeouts and lock, durable for the same reason.
		locking.Default.SetStore(DB_OPs.ConsensusLockStore{}, "locking:")
		MessagePassing.SetLockingVerifier(messaging.LockingVerifierAt)
		fmt.Fprintln(os.Stderr, "thebedb: gateway + handle factory enabled")

		// Finish any tx apply that was interrupted by the previous shutdown
		// before anything can process blocks against that state.
		if recovered, rerr := DB_OPs.RecoverPendingTxApply(); rerr != nil {
			log.Fatal().Err(rerr).Msg("thebedb: interrupted tx apply could not be completed; refusing to start")
		} else if recovered != "" {
			log.Warn().Str("tx_hash", recovered).Msg("thebedb: completed tx apply interrupted by previous shutdown")
		}

		// Node-status metrics: seed the stored tip and the block-apply halt
		// once, so a scrape before the first block reads the real state.
		_ = seedNodeStatusMetrics(context.Background())

		// One-shot ThebeSync backfill: retro-stamp ZKBlock.AccountNonces onto blocks
		// written before that advisory field was persisted, so catch-up can create
		// new accounts (contract deploys, first-time receivers) from historical
		// blocks. Reads each touched account's canonical immutable identity from the
		// accounts store — RUN ON THE SEQUENCER (the catch-up source). Idempotent;
		// SQL-projection only. Unset the env after it reports complete.
		if os.Getenv("JMDN_BACKFILL_ACCOUNT_NONCES") == "1" {
			bctx, bcancel := context.WithTimeout(context.Background(), 10*time.Minute)
			upd, skip, berr := DB_OPs.BackfillAccountNonces(bctx, db.SQL.GetDB())
			bcancel()
			if berr != nil {
				log.Error().Err(berr).Int("updated", upd).Int("skipped", skip).Msg("[backfill] account-nonce backfill FAILED — some blocks still unstampable")
			} else {
				log.Info().Int("updated", upd).Int("skipped", skip).Msg("[backfill] account-nonce backfill complete")
				fmt.Fprintf(os.Stderr, "backfill: account_nonces stamped on %d block(s), %d skipped\n", upd, skip)
			}
		}

		// One-shot reprojection repair (F / D-64). Set JMDN_REPROJECT_RANGE=<from>-<to>
		// to rebuild the SQL projection for a block range whose snapshots/transactions
		// were lost to the pre-D-64 catch-up gap. Each present block is re-stored via
		// the idempotent StoreZKBlock chain, which writes the missing `snapshots` FK
		// parent; the outbox worker then drains that block's pending transaction rows.
		// Replaces the manual psql snapshot-insert procedure (TESTNET-RUNBOOK §5c).
		// Idempotent and safe on healthy blocks; unset the env once it reports complete.
		if rng := strings.TrimSpace(os.Getenv("JMDN_REPROJECT_RANGE")); rng != "" {
			fromStr, toStr, ok := strings.Cut(rng, "-")
			from, e1 := strconv.ParseUint(strings.TrimSpace(fromStr), 10, 64)
			to, e2 := strconv.ParseUint(strings.TrimSpace(toStr), 10, 64)
			if !ok || e1 != nil || e2 != nil {
				log.Error().Str("range", rng).Msg("[reproject] invalid JMDN_REPROJECT_RANGE (want <from>-<to>, e.g. 822-835) — skipping")
			} else if n, rerr := DB_OPs.ReprojectRange(from, to); rerr != nil {
				log.Error().Err(rerr).Uint64("from", from).Uint64("to", to).Int("reprojected", n).Msg("[reproject] range repair FAILED")
			} else {
				log.Info().Uint64("from", from).Uint64("to", to).Int("reprojected", n).Msg("[reproject] range repair complete — outbox will drain pending tx rows")
			}
		}

		// One-shot tx_count_sent reconciliation (C, opt-in). Set
		// JMDN_RECONCILE_TXCOUNT=1 to compare every account's stored counter (a
		// fingerprint field) against the transactions projection and log any
		// disagreement — the early warning for the D-64/D-66 drift. Read-only, but it
		// scans accounts ⋈ transactions, so it is opt-in rather than a default-boot cost.
		if os.Getenv("JMDN_RECONCILE_TXCOUNT") == "1" {
			rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Minute)
			mis, rcerr := DB_OPs.LogTxCountReconciliation(rctx, db.SQL.GetDB())
			rcancel()
			if rcerr != nil {
				log.Error().Err(rcerr).Msg("[reconcile] tx_count_sent reconciliation failed")
			} else if mis > 0 {
				log.Warn().Int("mismatches", mis).Msg("[reconcile] tx_count_sent disagrees with the projection — see stderr; repair with JMDN_REPROJECT_RANGE")
			} else {
				log.Info().Msg("[reconcile] tx_count_sent matches the transactions projection")
			}
		}

		// Genesis allocation (bootstrap / 2-node determinism gate). If
		// JMDN_GENESIS_ALLOC names a JSON {"0xADDR":"balanceWei"} file, seed those
		// accounts now — before any block is produced or applied — so the fleet's
		// pre-genesis baseline is identical. No-op when the env var is unset.
		// Requires JMDN_ALLOW_LOCAL_ACCOUNT_CREATE=1; idempotent; deterministic
		// (the P2.5 state fingerprint excludes ART ordinals + volatile timestamps).
		// FAIL CLOSED: a partial/failed genesis seed produces a divergent pre-genesis
		// baseline, which (with contracts enabled) lands the fleet in the P2.5 halt
		// path. Refuse to boot rather than run with a wrong baseline. This only fires
		// when JMDN_GENESIS_ALLOC is set — unset is a no-op (0, nil) and never fatal.
		if n, gErr := DB_OPs.SeedGenesisFromEnv(context.Background()); gErr != nil {
			log.Fatal().Err(gErr).Msg("[genesis] allocation seed failed — refusing to boot with a divergent baseline")
		} else if n > 0 {
			log.Info().Int("accounts", n).Msg("[genesis] allocation seeded")
		}

		// Genesis BLOCK (devnet/bootstrap): on a fresh chain, write an empty block 0
		// so "latest"-anchored reads (eth_getBalance, explorer, the orchestrator's
		// balance validation) resolve and the first produced block links to a real
		// parent. Only when JMDN_GENESIS_ALLOC is set (i.e. this is a seeded devnet) —
		// production chains get their blocks from the sequencer and must not synthesize
		// a genesis block. Idempotent (no-op once any block exists).
		if strings.TrimSpace(os.Getenv("JMDN_GENESIS_ALLOC")) != "" {
			if created, gbErr := DB_OPs.SeedGenesisBlockIfEmpty(context.Background()); gbErr != nil {
				log.Fatal().Err(gbErr).Msg("[genesis] block-0 seed failed — refusing to boot")
			} else if created {
				log.Info().Msg("[genesis] block 0 written (fresh chain)")
			}
		}
	}

	// Address→transaction lookups and the explorer's account/transaction
	// totals are served directly by the ThebeDB SQL projection (written
	// synchronously by the gateway at block apply). The former SQLite
	// tx-address index and its hand-maintained account counter were retired.

	// ── Account Sync Worker (Redis Stream) ───────────────────────────────────
	// WriteAccounts and BatchUpdateAccounts enqueue to a Redis Stream and return
	// immediately, decoupling callers from synchronous DB commit latency.
	// The worker drains the stream and writes batches to ThebeDB asynchronously.
	// Required before FastsyncV2 starts — it calls WriteAccounts during sync.
	if cfg.Database.Redis.URL == "" {
		log.Warn().Msg("[AccountSyncWorker] database.redis.url not configured — WriteAccounts/BatchUpdateAccounts will fall back to synchronous direct ThebeDB writes (no async queue); set url in jmdn.yaml or JMDN_DATABASE_REDIS_URL to enable the async Redis-backed path")
	} else {
		redisClient := redis.NewClient(&redis.Options{
			Addr:     cfg.Database.Redis.URL,
			Password: cfg.Database.Redis.Password,
		})
		accountStreamer := NodeInfo.NewRedisStreamer(redisClient)
		NodeInfo.StartAccountSyncWorker(logger_ctx, accountStreamer, NodeInfo.DefaultWorkerConfig())
		log.Info().Str("redis_url", cfg.Database.Redis.URL).Msg("[accountqueue] installed — WriteAccounts is now async, worker starts lazily")
	}

	// Discover Yggdrasil address BEFORE creating the node
	fmt.Println("Discovering Yggdrasil address...")
	ipv6, err := helper.GetTun0GlobalIPv6()
	if err != nil || ipv6 == "" {
		ipv6 = "?"
		log.Printf("Error getting Yggdrasil IPv6 address: %v", err)
	}
	config.Yggdrasil_Address = ipv6
	fmt.Println(config.ColorGreen+"Yggdrasil Global IPv6 Address:"+config.ColorReset, ipv6)

	// Fallback-window parameter sanity check (docs/COMMITTEE-SNAPSHOT-FREEZE-TODO.md,
	// "Fallback window" section, item 3 of the 2026-08-24 verification pass).
	// FallbackFoldBufferB/FallbackFoldMaxSlotOffset are compiled-in constants,
	// not per-node config, but nothing enforced them against §7.2's liveness
	// rule at startup — this is that missing wiring, same "built the checker,
	// never called it" shape the SlotStore recovery gap (item 8) had. A
	// failure here means N/K/B/MaxOffset cannot satisfy the liveness bound
	// M4-1 already found broken once, so this hard-exits rather than
	// failing closed-but-running: unlike a per-node recovery failure, a bad
	// build affects every node identically and there is nothing to recover
	// into. No cfg/node dependency, so it can run this early.
	if err := messaging.ValidateFallbackWindowParams(); err != nil {
		log.Fatal().Err(err).Msg("fallback window: N/K/B/MaxOffset are not a usable liveness-safe combination (docs/COMMITTEE-SNAPSHOT-FREEZE-TODO.md, Fallback window section)")
	}

	// VDF proof-recovery deadline D (messaging/entropy_vdf_deadline.go).
	// VDFProofRecoveryDeadlineSlots is a compiled-in constant exactly like
	// B/MaxOffset above, so it hard-exits for the same reason: an out-of-range
	// D is identical on every node and there is nothing to recover into.
	//
	// It has to be checked HERE because it cannot be detected at the point of
	// use. D = 0 produces a deadline that never fires, and D > N-K produces one
	// that fires before the mix for that epoch can exist — in both cases the
	// mechanism looks alive and simply never helps anyone.
	if err := messaging.ValidateVDFRecoveryParams(); err != nil {
		log.Fatal().Err(err).Msg("entropy: VDFProofRecoveryDeadlineSlots is out of range for the current N/K — the proof-recovery deadline would either never fire or fire before any proof can exist (messaging/entropy_vdf_deadline.go)")
	}

	// VDF timing self-consistency (messaging/vdf_timing_params.go, Architecture
	// §10 decision 12b) — same "built the checker, never called it" shape as
	// the fallback-window check directly above, and the same reason to
	// hard-exit: a bad T_vdf/N/K/s_min/S combination is a build defect
	// identical on every node, not a per-node recovery case.
	if err := messaging.ValidateVDFTimingParams(); err != nil {
		log.Fatal().Err(err).Msg("VDF timing: T_vdf/N/K/s_min are not a bias-resistant, live combination (§10 decision 12b)")
	}

	// Slot-restart fail-closed recovery (docs/COMMITTEE-SNAPSHOT-FREEZE-TODO.md
	// item 8). MUST run here, BEFORE node.NewNode() below: that call creates
	// the libp2p host and registers its stream handlers, which is what lets a
	// live commit hook (broadcast.go's HandleBroadcastStream path,
	// blockPropagation.go's receive-and-store path) ever fire
	// DefaultSlotStore.AdvanceOnCommit. Running recovery before the host
	// exists means no such hook can possibly race an unseeded SlotStore —
	// the ordering here is the actual race-freedom guarantee, not any lock
	// inside RecoverSlotStoreAtStartup itself.
	if cfg.Thebe.Enabled {
		// Entropy restart recovery (messaging/entropy_recovery.go): pause epoch
		// DECISIONS from here — before node.NewNode() can deliver a block — until
		// RunEntropyStartupRecovery below has replayed the stored reveals and
		// certificates. Blocks arriving meanwhile are still folded. The replay
		// call always disarms; a timer disarms as a last resort.
		messaging.ArmEntropyRecovery(messaging.DefaultEntropyRecoveryArmTimeout)

		if err := messaging.RecoverSlotStoreAtStartup(slotStoreRecoveryGetTip); err != nil {
			fmt.Printf("⚠️  slot recovery failed — this node will NOT vote or propose until this is resolved: %v\n", err)
			log.Error().Err(err).Msg("slot recovery: startup recovery failed — consensus participation blocked (fail-closed, docs/COMMITTEE-SNAPSHOT-FREEZE-TODO.md item 8)")
		} else {
			fmt.Println("✅ slot/epoch clock recovered from local committed history")

			// NOTE (D-37): the fallback aggregate-store rebuild used to run HERE
			// and was a guaranteed no-op. It needs the committee-eligibility
			// source, which is not wired until after node.NewNode() below, so
			// every block it replayed failed verification and it always
			// returned 0 — while logging up to 512 "parent certificate failed
			// verification" errors that look like tampering. It now runs after
			// that wiring; search for RecoverAggSigStoreAtStartup.
		}
	} else {
		// No ThebeDB means no ExtraData persistence (DB_OPs/backend/block.go's
		// Slot/Period write only exists on that path), so there is nothing to
		// recover from and no way to detect a stale post-restart slot on this
		// configuration. Marking ready preserves this legacy path's
		// pre-existing (unprotected) behavior instead of permanently blocking
		// consensus on a fleet that predates ThebeDB — this fix's scope is the
		// ThebeDB-backed path, and that scoping is disclosed loudly rather
		// than silently applied.
		log.Warn().Msg("slot recovery: ThebeDB disabled — slot/epoch clock cannot be recovered from storage; running without restart protection (docs/COMMITTEE-SNAPSHOT-FREEZE-TODO.md item 8 is scoped to the ThebeDB-backed path)")
		messaging.MarkSlotStoreReady()
	}
	// Wire the vote-side gate (AVC/BuddyNodes/MessagePassing/consensus_sync_gate.go)
	// to the same readiness state — injected rather than imported directly to
	// avoid an import cycle (messaging -> Vote -> MessagePassing already
	// exists); see SetSlotStoreReadyFn's doc.
	MessagePassing.SetSlotStoreReadyFn(messaging.SlotStoreReady)
	// Vote-CRDT read path's committee source (Stage 3.5 of
	// docs/JMDN-CRDT-VOTE-MIGRATION-LLD.md). Lives in package Structs (not
	// MessagePassing) because Structs is the actual caller (Stage 4's
	// ProcessVotesFromCRDT in AVC/BuddyNodes/MessagePassing/Structs/Utils.go)
	// and MessagePassing -> Structs already exists, so Structs ->
	// MessagePassing would be an import cycle.
	// Flag-switched (JMDN_COMMITTEE_V2): off -> messaging.AuthorizedCommittee,
	// byte-identical to the previous wiring; on -> the uncapped pool that
	// SelectCommittee seats from, so the buddy's tally and the sequencer's
	// certification stop resolving membership from two independent sources.
	// Rollback is turning the flag off; see messaging/authorized_committee_tally.go.
	Structs.SetAuthorizedCommitteeFn(messaging.AuthorizedCommitteeForTally)
	// W1: per-height tally source - the chain-anchored pool of the tallied
	// block's selection period once anchoring is active; otherwise identical
	// to the line above.
	Structs.SetAuthorizedCommitteeForHeightFn(messaging.AuthorizedCommitteeForTallyAtHeight)
	// "Count every validator's vote in the buddy tally again" LLD: the VOTER
	// set a buddy counts votes from (every eligible validator, uncapped), as
	// distinct from the committee-seat set wired above (who may sign a buddy
	// RESULT). Flag-switched (JMDN_VALIDATOR_VOTER_SET): off -> falls back to
	// the committee wiring above, byte-identical to the previous behaviour.
	// Rollback is turning the flag off; see messaging/authorized_voters_tally.go.
	Structs.SetAuthorizedVotersForHeightFn(messaging.AuthorizedVotersForTallyAtHeight)
	// Vote-ingest voter set: whose votes a node may STORE (and so republish by
	// CRDT sync). The fleet-agreed pool, without the local block_buddy filter
	// the tally source above applies; see messaging/authorized_voters_tally.go.
	Structs.SetIngestVotersForHeightFn(messaging.FleetVotersForIngestAtHeight)
	// Quorum early exit: the stability check counts voters on the anchored
	// pool (no local blocklist), so every member uses the same n and E.
	Structs.SetAnchoredVotersForHeightFn(func(h uint64) (map[string]string, bool, error) {
		return messaging.AnchoredPoolForHeight(h, false)
	})
	// Vote-ingest height window: a received vote may be at most
	// Structs.MaxVoteHeightAhead past this node's committed tip.
	Structs.SetCommittedTipFn(messaging.CommittedTip)

	// Start the node
	fmt.Println("Creating libp2p node...")
	n, err := node.NewNode(logger_ctx)
	if err != nil {
		fmt.Println("Error starting node:", err)
		// A startup step failed: run the shutdown and exit 1 instead of
		// returning from main with status 0 while GRO goroutines still run.
		// Startup has not finished, so ThebeDB and the network stay open
		// (shutdown.MarkStarted). Called here, not deferred: a deferred exit
		// would also run on a panic and hide its message and stack trace.
		shutdown.ShutdownAndExit(true)
	}
	// Early phase (before GRO's shutdown): closing the host first stops new
	// blocks, votes and sync traffic arriving while the node winds down.
	shutdown.RegisterEarly("libp2p host", 3*time.Second, n.Host.Close)
	fmt.Println("Node created successfully")

	// Set the host instance for broadcast messaging
	messaging.SetHostInstance(n.Host)
	// Committee locking rule: lets the sequencer fetch a locked block's body
	// from the members who prepared it when it does not hold it.
	Sequencer.SetLockingHost(n.Host)
	profiler.RegisterHost(n.Host)

	// AVC M4 Decision A — install this node's peer ID so it can produce RANDAO
	// reveals when it is drawn onto an entropy committee (Architecture §4.3).
	// Without this, ProduceRevealForEpoch has no identity, so this node is
	// counted as withheld in every epoch it is seated for, taking the whole
	// epoch to fallback under Rule 1.
	//
	// Before the chain's entropy cut-over (messaging/entropy_cutover.go) the
	// reveal is an Ed25519 signature with this libp2p key; from the cut-over it
	// is a BLS signature under the node's committee BLS key (A-2), and the
	// libp2p key only proves the peer ID is this node's own.
	//
	// Non-fatal on failure. A node that cannot install an identity still
	// validates, votes and commits normally; it simply cannot contribute
	// entropy — so this must never stop startup.
	if selfPriv := n.Host.Peerstore().PrivKey(n.Host.ID()); selfPriv == nil {
		fmt.Println("⚠️  no private key in the peerstore for this host — RANDAO reveals disabled for this node")
	} else if idErr := messaging.SetNodeIdentity(selfPriv, n.Host.ID().String()); idErr != nil {
		fmt.Printf("⚠️  could not install AVC M4 reveal identity: %v\n", idErr)
	} else {
		fmt.Println("✅ AVC M4 reveal identity installed")
	}

	// AVC M4 Stage F — install the RANDAO+VDF beacon (Stage 2 committee
	// entropy) if it has been genuinely configured via env (see
	// Sequencer/beacon_install.go's header for why the two required crypto
	// parameters, the VDF group modulus and the calibrated difficulty T,
	// are read from environment rather than pinned in code).
	//
	// A2: Stage 1 now means NO VDF env at all. Anything else that fails to
	// install — partial config, invalid value, or a production-posture
	// refusal — stops the node. Block/consensus_fields.go's boundary-slot
	// check (A1) is gated on whether this process actually installed a
	// pipeline, not on a separate flag; before that fix, a node whose
	// install failed here kept running on Stage 1 while every peer whose
	// beacon DID install stayed on Stage 2 — different committee-selection
	// entropy from what the operator configured, with one log line as the
	// only signal. Refusing to start is the whole point of this check.
	// D-48: beaconInstalled also gates messaging.HandleVDFProofRequestStream
	// (node/node.go's VDFProofRequestProtocol registration) below, via
	// messaging.SetVDFBeaconInstalled — hoisted out of the if/else-if chain
	// so that call sees the same value regardless of which branch ran.
	var beaconInstalled bool
	var beaconErr error
	if beaconInstalled, beaconErr = Sequencer.InstallAVCBeaconFromEnv(); beaconErr != nil {
		reason := "Stage-2 configuration present but invalid"
		if errors.Is(beaconErr, Sequencer.ErrTrapdooredGroupInProduction) ||
			errors.Is(beaconErr, Sequencer.ErrUnpinnedModulusInProduction) {
			reason = "production-posture VDF refusal"
		}
		if l := mainLogger(); l != nil {
			l.Error(ctx, "entropy: refusing to start rather than silently running Stage 1", beaconErr,
				ion.String("reason", reason))
		}
		os.Exit(1)
	} else if beaconInstalled {
		if l := mainLogger(); l != nil {
			l.Info(ctx, "entropy: AVC beacon (Stage 2 RANDAO+VDF) installed")
		}
	}
	// D-48: gate the VDF-proof pull responder (messaging.HandleVDFProofRequestStream)
	// on whether the beacon is actually installed, not a separate on/off flag —
	// there is nothing for it to serve, and no reason for it to do the
	// per-request KV read at all, on a node that never installed Stage 2.
	// A misconfigured-but-non-fatal beacon (the beaconErr!=nil, non-exit branch
	// above) leaves beaconInstalled at its zero value (false), so this call
	// sees the correct state for every branch above, including that one.
	messaging.SetVDFBeaconInstalled(beaconInstalled)

	// Initialize the listener node for handling submit message protocol
	// This sets up the SubmitMessageProtocol handler for vote submission
	listener := MessagePassing.NewListenerNode(logger_ctx, n.Host, Sequencer.NewResponseHandler())
	fmt.Printf("✅ Message listener initialized with ID: %s\n", listener.ListenerBuddyNode.PeerID.String())

	// Initialize PubSub system
	globalPubSub, err := initPubSub(n)
	if err != nil {
		fmt.Printf("Failed to initialize PubSub system: %v\n", err)
		mainLogger().Error(context.Background(), "Failed to initialize PubSub system", err)
		// Continue without PubSub - some features may be limited
	} else {
		fmt.Println("✅ PubSub system ready for consensus and messaging")
		log.Info().Msg("PubSub system initialized successfully")
		// Give Block server access to GPS so /api/l1-commit can broadcast to peers.
		Block.SetGossipPubSubInstance(globalPubSub.GetGossipPubSub())

		// Wire additive finalized-block gossip fan-out. Publish is used only by the
		// sequencer's finalize path; subscribe+apply runs on every node so finalized
		// blocks reach the whole fleet (not just the sequencer's connected committee),
		// each verified through the same fail-closed admitZKBlock gate.
		blockgossip.Start(ctx, globalPubSub.GetGossipPubSub())

		// Subscribe to the dedicated L1 commit channel at startup so this node
		// receives L1Commit/L1CommitRange broadcasts from the sequencer. This
		// topic is persistent — unlike the consensus channel, it is never
		// unsubscribed at the end of a consensus round (END_PUBSUB).
		go func() {
			svc := MsgPassingService.NewSubscriptionService(globalPubSub.GetGossipPubSub())
			if subErr := svc.HandleStreamSubscriptionRequest(ctx, config.PubSub_L1CommitChannel); subErr != nil {
				fmt.Printf("⚠️  Failed to subscribe to L1 commit channel at startup: %v\n", subErr)
			} else {
				fmt.Println("✅ Subscribed to L1 commit channel at startup")
			}
		}()
	}

	// Legacy pool-client acquisition removed: storage goes through the
	// process-wide ThebeHandle (DB_OPs.SetGlobalHandle above); helpers
	// take a nil conn and resolve getHandle(nil) internally.

	// Legacy follow mode (migration from main): keep this node applying the
	// mainnet sequencer's blocks until the cutover. See messaging/legacy_follow.go.
	if cfg.Consensus.LegacyFollow.Enabled {
		follower, lerr := thebesync.NewLegacyFollower(n.Host, cfg.Consensus.LegacyFollow)
		if lerr != nil {
			fmt.Fprintf(os.Stderr, "FATAL legacy follow: %v\n", lerr) //nolint:forbidigo // CLI output: fatal boot error printed before exit; the logger may not be up yet.
			os.Exit(1)
		}
		messaging.SetLegacyCatchUpNudge(follower.Nudge)
		if err := goMaybeTracked(MainLM, GRO.MainAM, GRO.MainLM, GRO.LegacyFollowThread, func(ctx context.Context) error {
			follower.Run(ctx)
			return nil
		}); err != nil {
			fmt.Fprintf(os.Stderr, "FATAL legacy follow: could not start: %v\n", err) //nolint:forbidigo // CLI output: fatal boot error printed before exit.
			os.Exit(1)
		}
		if logger := mainLogger(); logger != nil {
			logger.Info(context.Background(), "[legacy-follow] following the main-branch sequencer",
				ion.String("main_sequencer", cfg.Consensus.LegacyFollow.MainSequencer),
				ion.Uint64("until_height", cfg.Consensus.LegacyFollow.UntilHeight))
		}
	}

	// Sync engine: ThebeSync (FastSync v4). FastsyncV2 is retired — serving is via
	// the thebesync handlers registered in node.go, catch-up via thebesync.CatchUp.
	if !cfg.FastSync.Enabled {
		log.Info().Msg("[Sync] disabled by config — sync monitor not started")
	}

	// Legacy interop: register the retired FastsyncV2 (/fastsync/v1) SERVING
	// handlers so legacy ImmuDB + old-FastSync nodes can still pull. Set
	// serve_legacy=true ONLY on the sequencer — the sole authoritative source
	// legacy nodes sync from. Serve-only: this path never pulls. The engine object
	// is retained so its stream handlers stay live for the node's lifetime.
	if cfg.FastSync.ServeLegacy {
		if legacyServer, err := FastsyncV2.NewFastsyncV2(ctx, n.Host, cfg.FastSync.SyncTimeout); err != nil {
			log.Error().Err(err).Msg("[FastSync-legacy] failed to register /fastsync/v1 serving handlers")
		} else {
			legacyFastsyncServer = legacyServer
			log.Info().Msg("[FastSync-legacy] serving /fastsync/v1 for legacy ImmuDB nodes (sequencer)")
		}
	}

	// SeedMonitor: every node with sync enabled reports its Merkle root to the
	// seednode periodically (outbound only, no DB writes ever).
	// ReconcileFunc is only wired when enable_catchup=true — never set on the sequencer.
	// enable_pulling guards CLI pull commands and the reconcile path independently.
	// Stage 6 (docs/JMDN-CRDT-VOTE-MIGRATION-LLD.md §8): register the vote-CRDT
	// compaction hook unconditionally, BEFORE the sync-monitor wiring below,
	// which is gated behind FastSync.Enabled + a configured seed node + a
	// live seednode client + syncMonitor.Start succeeding — any one of which
	// failing must not also silently disable compaction. Compaction bounds
	// THIS node's own vote-CRDT memory growth and has nothing to do with
	// whether it talks to a seednode. If the sync-monitor block below does
	// start successfully, it composes with this hook rather than overwriting
	// it (DB_OPs.SetLatestBlockAdvanceHook holds exactly one function).
	voteCompactionHook := startVoteCRDTCompactionHook(ctx)
	DB_OPs.SetLatestBlockAdvanceHook(voteCompactionHook)
	// A tip read that found a stored, applied block above the recorded tip
	// (its latest_block and applied-anchor writes both failed) reports here.
	DB_OPs.SetTipRepairHook(func(from, to uint64, recordErr error) {
		logger := mainLogger()
		if logger == nil {
			return
		}
		if recordErr != nil {
			logger.Error(context.Background(), "data-complete tip repaired, but the latest_block marker could not be written", recordErr,
				ion.Uint64("recorded_tip", from), ion.Uint64("repaired_tip", to))
			return
		}
		logger.Warn(context.Background(), "data-complete tip repaired over stored, applied blocks",
			ion.Uint64("recorded_tip", from), ion.Uint64("repaired_tip", to))
	})

	// Phase A4.2 (docs/A4-REPUTATION-WEIGHTING-PLAN.md): push observed
	// reputation to the seed as peer.Weights, independently of FastSync/the
	// sync monitor, for the same reason compaction is registered
	// unconditionally above — this has nothing to do with whether this node
	// pulls from a seed for sync. Only meaningful when a seed is configured;
	// startReputationSeedPusher itself no-ops (with a log line) on a nil
	// client, and PushReputationWeights no-ops per-tick on every node that
	// isn't the sequencer. See seednode/sequencer_reputation_push.go's PHASE
	// A4.2 CAVEAT for what this does and does not guarantee today.
	if cfg.Network.SeedNode != "" {
		if reputationSeedClient, err := seednode.NewClient(cfg.Network.SeedNode); err != nil {
			log.Error().Err(err).Msg("[ReputationPush] failed to create seednode client — reputation push disabled")
		} else {
			startReputationSeedPusher(ctx, reputationSeedClient)
		}
	} else {
		log.Warn().Msg("[ReputationPush] cfg.network.seed_node not set — reputation push disabled")
	}

	var syncMonitor *syncmonitor.Monitor
	if cfg.FastSync.Enabled {
		if cfg.Network.SeedNode == "" {
			// Fallback fix: no seednode configured means the periodic
			// syncmonitor.Monitor below (which needs a SeedReporter) never got
			// built here, and before this branch nothing else periodic ran
			// either — catch-up only fired REACTIVELY, from
			// messaging.checkLinkage's height-gap detection on a NEWLY
			// ARRIVED block. A node whose block delivery silently stalled
			// (peers stopped forwarding, its own subscription died, a brief
			// partition) had no path back, because the very mechanism meant
			// to notice needed a block to arrive to run at all. Peer
			// connectivity heartbeats (node/nodemanager.go) do not help
			// either — they check the connection, never whether blocks are
			// still flowing over it.
			//
			// thebesync.PeerReporter closes that gap by sampling connected
			// peers directly for their head instead of a seednode, so this
			// reuses the SAME Monitor and all of its existing hardening
			// (jitter, propagation guard, consecutive threshold, adaptive
			// interval, single-flight reconcile) — only the reporter differs.
			log.Warn().Msg("[SyncMonitor] cfg.network.seed_node not set — using peer-sampled fallback (no seednode)")

			reporter := thebesync.PeerReporter{Host: n.Host}
			syncMonitor = syncmonitor.New(thebesync.ChainReporter{}, reporter, cfg.FastSync.SyncCheckInterval)

			// Only wire reconciliation on non-sequencer nodes, exactly as the
			// seednode-backed branch below does: the sequencer sets
			// enable_catchup=false — it is authoritative and never catches up
			// from peers.
			if cfg.FastSync.EnableCatchup {
				syncMonitor.SetReconcileFunc(func(rctx context.Context, peers []syncmonitor.PeerInfo) error {
					if len(peers) == 0 {
						return fmt.Errorf("[ReconcileFunc-peer] peer sample returned no good peers")
					}
					// Tip before any attempt, so a CatchUp that returns without
					// applying anything can be told from one that advanced us.
					tipBefore, _, tipErr := thebesync.ChainReporter{}.TipState(rctx)
					for _, p := range peers {
						if len(p.Multiaddrs) == 0 {
							log.Warn().Str("peer", p.PeerID).Msg("[ReconcileFunc-peer] peer has no multiaddrs, skipping")
							continue
						}
						targetMultiaddr := p.Multiaddrs[0] + "/p2p/" + p.PeerID
						log.Info().
							Str("peer", p.PeerID).
							Str("addr", targetMultiaddr).
							Msg("[ReconcileFunc-peer] attempting catchup (no seednode)")
						reached, err := thebesync.CatchUp(rctx, n.Host, targetMultiaddr)
						if err != nil {
							log.Warn().Err(err).Str("peer", p.PeerID).Msg("[ReconcileFunc-peer] peer failed, trying next")
							continue
						}
						// Slot-restart recovery, fast-sync half — same reasoning
						// as the seednode-backed branch below: bulk catch-up
						// writes bypass the live commit hooks, so re-running
						// recovery against the now-populated local tip is what
						// actually seeds it.
						//
						// Runs on ANY error-free catch-up, including one that
						// applied nothing, and BEFORE the progress check below:
						// these two loops are its only call sites outside
						// startup, and it is documented as safe to call any
						// number of times, so a no-op round must not take its
						// retry away.
						if err := messaging.EnsureSlotStoreRecovered(slotStoreRecoveryGetTip); err != nil {
							log.Error().Err(err).Msg("[ReconcileFunc-peer] slot recovery after catchup failed — this node remains blocked from voting/proposing")
						}
						if !catchUpAdvanced(reached, tipBefore, tipErr) {
							mainLogger().Warn(rctx, "[ReconcileFunc-peer] peer served no new blocks, trying next",
								ion.Uint64("reached", reached), ion.Uint64("tip", tipBefore), ion.String("peer", p.PeerID))
							continue
						}
						mainLogger().Info(rctx, "[ReconcileFunc-peer] catchup succeeded", ion.String("peer", p.PeerID))
						return nil
					}
					return fmt.Errorf("[ReconcileFunc-peer] all %d sampled peer(s) failed catchup", len(peers))
				})

				// Same nudge the seednode-backed branch wires below: when the
				// block-propagation linkage check detects a height gap, run an
				// immediate check instead of waiting for the next periodic
				// tick. Best-effort; the gap block is rejected regardless.
				localMonitor := syncMonitor
				messaging.SetCatchUpRequester(func(fromBlock uint64) {
					if localMonitor == nil {
						return
					}
					log.Info().Uint64("from_block", fromBlock).Msg("height gap detected — triggering peer-sampled catch-up (no seednode)")
					localMonitor.RequestCheck()
				})
			}

			if err := syncMonitor.Start(ctx); err != nil {
				log.Error().Err(err).Msg("[SyncMonitor] peer-sampled fallback failed to start — continuing without any periodic check")
				syncMonitor = nil
			} else {
				log.Info().
					Bool("catchup", cfg.FastSync.EnableCatchup).
					Dur("interval", cfg.FastSync.SyncCheckInterval).
					Msg("[SyncMonitor] started (peer-sampled fallback, no seednode)")
			}
		} else {
			selfPeerID := n.Host.ID().String()
			// F5: sign this node's block-state reports with its own identity key.
			if sk := n.Host.Peerstore().PrivKey(n.Host.ID()); sk != nil {
				seednode.SetSelfSignKey(sk)
			}
			seedCli, err := seednode.NewClient(cfg.Network.SeedNode)
			if err != nil {
				log.Error().Err(err).Msg("[SyncMonitor] failed to create seednode client — sync monitor disabled")
			} else {
				reporter := syncmonitor.NewSeednodeReporter(seedCli, selfPeerID)
				// Thebe-native reporter: reports (tip height, tip StateRoot) — an
				// O(1) cumulative commitment — instead of the retired MMR fingerprint.
				syncMonitor = syncmonitor.New(thebesync.ChainReporter{}, reporter, cfg.FastSync.SyncCheckInterval)

				// Only wire reconciliation on non-sequencer nodes.
				// The sequencer sets enable_catchup=false — it is the authoritative source,
				// it never catches up from peers.
				if cfg.FastSync.EnableCatchup {
					fromBlock := cfg.FastSync.CatchUpFromBlock
					syncMonitor.SetReconcileFunc(func(rctx context.Context, peers []syncmonitor.PeerInfo) error {
						if len(peers) == 0 {
							return fmt.Errorf("[ReconcileFunc] seednode returned no good peers")
						}
						// Tip before any attempt — see the peer-sampled branch above.
						tipBefore, _, tipErr := thebesync.ChainReporter{}.TipState(rctx)
						for _, p := range peers {
							if len(p.Multiaddrs) == 0 {
								log.Warn().Str("peer", p.PeerID).Msg("[ReconcileFunc] peer has no multiaddrs, skipping")
								continue
							}
							targetMultiaddr := p.Multiaddrs[0] + "/p2p/" + p.PeerID
							log.Info().
								Str("peer", p.PeerID).
								Str("addr", targetMultiaddr).
								Uint64("from_block", fromBlock).
								Msg("[ReconcileFunc] attempting catchup")
							// ThebeSync (FastSync v4) log-shipping catch-up replaces the
							// FastsyncV2 Merkle-bisection path. It auto-detects the range
							// from the local tip, so fromBlock is no longer passed.
							reached, err := thebesync.CatchUp(rctx, n.Host, targetMultiaddr)
							if err != nil {
								log.Warn().Err(err).Str("peer", p.PeerID).Msg("[ReconcileFunc] peer failed, trying next")
								continue
							}
							// Slot-restart recovery, fast-sync half
							// (docs/COMMITTEE-SNAPSHOT-FREEZE-TODO.md item 8,
							// point 5): bulk catch-up writes bypass the live
							// commit hooks entirely (slot_store.go's own
							// documented scope), so DefaultSlotStore.haveCommitted
							// is still false here even after this node just
							// wrote thousands of blocks — re-running recovery
							// against the now-populated local tip is what
							// actually seeds it. No-ops if this node is
							// already live (e.g. it was never behind and this
							// reconcile was a no-op tick).
							// Runs on ANY error-free catch-up, including one that
							// applied nothing, and BEFORE the progress check
							// below: these two loops are its only call sites
							// outside startup, so a no-op round must not take
							// its retry away.
							if err := messaging.EnsureSlotStoreRecovered(slotStoreRecoveryGetTip); err != nil {
								log.Error().Err(err).Msg("[ReconcileFunc] slot recovery after catchup failed — this node remains blocked from voting/proposing")
							}
							if !catchUpAdvanced(reached, tipBefore, tipErr) {
								mainLogger().Warn(rctx, "[ReconcileFunc] peer served no new blocks, trying next",
									ion.Uint64("reached", reached), ion.Uint64("tip", tipBefore), ion.String("peer", p.PeerID))
								continue
							}
							mainLogger().Info(rctx, "[ReconcileFunc] catchup succeeded", ion.String("peer", p.PeerID))
							return nil
						}
						return fmt.Errorf("[ReconcileFunc] all %d seednode peers failed catchup", len(peers))
					})

					// When the block-propagation linkage check detects a height
					// gap, nudge the monitor to run an immediate authenticated
					// reconcile (seednode-vetted peers) instead of waiting for the
					// next periodic tick. Best-effort; the gap block is rejected
					// regardless.
					localMonitor := syncMonitor
					messaging.SetCatchUpRequester(func(fromBlock uint64) {
						if localMonitor == nil {
							return
						}
						log.Info().Uint64("from_block", fromBlock).Msg("height gap detected — triggering authenticated catch-up")
						localMonitor.RequestGapCatchUp()
					})
					// The vote path sees the gap first on a node that missed a
					// broadcast (it never receives a block, only vote requests).
					Vote.GapCatchUpHook = messaging.RequestCatchUp
				}

				if err := syncMonitor.Start(ctx); err != nil {
					log.Error().Err(err).Msg("[SyncMonitor] failed to start — continuing without monitor")
					syncMonitor = nil
					if closeErr := seedCli.Close(); closeErr != nil {
						log.Warn().Err(closeErr).Msg("[SyncMonitor] seednode client close error")
					}
				} else {
					log.Info().
						Bool("catchup", cfg.FastSync.EnableCatchup).
						Dur("interval", cfg.FastSync.SyncCheckInterval).
						Msg("[SyncMonitor] started")

					// Event-driven seed reporting: push this node's head to the
					// seednode immediately after a block's state is committed,
					// instead of waiting for the periodic monitor tick. The hook
					// only signals a debounced, async pusher (never blocks the
					// apply path); the periodic timer remains the backstop.
					localMon := syncMonitor
					// TriggerCheckAfterApply, NOT TriggerCheck: the push fires
					// ~750ms after the store, inside runCheck's 30s propagation
					// guard, so TriggerCheck skipped itself on every block and the
					// seednode only ever saw the periodic (1–30 min) report.
					seedPushHook := startSeedBlockHeadPusher(ctx, func(c context.Context) {
						localMon.TriggerCheckAfterApply(c)
					})
					// Compose with the unconditionally-registered Stage 6
					// compaction hook above rather than overwriting it —
					// DB_OPs.SetLatestBlockAdvanceHook holds exactly one
					// function, and voteCompactionHook is already running
					// regardless of whether this branch is ever reached.
					DB_OPs.SetLatestBlockAdvanceHook(func(head uint64) {
						seedPushHook(head)
						voteCompactionHook(head)
					})
					log.Info().Msg("[SeedPush] event-driven block-head reporting wired")
				}
			}
		}
	}

	// Wire the consensus vote gate on every node: a node may be a buddy / cast a
	// vote only if it holds the latest block or trails the sequencer head by at
	// most MessagePassing.MaxConsensusLagBlocks (2); a fresh node (confirmed tip 0)
	// or one 3+ blocks behind must not. On a DB read ERROR the local tip is UNKNOWN
	// (not confirmed-behind) → PERMIT (fail-open): now that the gate is
	// default-ON, a transient read hiccup must not pull a validator out of consensus
	// and stall quorum. The sequencer runs no monitor, so its
	// head is "unknown" here and it votes on the strength of its non-empty chain (it
	// IS the head). headKnown is false during a seednode outage (SeednodeUnreachable)
	// so a transient loss of the head reference does not stall consensus — only a
	// KNOWN gap > 2 abstains. Captured syncMonitor may be nil (no fastsync/seednode).
	gateMonitor := syncMonitor
	MessagePassing.SetConsensusSyncGate(func() bool {
		tip, err := DB_OPs.GetLatestBlockNumber(context.Background(), nil)
		localTipKnown := err == nil
		if err != nil {
			log.Warn().Err(err).Msg("[consensus gate] local tip read failed — permitting vote (fail-open on UNKNOWN local state; confirmed-empty tip 0 still abstains)")
		}
		if gateMonitor == nil {
			return MessagePassing.GateDecision(localTipKnown, tip, 0, false)
		}
		st := gateMonitor.GetStatus()
		// st.HeadAuthenticated is REQUIRED here, not decorative. SequencerHead
		// is ALSO produced by thebesync.PeerReporter on a seedless node, where
		// it is the maximum height claimed by up to 8 unauthenticated peers
		// with no corroboration. Acting on that would let a single peer
		// answering FetchHead with tip+3 push this node past
		// MaxConsensusLagBlocks and make it abstain — removing a validator from
		// quorum for the cost of one lie, and a lie small enough to pass for
		// ordinary propagation lag. Treating an unvouched head as UNKNOWN takes
		// the documented fail-open path instead, which is the same posture this
		// node already adopts during a seednode outage.
		// See syncmonitor.SyncStatus.HeadAuthenticated.
		headKnown := st.SequencerHead > 0 && st.HeadAuthenticated && !st.SeednodeUnreachable
		return MessagePassing.GateDecision(localTipKnown, tip, st.SequencerHead, headKnown)
	})

	// Committee-eligibility source on validator (non-sequencer) nodes. "Validator"
	// is keyed off enable_catchup — validators catch up from peers (true); the
	// sequencer is the authoritative producer and sets it false. This is the SAME
	// discriminator the sync monitor uses above. It is deliberately NOT keyed off
	// the block-generator port, which is set on validators too (fleet-wide), not
	// only on the sequencer — keying off BlockGen silently skipped every validator
	// that runs the block-gen API.
	//
	// The sequencer wires its own pinned source in Sequencer.NewConsensus (called
	// only from the block-production path) and is left untouched here. Every
	// validator needs a source too: the mandatory block-certificate check in
	// admitZKBlock calls messaging.VerifyCertificate, which fails CLOSED without
	// one — so a receiver with no source drops (and stops forwarding) every block.
	// Authority key: the operator pin if set, else trust-on-first-use of the
	// seed-served key (persisted to config/seedAuth.json; override with
	// JMDN_SEED_AUTH_FILE). The verified snapshot is cached, so the seed is queried
	// about once per refresh window, not per block.
	// Wire the authenticated committee sources at STARTUP whenever we have a
	// seednode AND either a pinned authority OR catchup. The pin branch guarantees
	// the reward-address + eligibility sources are set before the first
	// attachAVCConsensusFields on the sequencer too (otherwise reward_split_enabled
	// fails every block closed until the lazy NewConsensus wiring runs). Idempotent
	// with Sequencer/consensus_statemachine.go's NewConsensus wiring — same pinned,
	// authenticated snapshot. The `|| EnableCatchup` arm preserves the prior
	// empty-pin TOFU read path for catchup nodes (CommitteeSourcesAuto pin-or-TOFU).
	// D-26(d)/CON-03: wire the vote-result-requester gate's authoritative
	// source (AVC/BuddyNodes/MessagePassing/consensus_vote_authz.go) here,
	// unconditionally, for every node role (sequencer or buddy) and before
	// branching on role below — the closure itself reads config and the
	// committee-eligibility source LAZILY on each call, not at wiring time,
	// so it does not need WireCommitteeSources or the seed client below to
	// have run first; it only needs to be wired before this node's stream
	// handler can plausibly receive a request (node.NewNode(), earlier in
	// startup than this point), which one unconditional call site here
	// guarantees regardless of which role branch below actually executes.
	MessagePassing.SetAuthorizedRequesterSource(func() (map[peer.ID]struct{}, bool) {
		var committee []peer.ID
		if members, err := messaging.EligibleCommitteePeerIDs(); err == nil {
			committee = make([]peer.ID, 0, len(members))
			for pid := range members {
				if p, decErr := peer.Decode(pid); decErr == nil {
					committee = append(committee, p)
				}
			}
		}
		// Committee resolution failing does not make the whole source
		// indeterminate: the pinned sequencer is a static config value that
		// never depends on live committee resolution, so it is still
		// authorized on its own even during a committee-source hiccup —
		// this is the liveness property the pin exists to provide. ok is
		// always true: an unresolved committee degrades the set (possibly
		// to pin-only, or empty if unpinned too), it never makes the
		// decision indeterminate.
		var pinned peer.ID
		if raw := sequencerid.Get(); raw != "" && raw != sequencerid.Unknown {
			if p, decErr := peer.Decode(raw); decErr == nil {
				pinned = p
			} else {
				log.Error().Err(decErr).Str("configured_value", raw).
					Msg("[D-26d] consensus.sequencer_pinned_peer_id is not a valid peer ID — sequencer will not be authorized via the pin until this is corrected")
			}
		}
		return MessagePassing.AuthorizedRequesterSet(committee, pinned), true
	})

	if cfg.Network.SeedNode != "" && (cfg.Consensus.SeedAuthorityBLSPub != "" || cfg.FastSync.EnableCatchup) {
		if elCli, err := seednode.NewClient(cfg.Network.SeedNode); err != nil {
			log.Error().Err(err).
				Msg("[Committee] seed client init failed — certificate verification stays fail-closed until a source is available")
		} else {
			// Eligibility + reward-address sources from the SAME committeeSource
			// (SAME cached, verified snapshot), so buddy staking-reward fee
			// distribution (R4/R5) derives from the identical authenticated snapshot
			// as vote eligibility. The reward source is a no-op unless
			// consensus.reward_split_enabled is on; when it is, R5's recompute needs
			// this map, and leaving it unset would (correctly) fail closed.
			elFn, rewardFn := elCli.CommitteeSourcesAuto(
				cfg.Consensus.SeedAuthorityBLSPub,
				cfg.Consensus.CommitteeEpochSeconds,
				seednode.SeedAuthPinPath(),
				cfg.Network.SeedNode,
				60*time.Second,
				cfg.Consensus.CommitteeStrictBoundary,
			)
			messaging.SetCommitteeEligibilitySource(elFn)
			messaging.SetRewardAddressSource(rewardFn)
			log.Info().Msg("[Committee] eligibility + reward-address sources wired at startup (pinned or catchup; pin-or-TOFU committee snapshot)")

			// W1 (committee anchor): the seed's current signed snapshot, for the
			// proposer to carry on anchor blocks and for every node's start-up
			// preflight. Previously wired only in Sequencer.WireCommitteeSources,
			// which a pinned sequencer reaches lazily (NewConsensus) - after its
			// first attachAVCConsensusFields - and buddies never reach.
			messaging.SetCommitteeAnchorSource(func(ctx context.Context) (*seedcommittee.CommitteeSnapshot, error) {
				return elCli.FetchCommitteeSnapshot(ctx, 0)
			})
			if messaging.CommitteeAnchoringEnabled() {
				go func() {
					if epoch, members, perr := messaging.PreflightCommitteeAnchorSource(); perr != nil {
						log.Error().Err(perr).Msg("committee anchor preflight FAILED - fix before the chain reaches consensus.committee_anchor_activation_height")
					} else {
						log.Info().Uint64("seed_epoch", epoch).Int("members", members).
							Msg("committee anchor preflight OK: seed snapshot verifies against the pinned authority")
					}
				}()
			}
		}
	} else if !cfg.FastSync.EnableCatchup {
		// SEQUENCER (enable_catchup=false, so the branch above is skipped). Wire
		// the same two sources HERE, at startup, from the pinned snapshot.
		//
		// This was previously left to Sequencer.NewConsensus on the theory that
		// the sequencer "wires its own pinned source in the block-production
		// path". That path wires it too late: Block.processZKBlock calls
		// attachAVCConsensusFields — which needs the reward source whenever
		// consensus.reward_split_enabled is on — BEFORE it constructs the
		// Consensus. The first block therefore failed with "reward-address source
		// not configured (fail closed)" and returned 503 before NewConsensus ran,
		// so the source was never wired for the life of the process and every
		// later block failed identically. Block/grpc_server.go has the same
		// inversion. NewConsensus still calls WireCommitteeSources, so this is
		// belt-and-braces rather than a relocation.
		if Sequencer.WireCommitteeSources(n.Host) {
			log.Info().Msg("[Committee] eligibility + reward-address sources wired on sequencer at startup (pinned committee snapshot)")
		} else {
			log.Warn().
				Bool("reward_split_enabled", cfg.Consensus.RewardSplitEnabled).
				Msg("[Committee] sequencer has no pinned consensus.seed_authority_bls_pub (or no network.seednode) — reward-address source stays UNSET; with reward_split_enabled on, every block fails closed at attachAVCConsensusFields")
		}
	}

	// ── Fallback aggregate store — rebuild from persisted certificates ────────
	//
	// PLACED HERE, NOT WITH SLOT RECOVERY (D-37). It used to sit next to slot
	// recovery, ~400 lines above, which reads naturally — both are "restore
	// in-memory state from committed history" — and was a guaranteed no-op.
	// The replay calls VerifyAndRecordPrevCert, which resolves the eligible
	// pool via fleetCommitteeSnapshotFor -> FleetEligibleForEpoch, and
	// that returns "committee eligibility source not configured (fail closed)"
	// until SetCommitteeEligibilitySource / WireCommitteeSources have run —
	// both of which need n.Host and therefore cannot run before
	// node.NewNode(). So every replayed block failed, `recovered` was always 0,
	// and neither call-site branch printed anything, while up to
	// maxRecoveryScanBlocks "parent certificate failed verification" errors
	// were logged, which reads as tampering rather than a wiring bug.
	//
	// The old position's stated reason — "before node.NewNode() so no live
	// commit hook can race a half-rebuilt store" — does not survive contact
	// with what the race actually costs. defaultAggSigStore is mutex-guarded,
	// so there is no data race; the worst case is a fold running against a
	// partially-rebuilt window, which fails CLOSED, which is the designed
	// outcome for a short window anyway. A small, safe, fail-closed race beats
	// a rebuild that provably never recovers anything.
	//
	// Same placement argument as the checkpoint block below: this needs the
	// committee-eligibility source wired above.
	//
	// Thebe gate: without ThebeDB there is no ExtraData persistence, so there
	// are no durable certificates to replay.
	if cfg.Thebe.Enabled {
		if tip, terr := slotStoreRecoveryGetTip(); terr == nil && tip != nil {
			recovered, rerr := messaging.RecoverAggSigStoreAtStartup(
				tip.Slot, tip.BlockNumber,
				func(height uint64) (*config.ZKBlock, error) {
					return DB_OPs.GetZKBlockByNumber(nil, height)
				})
			switch {
			case rerr != nil:
				log.Error().Err(rerr).Msg("fallback recovery: rebuilding the aggregate store failed — a fallback epoch may fail closed on this node until enough in-window blocks commit")
			case recovered > 0:
				fmt.Printf("✅ fallback aggregate store rebuilt (%d window slot(s)) from persisted certificates\n", recovered)
			default:
				// Explicit: D-37 was invisible precisely because zero was
				// indistinguishable from "not run". Never let that recur.
				log.Info().Msg("fallback recovery: no in-window certificates were replayed (expected when the collection window has only just opened, or when JMDN_AVC_AGG_CERT is off)")
			}
		}

		// ── Entropy restart recovery (RANDAO reveals, mix(e), VDF sealing) ──
		// Same placement argument as the aggregate rebuild above: replaying a
		// block verifies its parent certificate and resolves the entropy
		// committee, both of which need the committee sources wired above; and
		// the beacon was installed (and rehydrated from disk) earlier. Always
		// disarms the decision gate armed next to slot recovery.
		entropyLog := mainLogger()
		var entropyTipHeight uint64
		entropyTip, entropyTipErr := slotStoreRecoveryGetTip()
		entropyHaveTip := entropyTipErr == nil && entropyTip != nil
		if entropyHaveTip {
			entropyTipHeight = entropyTip.BlockNumber
		} else if entropyTipErr != nil && !errors.Is(entropyTipErr, messaging.ErrNoCommittedBlock) && entropyLog != nil {
			entropyLog.Error(ctx, "entropy recovery: cannot read the committed tip — skipping replay", entropyTipErr)
		}
		rep, rerr := messaging.RunEntropyStartupRecovery(beaconInstalled, entropyTipHeight, entropyHaveTip,
			func(height uint64) (*config.ZKBlock, error) { return DB_OPs.GetZKBlockByNumber(nil, height) })
		if entropyLog != nil {
			if rerr != nil {
				entropyLog.Error(ctx, "entropy recovery: replay failed — the current epoch's mix may be missing or differ on this node until the next epoch; VDF proof recovery from peers still applies", rerr)
			} else if rep.Blocks > 0 {
				entropyLog.Info(ctx, "entropy recovery: reveals, certificates and epoch decisions replayed from committed blocks",
					ion.Uint64("tip_height", rep.TipHeight), ion.Uint64("tip_slot", rep.TipSlot),
					ion.Uint64("from_height", rep.FromHeight), ion.Uint64("from_epoch", rep.FromEpoch), ion.Uint64("tip_epoch", rep.TipEpoch),
					ion.Int("blocks", rep.Blocks), ion.Int("mixes_restored", rep.MixesRestored),
					ion.Bool("sealing_resumed", rep.Resumed), ion.Uint64("resumed_epoch", rep.ResumedEpoch))
			}
		}
	}

	// ── Committee-signed chain-head checkpoints (Option A anchor) ─────────────
	// Placed here (not right after the KV handle) deliberately: the boot
	// verifier resolves committee keys via messaging.AuthorizedCommittee, which
	// needs the committee-eligibility source wired above.
	//
	// Boot gate: verify the recomputed canonical head against the latest
	// signed checkpoint, walking only the log after the floor checkpoint
	// (from seq 0 when there is no floor), with a floor from
	// checkpoint.floor_file / checkpoint.min_seq so a rolled-back store or
	// deleted checkpoint keys are caught. fail-closed policy is config-gated.
	//   - error         → log.Fatal when boot_fail_closed, else log.Error+continue
	//   - (false, nil)  → no checkpoint and no floor: info
	//   - (true, nil)   → verified (floor raised): info
	//
	// Sequencer discriminator: enable_catchup==false marks the authoritative
	// producer (same discriminator the sync monitor + committee-source wiring
	// use). Every node signs checkpoints of its own log; the sequencer may not
	// run the light storage profile.
	isSequencer := !cfg.FastSync.EnableCatchup
	if err := cfg.ValidateStorage(isSequencer); err != nil {
		if logger := mainLogger(); logger != nil {
			logger.Error(context.Background(), "[storage] invalid storage settings — refusing to start", err)
		}
		os.Exit(1)
	}
	if cfg.Checkpoint.Enabled && checkpointKV != nil {

		// Resolve the floor file once so every log line names the real path; a
		// relative path depends on the working directory.
		floorFile := cfg.Checkpoint.FloorFile
		if floorFile != "" {
			if abs, absErr := filepath.Abs(floorFile); absErr == nil {
				floorFile = abs
			}
		}

		// The signer key: the configured pin, else this node's own BLS key.
		// No manual copy step; an explicit pin in jmdn.yaml still wins.
		signerPub, signerSource := messaging.ResolveCheckpointSigner(cfg.Checkpoint.SignerBLSPub)

		verified, verr := messaging.CheckpointBootGate(context.Background(), checkpointKV,
			messaging.CheckpointSigVerifierFor(signerPub), floorFile, cfg.Checkpoint.MinSeq,
			12, 10*time.Second)
		switch {
		case verr != nil && cfg.Checkpoint.BootFailClosed:
			log.Fatal().Err(verr).Msg("[checkpoint] boot verification FAILED (fail-closed) — refusing to start on a chain that does not match its signed checkpoint. If this node's BLS key was rotated, boot once with checkpoint.boot_fail_closed: false (see GETTING_STARTED \"Rotating the signing key\")")
		case verr != nil:
			log.Error().Err(verr).Msg("[checkpoint] boot verification failed (boot_fail_closed=false) — continuing; the canonical log does NOT match its signed checkpoint")
		case !verified:
			log.Info().Msg("[checkpoint] no checkpoint of this node's own and no floor — boot gate skipped")
		default:
			log.Info().Str("floor_file", floorFile).Msg("[checkpoint] boot verification passed — canonical head matches its signed checkpoint")
		}

		// Wire the per-committed-block signing hook (every node signs its own
		// log; no-op when the cadence does not fire).
		messaging.EnableCheckpointSigning(checkpointKV, cfg.Checkpoint.Enabled, cfg.Checkpoint.CadenceBlocks, n.Host.ID().String(), floorFile, signerPub)
		log.Info().
			Bool("sequencer", isSequencer).
			Str("signer_source", signerSource).
			Str("signer_bls_pub", signerPub).
			Uint64("cadence_blocks", cfg.Checkpoint.CadenceBlocks).
			Str("floor_file", floorFile).
			Str("storage_profile", cfg.Storage.Profile).
			Msg("[checkpoint] chain-head checkpoint feature enabled")

		// The boot gate checked only the log after the floor checkpoint; on a
		// node that keeps the whole log, re-walk it from seq 0 off the boot path.
		if cfg.Checkpoint.BackgroundFullVerify && !cfg.Storage.IsLight() {
			verify := messaging.CheckpointSigVerifierFor(signerPub)
			if err := goMaybeTracked(MainLM, GRO.MainAM, GRO.MainLM, GRO.CheckpointFullVerifyThread, func(ctx context.Context) error {
				messaging.StartBackgroundFullVerify(ctx, checkpointKV, verify)
				return nil
			}); err != nil {
				if logger := mainLogger(); logger != nil {
					logger.Error(context.Background(), "Failed to start GRO goroutine", err, ion.String("thread", GRO.CheckpointFullVerifyThread))
				}
			}
		}

		// Light profile: prune the canonical log below a checkpoint at or
		// below the floor, keeping about light_keep_blocks blocks.
		if cfg.Storage.IsLight() {
			keep, every := cfg.Storage.LightKeepBlocks, cfg.Storage.PruneInterval
			if err := goMaybeTracked(MainLM, GRO.MainAM, GRO.MainLM, GRO.LightLogPrunerThread, func(ctx context.Context) error {
				messaging.RunLightLogPruner(ctx, checkpointKV, floorFile, keep, every)
				return nil
			}); err != nil {
				if logger := mainLogger(); logger != nil {
					logger.Error(context.Background(), "Failed to start GRO goroutine", err, ion.String("thread", GRO.LightLogPrunerThread))
				}
			}
			if logger := mainLogger(); logger != nil {
				logger.Info(context.Background(), "[storage] light profile: canonical log older than light_keep_blocks is pruned",
					ion.Uint64("light_keep_blocks", keep), ion.Duration("prune_interval", every))
			}
		}
	}

	// Initialize Yggdrasil messaging if enabled
	if cfg.Network.Yggdrasil {
		initYggdrasilMessaging(ctx)
		mainLogger().Info(context.Background(), fmt.Sprintf("Yggdrasil messaging enabled on port %d", directMSG.YggdrasilPort))
	}

	// Display node identity
	fmt.Println(config.ColorGreen+"Yggdrasil Global IPv6 Full Peer Address:"+config.ColorReset, "/ip6/"+config.Yggdrasil_Address+"/tcp/15000/p2p/"+n.Host.ID().String())

	fmt.Println(config.ColorGreen+"Node ID:"+config.ColorReset, n.Host.ID().String())
	fmt.Println("Addresses:")
	for _, addr := range n.Host.Addrs() {
		fmt.Printf("  %s/p2p/%s\n", addr, n.Host.ID().String())
	}

	if cfg.Network.Mempool == "" {
		log.Printf("No mempool gRPC address provided; cannot proceed.")
		shutdown.ShutdownAndExit(true) // startup failed; see "Error starting node" above
	}

	address := cfg.Network.Mempool
	if err := Block.InitMempoolClient(logger_ctx, address); err != nil {
		log.Printf("Failed to connect to mempool: %v", err)
	}
	shutdown.RegisterFunc("mempool client", time.Second, Block.CloseMempoolClient)

	// Initialize routing client to the same address as mempool
	_, err = Block.NewRoutingServiceClient(address)
	if err != nil {
		log.Printf("Failed to connect to routing service: %v", err)
	} else {
		log.Printf("Routing client initialized successfully")
	}

	// Transaction-status resolution (default-off). Wired here, after the routing
	// client exists and before StartFacadeServer, so the RPC facade sees a
	// resolver that can already reach the mempool.
	initTxStatus(cfg)

	// Initialize node manager
	nodeManager, err = node.NewNodeManagerWithLogger(n)
	if err != nil {
		fmt.Printf("Failed to initialize node manager: %v\n", err)
		shutdown.ShutdownAndExit(true) // startup failed; see "Error starting node" above
	}
	// Debugging
	fmt.Println("Node manager initialized successfully")

	nodeManager.StartHeartbeat(cfg.Network.HeartbeatInterval)
	shutdown.RegisterFunc("node manager", time.Second, nodeManager.Shutdown)

	// DID propagation (/gossipnode/did/2.0.0) is retired and its protocol ID
	// deleted: it let any peer write an account row on every node, unsigned.
	// Never re-add a handler for it. Accounts are created only by block
	// application, by their first incoming transfer.

	// The contract push protocol (config.ContractPropagationProtocol) is not
	// registered. Nothing sends it since push propagation was retired (see
	// messaging/ContractPropagation.go), and its handler accepted a message from
	// any peer, stored the ABI and deployer first-writer-wins, and re-flooded it
	// to every peer under a sender-chosen ID.
	// Pull-on-demand: peers can request missed contract metadata from us
	n.Host.SetStreamHandler(config.ContractPullProtocol, saferun.Stream(string(config.ContractPullProtocol), messaging.HandleContractPullStream))

	if err := messaging.InitContractPropagation(); err != nil {
		mainLogger().Error(context.Background(), "Failed to initialize contract propagation", err)
	}

	// We'll initialize the DID system in the DID server to avoid blocking main
	// Start DID server only when port > 0 (optional on non-resolver nodes)
	if cfg.Ports.DID > 0 {
		if err := goMaybeTracked(MainLM, GRO.MainAM, GRO.MainLM, GRO.DIDThread, func(ctx context.Context) error {
			didAddr := fmt.Sprintf("%s:%d", cfg.Binds.DID, cfg.Ports.DID)
			mainLogger().Info(context.Background(), "Starting DID gRPC server", ion.String("address", didAddr))
			if err := startDIDServer(ctx, n.Host, didAddr); err != nil {
				fmt.Println("Failed to start DID gRPC server:", err)
				mainLogger().Error(context.Background(), "Failed to start DID gRPC server", err)
			}
			return nil
		}); err != nil {
			mainLogger().Error(context.Background(), "Failed to start GRO goroutine", err, ion.String("thread", GRO.DIDThread))
		}
	}

	// Proposal ingress (HTTP or gRPC) runs the sequencer's same-block hold-back
	// below consensus.contract_value_rules_height; warn once if that is every
	// block (height 0).
	if cfg.Ports.BlockGen > 0 || cfg.Ports.BlockGRPC > 0 {
		Block.WarnIfProposalHoldBackActive(context.Background())
	}

	if cfg.Ports.BlockGen > 0 {
		if err := goMaybeTracked(MainLM, GRO.MainAM, GRO.MainLM, GRO.BlockgenThread, func(ctx context.Context) error {
			mainLogger().Info(context.Background(), fmt.Sprintf("Starting block generator on port %d", cfg.Ports.BlockGen))
			fmt.Printf("\nBlock generator available at http://localhost:%d\n", cfg.Ports.BlockGen)
			if err := Block.StartserverWithContext(ctx, cfg.Binds.BlockGen, cfg.Ports.BlockGen, n.Host, cfg.Network.ChainID); err != nil {
				mainLogger().Error(context.Background(), "Block generator server stopped", err)
			}
			return nil
		}); err != nil {
			mainLogger().Error(context.Background(), "Failed to start GRO goroutine", err, ion.String("thread", GRO.BlockgenThread))
		}
	}

	if cfg.Ports.BlockGRPC > 0 {
		if err := goMaybeTracked(MainLM, GRO.MainAM, GRO.MainLM, GRO.BlockgRPCThread, func(ctx context.Context) error {
			mainLogger().Info(context.Background(), "Starting block gRPC server", ion.Int("port", cfg.Ports.BlockGRPC))
			fmt.Printf("\nBlock gRPC server available at localhost:%d\n", cfg.Ports.BlockGRPC)
			if err := Block.StartGRPCServer(cfg.Ports.BlockGRPC, n.Host, cfg.Network.ChainID); err != nil {
				mainLogger().Error(context.Background(), "Failed to start block gRPC server", err)
			}
			return nil
		}); err != nil {
			mainLogger().Error(context.Background(), "Failed to start GRO goroutine", err, ion.String("thread", GRO.BlockgRPCThread))
		}
	}

	// Start internal gETH server if port > 0
	if cfg.Ports.Geth > 0 {
		if err := goMaybeTracked(MainLM, GRO.MainAM, GRO.MainLM, GRO.GETHgRPCThread, func(ctx context.Context) error {
			mainLogger().Info(context.Background(), "Starting internal gETH gRPC server", ion.Int("port", cfg.Ports.Geth))
			if err := gETH.StartGRPC(cfg.Ports.Geth, cfg.Network.ChainID); err != nil {
				mainLogger().Error(context.Background(), "Failed to start gETH gRPC server", err)
			}
			return nil
		}); err != nil {
			mainLogger().Error(context.Background(), "Failed to start GRO goroutine", err, ion.String("thread", GRO.GETHgRPCThread))
		}
	}

	// Start integrated Smart Contract server if port > 0
	if cfg.Ports.Smart > 0 {
		if err := goMaybeTracked(MainLM, GRO.MainAM, GRO.MainLM, GRO.SmartContractThread, func(ctx context.Context) error {
			mainLogger().Info(context.Background(), "Starting integrated Smart Contract gRPC server", ion.Int("port", cfg.Ports.Smart))
			didAddr := fmt.Sprintf("%s:%d", cfg.Binds.DID, cfg.Ports.DID)
			if err := SmartContract.StartIntegratedServer(ctx, cfg.Ports.Smart, cfg.Network.ChainID, cfg.Ports.Geth, didAddr, cfg.Ports.BlockGen, cas); err != nil {
				mainLogger().Error(context.Background(), "Failed to start Smart Contract integrated server", err)
			}
			return nil
		}); err != nil {
			mainLogger().Error(context.Background(), "Failed to start GRO goroutine", err, ion.String("thread", GRO.SmartContractThread))
		}
	}

	// Register with seed node gRPC if URL is provided
	if cfg.Network.SeedNode != "" {
		fmt.Printf("Registering with seed node gRPC: %s\n", cfg.Network.SeedNode)
		seedClient, err := seednode.NewClient(cfg.Network.SeedNode)
		if err != nil {
			fmt.Printf("Failed to create seed node client: %v\n", err)
			mainLogger().Error(context.Background(), "Failed to create seed node client", err)
		} else {
			shutdown.Register("seed client", 2*time.Second, seedClient.Close)

			// Register this peer with the seed node (with or without alias)
			if cfg.Node.Alias != "" {
				fmt.Printf("Registering with alias: %s\n", cfg.Node.Alias)
				err = seedClient.RegisterPeerWithAlias(n.Host, cfg.Node.Alias)
				if err != nil {
					fmt.Printf("Failed to register with seed node using alias: %v\n", err)
					mainLogger().Error(context.Background(), "Failed to register with seed node using alias", err)
				} else {
					fmt.Printf("Successfully registered with seed node using alias '%s'\n", cfg.Node.Alias)
					mainLogger().Info(context.Background(), "Successfully registered with seed node using alias", ion.String("alias", cfg.Node.Alias))
				}
			} else {
				err = seedClient.RegisterPeer(n.Host)
				if err != nil {
					fmt.Printf("Failed to register with seed node: %v\n", err)
					mainLogger().Error(context.Background(), "Failed to register with seed node", err)
				} else {
					fmt.Println("Successfully registered with seed node")
					mainLogger().Info(context.Background(), "Successfully registered with seed node")
				}
			}

			// Perform neighbor discovery after successful registration
			fmt.Println("\n🔍 Starting neighbor discovery process...")
			err = seedClient.DiscoverAndAddNeighbors(n.Host, nodeManager)
			if err != nil {
				fmt.Printf("⚠️  Neighbor discovery failed: %v\n", err)
				mainLogger().Error(context.Background(), "Neighbor discovery failed", err)
			} else {
				fmt.Println("✅ Neighbor discovery completed successfully")
				mainLogger().Info(context.Background(), "Neighbor discovery completed successfully")
			}
		}
	}

	if cfg.Ports.API > 0 {
		if err := goMaybeTracked(MainLM, GRO.MainAM, GRO.MainLM, GRO.ExplorerThread, func(ctx context.Context) error {
			mainLogger().Info(context.Background(), fmt.Sprintf("Starting Explorer API on port %d", cfg.Ports.API))
			fmt.Printf("\nExplorer API available at http://localhost:%d/api\n", cfg.Ports.API)

			// Initialize API server
			apiAddr := fmt.Sprintf("%s:%d", cfg.Binds.API, cfg.Ports.API)
			if err := StartAPIServer(ctx, apiAddr); err != nil {
				mainLogger().Error(context.Background(), "Failed to start API server", err)
			}
			return nil
		}); err != nil {
			mainLogger().Error(context.Background(), "Failed to start GRO goroutine", err, ion.String("thread", GRO.ExplorerThread))
		}
	}

	cmdHandler := &cli.CommandHandler{
		Node:            n,
		NodeManager:     nodeManager,
		SeedNode:        cfg.Network.SeedNode,
		EnableYggdrasil: cfg.Network.Yggdrasil,
		ChainID:         cfg.Network.ChainID,
		FacadePort:      cfg.Ports.Facade,
		WSPort:          cfg.Ports.WS,
		PullAllowed:     cfg.FastSync.EnablePulling,
	}

	if cfg.Ports.Facade > 0 {
		fmt.Printf("Starting gETH Facade server on port %d\n", cfg.Ports.Facade)
		StartFacadeServer(
			cfg.Binds.Facade,
			cfg.Ports.Facade,
			cfg.Binds.ThebeDebug,
			cfg.Ports.ThebeDebug,
			cfg.Network.ChainID,
			cfg.Ports.Smart,
			syncMonitor,
		)
	}

	if cfg.Ports.WS > 0 {
		fmt.Printf("Starting gETH WSServer on port %d\n", cfg.Ports.WS)
		StartWSServer(cfg.Binds.WS, cfg.Ports.WS, cfg.Network.ChainID, cfg.Ports.Smart)
	}

	// Startup is complete and every long-lived resource is registered. From
	// here a shutdown closes them; before here it leaves them open (main may
	// still be opening and using them).
	shutdown.MarkStarted()

	// Start CLI without timeout - run indefinitely
	// Only start CLI when port > 0 (disabled by default per jmdn_default.yaml)
	done := make(chan error, 1)
	if cfg.Ports.CLI > 0 {
		if err := goMaybeTracked(MainLM, GRO.MainAM, GRO.MainLM, GRO.CLIThread, func(ctx context.Context) error {
			done <- cmdHandler.StartCLI(ctx, cfg.Binds.CLI, cfg.Ports.CLI)
			return nil
		}); err != nil {
			mainLogger().Error(context.Background(), "Failed to start GRO goroutine", err, ion.String("thread", GRO.CLIThread))
			done <- err
		}

		// Wait for the CLI to return.
		err := <-done
		if shutdown.InProgress() {
			// A shutdown is running (a signal, or the CLI's stopService) and
			// ends the process itself with the right exit code. GRO cancels
			// the CLI as part of it, which is why the CLI returned. Returning
			// from main here would end the process at once with status 0 and
			// cut that shutdown short (closers, logger flush, exit code).
			select {}
		}
		// The CLI stopped on its own, without a shutdown (it failed to
		// start). Shut down properly instead of returning from main, and exit
		// 1 if the CLI failed, so a supervisor's on-failure restart sees it.
		// ShutdownAndExit carries the same 25s watchdog as the signal path.
		if err != nil {
			mainLogger().Error(context.Background(), "CLI stopped", err)
		}
		shutdown.ShutdownAndExit(err != nil)
	} else {
		mainLogger().Info(context.Background(), "CLI server disabled (port = 0)")
		// Keep the node running even without CLI
		select {}
	}
}
