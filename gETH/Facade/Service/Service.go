package Service

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	block "gossipnode/Block"
	"gossipnode/DB_OPs"
	"gossipnode/Security"
	"gossipnode/config"
	"gossipnode/config/version"
	"gossipnode/gETH/Facade/Service/Types"
	Utils "gossipnode/gETH/Facade/Service/utils"

	"gossipnode/SmartContract/pkg/client"
	scTracer "gossipnode/SmartContract/pkg/tracer"
	smartcontractpb "gossipnode/SmartContract/proto"

	"github.com/JupiterMetaLabs/ion"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ServiceImpl implements the Service interface
type ServiceImpl struct {
	ChainIDValue int
	// scClient, when set, is used instead of the node's in-process contract
	// client (client.Default); tests set it.
	scClient *client.Client
}

// NewService creates a new service implementation. Contract methods
// (eth_call, eth_estimateGas, eth_getCode, eth_getStorageAt, solc_compile)
// use the in-process contract client the node registers at start-up.
func NewService(chainID int) Service {
	return &ServiceImpl{ChainIDValue: chainID}
}

// errContractsUnavailable is returned by every contract method while the
// in-process contract client is not registered (before start-up finishes,
// when the contract service failed to start, or after shutdown).
var errContractsUnavailable = errors.New("SmartContract client not initialized")

// errContractCodeRead is returned when a contract-code read fails for a reason
// other than "no code"; the cause is logged, not sent to the RPC caller.
var errContractCodeRead = errors.New("contract code could not be read")

// errCodeRequestEnded is returned when the caller cancelled, or ran out of its
// own time, before the contract code was read. It does not carry the context
// error's text: the RPC layer takes "context deadline exceeded" for a failure
// of this node and logs it at ERROR (rpc.publicErrorMessage).
var errCodeRequestEnded = errors.New("request ended before the contract code was read")

// contractReadTimeout is this node's own limit on GetCode and EstimateGas; a
// variable for tests.
var contractReadTimeout = 10 * time.Second

// contracts returns the contract client, or nil while none is registered.
func (s *ServiceImpl) contracts() *client.Client {
	if s.scClient != nil {
		return s.scClient
	}
	return client.Default()
}

func (s *ServiceImpl) GetChainIDValue() *big.Int {
	return big.NewInt(int64(s.ChainIDValue))
}

func (s *ServiceImpl) ChainID(ctx context.Context) (*big.Int, error) {
	// Create a new context with timeout for this operation
	opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	// Log the operation
	if err := Logger.LogData(opCtx, "ChainID returned to the client", "ChainID", 1); err != nil {
		// Log error but don't fail the operation
		logger().Error(opCtx, "Failed to log ChainID operation", err)
	}

	return big.NewInt(int64(s.ChainIDValue)), nil
}

func (s *ServiceImpl) CompileSolidity(ctx context.Context, source string, optimize bool, runs uint32) (*SolcCompileResult, error) {
	sc := s.contracts()
	if sc == nil {
		return nil, errContractsUnavailable
	}
	resp, err := sc.CompileContract(ctx, &smartcontractpb.CompileRequest{
		SourceCode:   source,
		Optimize:     optimize,
		OptimizeRuns: runs,
	})
	if err != nil {
		return nil, err
	}

	// If the compiler returned errors in the contract object, return them
	if resp.Contract != nil && len(resp.Contract.Errors) > 0 {
		return &SolcCompileResult{
			Errors: resp.Contract.Errors,
		}, nil
	}

	// Check if top-level error exists
	if resp.Error != "" {
		return &SolcCompileResult{
			Errors: []string{resp.Error},
		}, nil
	}

	if resp.Contract == nil {
		return nil, fmt.Errorf("compilation failed: no contract produced")
	}

	return &SolcCompileResult{
		ABI:              resp.Contract.Abi,
		Bytecode:         resp.Contract.Bytecode,
		DeployedBytecode: resp.Contract.DeployedBytecode,
		Errors:           resp.Contract.Errors,
		// Warnings would be added if available in proto
	}, nil
}

func (s *ServiceImpl) ClientVersion(ctx context.Context) (string, error) {
	// Create a new context with timeout for this operation
	opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	// Build-stamped "JMDT/<tag>/<os>-<arch>/<go>" (config/version): tooling and
	// the seed dashboard read the node's build from this.
	clientVersion := version.ClientVersion()

	// Log the operation
	if err := Logger.LogData(opCtx, "ClientVersion returned to the client", "ClientVersion", 1); err != nil {
		// Log error but don't fail the operation
		logger().Error(opCtx, "Failed to log ClientVersion operation", err)
	}

	return clientVersion, nil
}

// Accounts implements eth_accounts / eth_requestAccounts: the addresses whose
// keys this node holds and can sign with. A node holds no user keys, so the
// answer is always the empty list (geth without unlocked accounts answers the
// same).
//
// It used to return every account in the ledger (DB_OPs.ListAllAccounts, a full
// table read: 4.4M rows on mainnet, Nov 2026) to any caller. That was a wrong
// answer to the method and an unauthenticated way to make the node read its
// whole account table per request.
func (s *ServiceImpl) Accounts(ctx context.Context) ([]string, error) {
	return []string{}, nil
}

func (s *ServiceImpl) BlockNumber(ctx context.Context) (*big.Int, error) {
	// Create a new context with timeout for this operation
	opCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	// Pass the context to the database operation
	BlockNumber, err := DB_OPs.GetLatestBlockNumber(opCtx, nil)
	if err != nil {
		// Log error
		if logErr := Logger.LogData(opCtx, fmt.Sprintf("BlockNumber failed: %v", err), "BlockNumber", -1); logErr != nil {
			logger().Error(opCtx, "Failed to log BlockNumber error", logErr)
		}
		return nil, err
	}

	// Log success
	if logErr := Logger.LogData(opCtx, fmt.Sprintf("BlockNumber returned to the client: %d", BlockNumber), "BlockNumber", 1); logErr != nil {
		logger().Error(opCtx, "Failed to log BlockNumber success", logErr)
	}

	return big.NewInt(int64(BlockNumber)), nil
}

// Seams for GetTransactionCount's current and historical reads.
var (
	currentTxNonceFn = func(addr common.Address) (uint64, error) {
		// TxNonce on the Account record is the authoritative Ethereum nonce,
		// maintained by block processing as account.TxNonce = tx.Nonce + 1.
		// CountTransactionsByAccount is NOT used: it counts both FROM and TO
		// transactions, which would inflate the nonce for recipient addresses.
		account, err := DB_OPs.GetAccount(nil, addr)
		if err != nil {
			if DB_OPs.IsNotFound(err) {
				// No transactions yet: nonce 0. IsNotFound also matches the
				// SQL-backed "no rows in result set" shape.
				return 0, nil
			}
			return 0, err
		}
		return account.TxNonce, nil
	}
	txNonceAtBlockFn = DB_OPs.GetTxNonceAtBlock
)

// GetTransactionCount implements eth_getTransactionCount. block is the raw
// block parameter: "latest", "pending" or empty answer the current nonce;
// "earliest" or a hex number answers the nonce as of that block, the same
// contract as eth_getBalance: a block above the tip is an error, and any
// other height is read from history (DB_OPs.GetTxNonceAtBlock). The handler
// resolves "safe"/"finalized" to the finalized height before calling this.
//
// It used to ignore block and return the current nonce for every height, so
// a caller asking about a past block got a wrong answer that looked right
// (2026-11-30 incident review: the same nonce for "latest" and block 23783).
//
// "pending" answers the committed nonce; the mempool is not consulted. A
// wallet sending several txs before the first is included must track its own
// nonces (or wait), as with any node that does not serve a pending view.
func (s *ServiceImpl) GetTransactionCount(ctx context.Context, addr string, block string) (*big.Int, error) {
	opCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	// Normalize the address (handles mixed-case / checksum addresses)
	convertedAddr := Utils.ConvertAddressCaseInsensitive(addr)

	var (
		nonce uint64
		err   error
	)
	switch tag := strings.ToLower(strings.TrimSpace(block)); tag {
	case "", "latest", "pending":
		nonce, err = currentTxNonceFn(convertedAddr)
	default:
		requested, perr := blockNumberParam(tag)
		if perr != nil {
			return nil, perr
		}
		tip, tipErr := latestBlockNumberFn(opCtx)
		if tipErr != nil {
			return nil, fmt.Errorf("transaction count at block %d: read tip: %w", requested, tipErr)
		}
		if requested > tip {
			return nil, fmt.Errorf("block %d not found (tip %d)", requested, tip)
		}
		// Every concrete height, the tip's included, is answered by history:
		// it decides "sent after N" from the tx index, so a block landing
		// after the tip read cannot turn the answer for N into N+1's nonce.
		nonce, err = txNonceAtBlockFn(convertedAddr, requested)
	}
	if err != nil {
		if logErr := Logger.LogData(opCtx, fmt.Sprintf("GetTransactionCount failed: %v", err), "GetTransactionCount", -1); logErr != nil {
			fmt.Printf("Failed to log GetTransactionCount error: %v\n", logErr)
		}
		return nil, err
	}

	if logErr := Logger.LogData(opCtx, fmt.Sprintf("GetTransactionCount returned nonce %d for %s at %q", nonce, addr, block), "GetTransactionCount", 1); logErr != nil {
		fmt.Printf("Failed to log GetTransactionCount: %v\n", logErr)
	}

	return new(big.Int).SetUint64(nonce), nil
}

func (s *ServiceImpl) BlockByNumber(ctx context.Context, num *big.Int, fullTx bool) (*Types.Block, error) {
	// Create a new context with timeout for this operation
	opCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	// The RPC read never loads the ZK proof: no field of the response uses it;
	// see DB_OPs.GetZKBlockByNumberForRPC.
	ZKBlock, err := DB_OPs.GetZKBlockByNumberForRPC(opCtx, num.Uint64())
	if err != nil {
		if blockAboveTip(num.Uint64(), err) {
			logger().Debug(opCtx, "BlockByNumber: block is above this node's tip", ion.Uint64("block", num.Uint64()))
			return nil, err
		}
		if logErr := Logger.LogData(opCtx, fmt.Sprintf("BlockByNumber failed: %v", err), "BlockByNumber", -1); logErr != nil {
			logger().Error(opCtx, "Failed to log BlockByNumber error", logErr)
		}
		return nil, err
	}

	// Log success
	if logErr := Logger.LogData(opCtx, fmt.Sprintf("BlockByNumber returned to the client: %d", ZKBlock.BlockNumber), "BlockByNumber", 1); logErr != nil {
		logger().Error(opCtx, "Failed to log BlockByNumber success", logErr)
	}

	// Convert the ZKBlock from GetZKBlockByNumberForRPC to Block. A
	// persisted-receipt read error fails the call (see DB_OPs.ReceiptsOfStoredBlock).
	block, err := Utils.ConvertZKBlockToBlock(ZKBlock)
	if err != nil {
		if logErr := Logger.LogData(opCtx, fmt.Sprintf("BlockByNumber failed: %v", err), "BlockByNumber", -1); logErr != nil {
			logger().Error(opCtx, "Failed to log BlockByNumber error", logErr)
		}
		return nil, err
	}

	// Log success
	if logErr := Logger.LogData(opCtx, fmt.Sprintf("BlockByNumber returned to the client: %d", ZKBlock.BlockNumber), "BlockByNumber", 1); logErr != nil {
		logger().Error(opCtx, "Failed to log BlockByNumber success", logErr)
	}

	return block, nil
}

// BlockByHash resolves a block by its 0x-prefixed hash (eth_getBlockByHash).
// Mirrors BlockByNumber but keyed on hash. Required by wallets (MetaMask fetches
// the block by receipt.blockHash to finalize a mined tx — without this the tx can
// stay perpetually "pending" despite a valid receipt).
func (s *ServiceImpl) BlockByHash(ctx context.Context, hash string, fullTx bool) (*Types.Block, error) {
	opCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	// No ZK proof read; see DB_OPs.GetZKBlockByHashForRPC.
	ZKBlock, err := DB_OPs.GetZKBlockByHashForRPC(opCtx, hash)
	if err != nil {
		if blockHashUnknown(err) {
			logger().Debug(opCtx, "BlockByHash: no block with this hash", ion.String("hash", hash))
			return nil, err
		}
		if logErr := Logger.LogData(opCtx, fmt.Sprintf("BlockByHash failed: %v", err), "BlockByHash", -1); logErr != nil {
			logger().Error(opCtx, "Failed to log BlockByHash error", logErr)
		}
		return nil, err
	}

	block, err := Utils.ConvertZKBlockToBlock(ZKBlock)
	if err != nil {
		if logErr := Logger.LogData(opCtx, fmt.Sprintf("BlockByHash failed: %v", err), "BlockByHash", -1); logErr != nil {
			logger().Error(opCtx, "Failed to log BlockByHash error", logErr)
		}
		return nil, fmt.Errorf("BlockByHash %s: %w", hash, err)
	}

	if logErr := Logger.LogData(opCtx, fmt.Sprintf("BlockByHash returned to the client: %d", ZKBlock.BlockNumber), "BlockByHash", 1); logErr != nil {
		logger().Error(opCtx, "Failed to log BlockByHash success", logErr)
	}
	return block, nil
}

// blockHashRangeFn is the DB read behind BlockHashes; a seam for tests.
var blockHashRangeFn = DB_OPs.GetBlockHashRange

// BlockHashes implements jmdt_getBlockHashes: one two-column range read
// (DB_OPs.GetBlockHashRange), no proof, transactions, L1 finality, receipts
// or cache. Each Hash is the bytes BlockByNumber puts in Header.Hash.
func (s *ServiceImpl) BlockHashes(ctx context.Context, from, to uint64) ([]Types.BlockHashEntry, error) {
	refs, err := blockHashRangeFn(ctx, nil, from, to)
	if err != nil {
		if logErr := Logger.LogData(ctx, fmt.Sprintf("BlockHashes failed: %v", err), "BlockHashes", -1); logErr != nil {
			logger().Error(ctx, "Failed to log BlockHashes error", logErr)
		}
		return nil, err
	}
	out := make([]Types.BlockHashEntry, len(refs))
	for i, r := range refs {
		out[i] = Types.BlockHashEntry{Number: r.Number, Hash: r.Hash.Bytes()}
	}
	return out, nil
}

// LatestL1CommitBlock returns the most recent block that has L1 commit data.
//
// Fast path (O(1)): Block/Server.go maintains an atomic cache of the latest
// committed block number, updated on every /api/l1-commit* call. If the cache
// is warm we do a single point-lookup.
//
// Cold path (first call after restart before any commit arrives): scans
// backwards up to 10 000 blocks — exits immediately on the first hit. Each
// block costs one l1_finality read (DB_OPs.GetL1CommitForBlockContext); only
// the hit is read as a block. The whole call, scan included, is bounded by
// opCtx (30 s, or the caller's ctx if sooner): once it is done the scan stops
// and returns its error.
//
// Both paths read blocks without their ZK proof (DB_OPs.GetZKBlockByNumberForRPC).
// A hit whose receipts cannot be read is an error, not a reason to keep
// scanning: an older block is not the latest L1 commit.
func (s *ServiceImpl) LatestL1CommitBlock(ctx context.Context) (*Types.Block, error) {
	const maxScan = 10_000

	opCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// Fast path — cache is warm.
	if cached := block.GetLatestL1CommitBlockNum(); cached > 0 {
		zkBlock, err := DB_OPs.GetZKBlockByNumberForRPC(opCtx, cached)
		if err == nil && zkBlock != nil && zkBlock.L1TxHash != "" {
			return Utils.ConvertZKBlockToBlock(zkBlock)
		}
		// Cache pointed at a block without L1 data (shouldn't happen, but fall through).
	}

	// Cold path — scan backwards from chain tip.
	latest, err := DB_OPs.GetLatestBlockNumber(opCtx, nil)
	if err != nil {
		return nil, fmt.Errorf("LatestL1CommitBlock: get latest block: %w", err)
	}

	start := int64(latest)
	end := start - maxScan
	if end < 0 {
		end = 0
	}

	for n := start; n >= end; n-- {
		if err := opCtx.Err(); err != nil {
			return nil, fmt.Errorf("LatestL1CommitBlock: scan stopped at block %d (scanned from %d): %w", n, start, err)
		}
		// Only L1 finality decides the loop. A missing row is ("", 0, nil);
		// any error is a real read failure: stop rather than answer with an
		// older block (it would not be the latest L1 commit) or keep querying
		// a failing database for up to maxScan heights.
		l1TxHash, l1BlockNumber, err := DB_OPs.GetL1CommitForBlockContext(opCtx, uint64(n))
		if err != nil {
			return nil, fmt.Errorf("LatestL1CommitBlock: L1 finality of block %d: %w", n, err)
		}
		if l1TxHash == "" {
			continue
		}
		zkBlock, err := DB_OPs.GetZKBlockByNumberForRPC(opCtx, uint64(n))
		if err != nil {
			if DB_OPs.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("LatestL1CommitBlock: block %d: %w", n, err)
		}
		if zkBlock == nil {
			continue
		}
		// The block read re-reads L1 finality and drops a failed read
		// silently; the scan's own read decided this is the hit, so its
		// values are authoritative (an empty L1TxHash here would make the
		// scan answer with an older committed block).
		zkBlock.L1TxHash = l1TxHash
		zkBlock.L1BlockNumber = l1BlockNumber
		return Utils.ConvertZKBlockToBlock(zkBlock)
	}

	return nil, nil // no committed block found in window
}

// Need to add more functionality to this
// Seams for Balance's tip and historical reads.
var (
	latestBlockNumberFn = func(ctx context.Context) (uint64, error) { return DB_OPs.GetLatestBlockNumber(ctx, nil) }
	balanceAtBlockFn    = DB_OPs.GetBalanceAtBlock
)

func (s *ServiceImpl) Balance(ctx context.Context, addr string, block *big.Int, network string) (*big.Int, error) {

	opCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	convertedAddr := Utils.ConvertAddressCaseInsensitive(addr)

	// Historical balance: when a concrete past block is requested, reconstruct
	// via reverse-delta replay (DB_OPs.GetBalanceAtBlock). "latest"/"pending"
	// resolve to the chain tip in parseBlockTag and fall through to the fast path.
	//
	// A concrete block whose position against the tip cannot be read is an
	// error, not the head balance: "finalized" resolves to a past block, and
	// answering it with head state would break the promise that tag makes.
	if block != nil && block.IsUint64() {
		tip, tipErr := latestBlockNumberFn(opCtx)
		if tipErr != nil {
			return nil, fmt.Errorf("balance at block %d: read tip: %w", block.Uint64(), tipErr)
		}
		requested := block.Uint64()
		if requested > tip {
			return nil, fmt.Errorf("block %d not found (tip %d)", requested, tip)
		}
		if requested < tip {
			bal, histErr := balanceAtBlockFn(convertedAddr, requested)
			if histErr != nil {
				logger().Error(opCtx, "Historical balance reconstruction failed", histErr,
					ion.String("address", convertedAddr.Hex()),
					ion.Uint64("block", requested))
				return nil, histErr
			}
			return bal, nil
		}
	}

	logger().Debug(opCtx, "Address conversion", ion.String("original", addr), ion.String("converted", convertedAddr.Hex()))
	AccountDetails, err := DB_OPs.GetAccount(nil, convertedAddr)
	if err != nil {
		// A missing account is NOT an error (normal Ethereum semantics — a
		// never-funded address, e.g. a not-yet-credited reward address, has
		// balance 0). Only genuine read errors are logged at ERROR below.
		if DB_OPs.IsNotFound(err) {
			// IsNotFound also matches the SQL-backed "no rows in result set" shape a
			// never-seen address now returns (the old "not found"/"does not exist"
			// check missed it, erroring instead of returning 0).
			// Ordinary Ethereum semantics: an unknown address simply has balance 0.
			// REGISTER-ON-READ IS GONE — eth_getBalance used to auto-create and
			// propagate the account here, which brought accounts into existence on
			// SOME nodes only (with a locally minted ART nonce) and was the trigger
			// for the receiver-not-found consensus failures. Accounts are now
			// created exclusively at block apply, from the block-carried identity
			// stamped by the sequencer (DB_OPs.EnrichBlockAccountNonces), so a read
			// must never write state.
			if logErr := Logger.LogData(opCtx, fmt.Sprintf("Balance returned zero for non-existent address: %s", addr), "Balance", 1); logErr != nil {
				fmt.Printf("Failed to log Balance success: %v\n", logErr)
			}
			return big.NewInt(0), nil
		}

		// Genuine error (not a missing account): log at ERROR and return.
		logger().Error(opCtx, "GetAccount error", err)
		if logErr := Logger.LogData(opCtx, fmt.Sprintf("Balance failed: %v", err), "Balance", -1); logErr != nil {
			logger().Error(opCtx, "Failed to log Balance error", logErr)
		}
		return nil, err
	}

	// Debug: Print account details
	logger().Debug(opCtx, "Account found", ion.String("balance", AccountDetails.Balance), ion.String("address", AccountDetails.Address.Hex()), ion.String("did", AccountDetails.DIDAddress))

	// Log success
	if logErr := Logger.LogData(opCtx, fmt.Sprintf("Balance returned to the client: %s", AccountDetails.Balance), "Balance", 1); logErr != nil {
		logger().Error(opCtx, "Failed to log Balance success", logErr)
	}

	// Convert the balance from string to big.Int
	balance, err := Utils.ConvertBalance(AccountDetails.Balance)
	if err != nil {
		if logErr := Logger.LogData(opCtx, fmt.Sprintf("Balance failed: %v", err), "Balance", -1); logErr != nil {
			logger().Error(opCtx, "Failed to log Balance error", logErr)
		}
		return nil, err
	}

	// Log success
	if logErr := Logger.LogData(opCtx, fmt.Sprintf("Balance returned to the client: %s", AccountDetails.Balance), "Balance", 1); logErr != nil {
		logger().Error(opCtx, "Failed to log Balance success", logErr)
	}

	return balance, nil
}

// logRawTxRejected logs, once and at WARN, a raw transaction refused before
// it reaches the submission path because the client sent bytes that are not a
// valid signed transaction. No raw bytes are logged.
func logRawTxRejected(ctx context.Context, reason string, err error) {
	if l := logger(); l != nil {
		l.Warn(ctx, "Transaction rejected",
			ion.String("reason", reason),
			ion.String("error", err.Error()),
			ion.String("function", "SendRawTx"),
			ion.String("topic", TOPIC))
	}
}

func (s *ServiceImpl) SendRawTx(ctx context.Context, rawHex string) (string, error) {
	// Debugging
	// fmt.Println(">>>>>> SendRawTx received: ", rawHex)
	// Create a new context with timeout for this operation
	opCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	// Remove 0x prefix if present
	rawHex = strings.TrimPrefix(rawHex, "0x")

	// Decode hex string to bytes
	rawBytes, err := hex.DecodeString(rawHex)
	if err != nil {
		// Client input, logged once here; the RPC access line has the caller.
		logRawTxRejected(opCtx, Security.RejectMalformed, err)
		return "", fmt.Errorf("failed to decode hex string: %w", err)
	}

	// eth_sendRawTransaction takes a SIGNED, RLP/typed-envelope transaction only,
	// as in the Ethereum JSON-RPC spec. The sender is always recovered from the
	// signature; no field is taken on the caller's word.
	//
	// UnmarshalBinary handles legacy (no prefix), EIP-2930 (0x01) and EIP-1559
	// (0x02); rlp.DecodeBytes cannot handle the typed envelopes.
	var ethTx ethtypes.Transaction
	if err := ethTx.UnmarshalBinary(rawBytes); err != nil {
		logRawTxRejected(opCtx, Security.RejectMalformed, err)
		return "", fmt.Errorf("failed to parse RLP transaction: %w", err)
	}
	// convertEthTxToConfigTx ignores a sender-recovery error (it would fill
	// From with the zero address), so recover the sender here and reject.
	if _, err := ethtypes.Sender(ethtypes.LatestSignerForChainID(ethTx.ChainId()), &ethTx); err != nil {
		logRawTxRejected(opCtx, Security.RejectSignature, err)
		return "", fmt.Errorf("invalid transaction signature: %w", err)
	}
	tx := convertEthTxToConfigTx(&ethTx)

	// Public eth JSON-RPC surface: like every caller, the transaction must pass
	// Security.AllChecks (signature and hash) in SubmitRawTransaction.
	hash, err := block.SubmitRawTransaction(context.Background(), &tx, block.OriginUntrusted("grpc"))
	if err != nil {
		// SubmitRawTransaction logged this failure once (WARN for a rejected
		// transaction, ERROR for a fault of this node).
		return "", err
	}

	// Log success
	if logErr := Logger.LogData(opCtx, fmt.Sprintf("SendRawTx returned to the client: %s", hash), "SendRawTx", 1); logErr != nil {
		logger().Error(opCtx, "Failed to log SendRawTx success", logErr)
	}
	// Debugging
	logger().Info(opCtx, "SubmitRawTransaction success", ion.String("hash", hash))

	return hash, nil
}

// convertEthTxToConfigTx converts an Ethereum transaction to our config.Transaction format
func convertEthTxToConfigTx(ethTx *ethtypes.Transaction) config.Transaction {
	// Get the sender address
	from, _ := ethtypes.Sender(ethtypes.LatestSignerForChainID(ethTx.ChainId()), ethTx)

	// Convert to our transaction format
	tx := config.Transaction{
		Hash:      ethTx.Hash(),
		From:      &from,
		To:        ethTx.To(),
		Value:     ethTx.Value(),
		Type:      uint8(ethTx.Type()),
		Timestamp: uint64(time.Now().UTC().Unix()),
		ChainID:   ethTx.ChainId(),
		Nonce:     ethTx.Nonce(),
		GasLimit:  ethTx.Gas(),
		Data:      ethTx.Data(),
	}

	// Set gas price based on transaction type
	if ethTx.Type() == ethtypes.LegacyTxType {
		tx.GasPrice = ethTx.GasPrice()
	} else if ethTx.Type() == ethtypes.AccessListTxType {
		tx.GasPrice = ethTx.GasPrice()
	} else if ethTx.Type() == ethtypes.DynamicFeeTxType {
		tx.MaxFee = ethTx.GasFeeCap()
		tx.MaxPriorityFee = ethTx.GasTipCap()
	}

	// Set signature components
	v, r, s := ethTx.RawSignatureValues()
	tx.V = v
	tx.R = r
	tx.S = s

	// Debugging
	logger().Debug(context.Background(), "Transaction details", ion.String("hash", tx.Hash.Hex()))
	logger().Debug(context.Background(), "Transaction sender", ion.String("from", tx.From.Hex()))
	if tx.To != nil {
		logger().Debug(context.Background(), "Transaction recipient", ion.String("to", tx.To.Hex()))
	} else {
		logger().Debug(context.Background(), "Transaction recipient", ion.String("to", "nil (contract creation)"))
	}
	if tx.Value != nil {
		logger().Debug(context.Background(), "Transaction value", ion.String("value", tx.Value.String()))
	}
	logger().Debug(context.Background(), "Transaction type", ion.Int("type", int(tx.Type)))
	logger().Debug(context.Background(), "Transaction timestamp", ion.Int("timestamp", int(tx.Timestamp)))
	if tx.ChainID != nil {
		logger().Debug(context.Background(), "Chain ID", ion.String("chain_id", tx.ChainID.String()))
	}
	logger().Debug(context.Background(), "Transaction nonce", ion.Int("nonce", int(tx.Nonce)))
	logger().Debug(context.Background(), "Gas limit", ion.Int("gas_limit", int(tx.GasLimit)))
	if tx.GasPrice != nil {
		logger().Debug(context.Background(), "Gas price", ion.String("gas_price", tx.GasPrice.String()))
	}
	if tx.MaxFee != nil {
		logger().Debug(context.Background(), "Max fee", ion.String("max_fee", tx.MaxFee.String()))
	}
	if tx.MaxPriorityFee != nil {
		logger().Debug(context.Background(), "Max priority fee", ion.String("max_priority_fee", tx.MaxPriorityFee.String()))
	}
	logger().Debug(context.Background(), "Transaction data length", ion.Int("data_len", len(tx.Data)))
	logger().Debug(context.Background(), "Access list present")
	if tx.V != nil {
		logger().Debug(context.Background(), "Transaction V", ion.String("v", tx.V.String()))
	}
	if tx.R != nil {
		logger().Debug(context.Background(), "Transaction R", ion.String("r", tx.R.String()))
	}
	if tx.S != nil {
		logger().Debug(context.Background(), "Transaction S", ion.String("s", tx.S.String()))
	}

	return tx
}

func (s *ServiceImpl) TxByHash(ctx context.Context, hash string) (*Types.Tx, error) {
	// Create a new context with timeout for this operation
	opCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	// Normalize hash - ensure it has 0x prefix (keys are stored with 0x prefix)
	normalizedHash := hash
	if !strings.HasPrefix(strings.ToLower(hash), "0x") {
		normalizedHash = "0x" + hash
	}

	// Get the block containing this transaction
	block, err := DB_OPs.GetTransactionBlock(opCtx, nil, normalizedHash)
	if err != nil {
		// Chain-store miss. With pending lookup enabled, the transaction may
		// still be queued in the mempool, in which case it is returned with nil
		// block fields (the standard Ethereum pending representation) — and a
		// hash we know nothing about returns (nil, nil) so the RPC layer answers
		// null, which is what eth_getTransactionByHash is specified to do for an
		// unknown hash.
		//
		// This branch is inert unless tx_status.pending_tx_by_hash is enabled:
		// pendingLookup returns no transaction when the feature is off, so the
		// original error is returned exactly as before.
		//
		// The answers are the same whatever the level. DEBUG is only for a hash
		// this node does not know (txUnknown) when the status lookup, if it
		// ran, was conclusive or never reached the mempool (rate limited,
		// breaker open: counted by jmdn_tx_status_mempool_lookup_total, and
		// one line per request would defeat those limits). A mempool that was
		// asked and did not answer is WARN; the circuit breaker bounds how
		// often. A failed chain-store read, a transaction whose block cannot
		// be read, and a failed status lookup are ERROR.
		pending := s.pendingLookup(opCtx, normalizedHash)
		if pending.tx != nil {
			if logErr := Logger.LogData(opCtx, fmt.Sprintf("TxByHash served pending tx from mempool: %s", hash), "TxByHash", 1); logErr != nil {
				logger().Error(opCtx, "Failed to log TxByHash pending result", logErr)
			}
			return pending.tx, nil
		}
		if pendingTxByHashEnabled() {
			switch {
			case !txUnknown(err):
				if logErr := Logger.LogData(opCtx, fmt.Sprintf("TxByHash failed to get block (returning null): %v", err), "TxByHash", -1); logErr != nil {
					logger().Error(opCtx, "Failed to log TxByHash error", logErr)
				}
			case pending.err != nil:
				if logErr := Logger.LogData(opCtx, fmt.Sprintf("TxByHash: pending lookup failed (returning null): %v", pending.err), "TxByHash", -1); logErr != nil {
					logger().Error(opCtx, "Failed to log TxByHash error", logErr)
				}
			case pending.mempoolFailed:
				logger().Warn(opCtx, "TxByHash: hash not in a block, mempool lookup inconclusive (returning null)",
					ion.String("hash", hash), ion.String("detail", pending.detail))
			case !pending.conclusive:
				logger().Debug(opCtx, "TxByHash: hash not in a block, mempool lookup inconclusive (returning null)",
					ion.String("hash", hash), ion.String("detail", pending.detail))
			default:
				logger().Debug(opCtx, "TxByHash: hash not in a block and not queued (returning null)", ion.String("hash", hash))
			}
			return nil, nil
		}

		if txUnknown(err) {
			logger().Debug(opCtx, "TxByHash: hash not in a block", ion.String("hash", hash))
			return nil, err
		}
		if logErr := Logger.LogData(opCtx, fmt.Sprintf("TxByHash failed to get block: %v", err), "TxByHash", -1); logErr != nil {
			logger().Error(opCtx, "Failed to log TxByHash error", logErr)
		}
		return nil, err
	}

	// Get the transaction
	ZKTx, err := DB_OPs.GetTransactionByHash(nil, normalizedHash)
	if err != nil {
		if logErr := Logger.LogData(opCtx, fmt.Sprintf("TxByHash failed: %v", err), "TxByHash", -1); logErr != nil {
			logger().Error(opCtx, "Failed to log TxByHash error", logErr)
		}
		return nil, err
	}

	// Convert the ZKTx from GetTransactionByHash to Tx
	tx := Utils.ConvertTrabsactionToTx(ZKTx)
	if tx == nil {
		if logErr := Logger.LogData(opCtx, fmt.Sprintf("TxByHash failed: %v", err), "TxByHash", -1); logErr != nil {
			logger().Error(opCtx, "Failed to log TxByHash error", logErr)
		}
		return nil, err
	}

	// Find the transaction index in the block
	var txIndex *uint64
	for i := range block.Transactions {
		TempBlockHash := block.Transactions[i].Hash.Hex() // Hex() returns with 0x prefix
		if TempBlockHash == normalizedHash {
			idx := uint64(i)
			txIndex = &idx
			break
		}
	}

	// Populate block information
	blockNumber := block.BlockNumber
	tx.BlockNumber = &blockNumber
	tx.BlockHash = block.BlockHash.Bytes()
	tx.TransactionIndex = txIndex

	// Log success
	if logErr := Logger.LogData(opCtx, fmt.Sprintf("TxByHash returned to the client: %s", hash), "TxByHash", 1); logErr != nil {
		logger().Error(opCtx, "Failed to log TxByHash success", logErr)
	}

	return tx, nil
}

func (s *ServiceImpl) ReceiptByHash(ctx context.Context, hash string) (map[string]any, error) {
	// Create a new context with timeout for this operation
	opCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	// Get the receipt from the database
	receipt, err := DB_OPs.GetReceiptByHash(nil, hash)
	if err != nil {
		// Per EIP-1474: eth_getTransactionReceipt MUST return result:null (not a JSON-RPC error)
		// when the tx is not yet mined. An error response causes MetaMask to stop polling
		// and permanently show the tx as "submitted". Wallets poll this until the
		// transaction is in a block, so the unknown hash is logged at DEBUG.
		if receiptTxUnknown(err) {
			logger().Debug(opCtx, "ReceiptByHash: tx not yet mined (returning null)", ion.String("hash", hash))
			return nil, nil
		}
		// The lookup failed before it could tell. The answer stays null, as
		// it was before this case was told apart, but it is a fault.
		if errors.Is(err, DB_OPs.ErrTxLookupFailed) {
			if logErr := Logger.LogData(opCtx, fmt.Sprintf("ReceiptByHash failed (returning null): %v", err), "ReceiptByHash", -1); logErr != nil {
				logger().Error(opCtx, "Failed to log ReceiptByHash error", logErr)
			}
			return nil, nil
		}
		if logErr := Logger.LogData(opCtx, fmt.Sprintf("ReceiptByHash failed: %v", err), "ReceiptByHash", -1); logErr != nil {
			logger().Error(opCtx, "Failed to log ReceiptByHash error", logErr)
		}
		return nil, err
	}

	// If receipt is nil and no error, it means tx_processing was -1
	// Return nil to indicate result should be null in JSON-RPC response
	if receipt == nil {
		if logErr := Logger.LogData(opCtx, fmt.Sprintf("ReceiptByHash: tx_processing=-1 for %s, returning null", hash), "ReceiptByHash", 1); logErr != nil {
			logger().Error(opCtx, "Failed to log ReceiptByHash", logErr)
		}
		return nil, nil
	}

	// Get the transaction to extract from and to addresses
	tx, txErr := DB_OPs.GetTransactionByHash(nil, hash)
	if txErr != nil {
		// Log but don't fail - we can still return receipt without from/to
		if logErr := Logger.LogData(opCtx, fmt.Sprintf("ReceiptByHash: failed to get transaction for from/to: %v", txErr), "ReceiptByHash", -1); logErr != nil {
			logger().Error(opCtx, "Failed to log", logErr)
		}
	}

	// Convert logs to JSON-RPC format
	logs := make([]map[string]any, len(receipt.Logs))
	for i, log := range receipt.Logs {
		topics := make([]string, len(log.Topics))
		for j, topic := range log.Topics {
			topics[j] = topic.Hex() // Already has 0x prefix
		}

		logs[i] = map[string]any{
			"address":          log.Address.Hex(), // Already has 0x prefix
			"topics":           topics,
			"data":             "0x" + fmt.Sprintf("%x", log.Data),
			"blockNumber":      "0x" + fmt.Sprintf("%x", log.BlockNumber),
			"transactionHash":  log.TxHash.Hex(), // Already has 0x prefix
			"transactionIndex": "0x" + fmt.Sprintf("%x", log.TxIndex),
			"blockHash":        log.BlockHash.Hex(), // Already has 0x prefix
			"logIndex":         "0x" + fmt.Sprintf("%x", log.LogIndex),
			"removed":          log.Removed,
		}
	}

	// Convert the receipt to a map for JSON serialization in JSON-RPC format
	receiptMap := map[string]any{
		"transactionHash":   receipt.TxHash.Hex(), // Already has 0x prefix
		"transactionIndex":  "0x" + fmt.Sprintf("%x", receipt.TransactionIndex),
		"blockHash":         receipt.BlockHash.Hex(), // Already has 0x prefix
		"blockNumber":       "0x" + fmt.Sprintf("%x", receipt.BlockNumber),
		"cumulativeGasUsed": "0x" + fmt.Sprintf("%x", receipt.CumulativeGasUsed),
		"gasUsed":           "0x" + fmt.Sprintf("%x", receipt.GasUsed),
		"contractAddress":   nil,
		"logs":              logs,
		"logsBloom":         "0x" + fmt.Sprintf("%x", receipt.LogsBloom),
		"status":            "0x" + fmt.Sprintf("%x", receipt.Status),
	}

	// Add transaction type (from receipt or transaction, default to "0x0")
	txType := receipt.Type
	if txType == 0 && tx != nil {
		txType = uint8(tx.Type)
	}
	receiptMap["type"] = "0x" + fmt.Sprintf("%x", txType)

	// Add effectiveGasPrice from transaction.
	// EIP-1559: effectiveGasPrice = min(maxFeePerGas, baseFee + maxPriorityFeePerGas)
	// baseFee is the network constant (35 gwei) used across all RPC responses.
	{
		var effectiveGasPrice *big.Int
		if tx != nil && tx.GasPrice != nil {
			// Legacy (type 0) and EIP-2930 (type 1)
			effectiveGasPrice = tx.GasPrice
		} else if tx != nil && tx.MaxFee != nil {
			tip := tx.MaxPriorityFee
			if tip == nil {
				tip = big.NewInt(0)
			}
			basePlusTip := new(big.Int).Add(big.NewInt(config.BaseFeeWei), tip)
			if tx.MaxFee.Cmp(basePlusTip) < 0 {
				effectiveGasPrice = new(big.Int).Set(tx.MaxFee)
			} else {
				effectiveGasPrice = basePlusTip
			}
		} else {
			// Fallback: always emit effectiveGasPrice (EIP-1559 requires it)
			effectiveGasPrice = big.NewInt(config.BaseFeeWei)
		}
		receiptMap["effectiveGasPrice"] = "0x" + effectiveGasPrice.Text(16)
	}

	// Add from and to addresses from transaction
	if tx != nil {
		if tx.From != nil {
			receiptMap["from"] = tx.From.Hex() // Already has 0x prefix
		}
		if tx.To != nil {
			receiptMap["to"] = tx.To.Hex() // Already has 0x prefix
		} else {
			receiptMap["to"] = nil
		}
	}

	// Add contract address if present
	if receipt.ContractAddress != nil {
		receiptMap["contractAddress"] = receipt.ContractAddress.Hex() // Already has 0x prefix
	}

	// Log success
	if logErr := Logger.LogData(opCtx, fmt.Sprintf("ReceiptByHash returned to the client: %s", hash), "ReceiptByHash", 1); logErr != nil {
		logger().Error(opCtx, "Failed to log ReceiptByHash success", logErr)
	}

	return receiptMap, nil
}

func (s *ServiceImpl) GetLogs(ctx context.Context, q Types.FilterQuery) ([]Types.Log, error) {
	// Create a new context with timeout for this operation
	opCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	// Get the logs from the database. opCtx, not nil: the scan must stop when the
	// batch deadline passes or the client disconnects.
	logs, err := DB_OPs.GetLogs(opCtx, nil, q)
	if err != nil {
		if logQueryRefused(err) {
			logger().Debug(opCtx, "GetLogs: query refused, over the configured limits", ion.Err(err))
			return nil, err
		}
		if logErr := Logger.LogData(opCtx, fmt.Sprintf("GetLogs failed: %v", err), "GetLogs", -1); logErr != nil {
			logger().Error(opCtx, "Failed to log GetLogs error", logErr)
		}
		return nil, err
	}

	return logs, nil
}

// Call implements the Service interface - calls smart contract via gRPC
func (s *ServiceImpl) Call(ctx context.Context, msg Types.CallMsg, block *big.Int) ([]byte, error) {
	sc := s.contracts()
	if sc == nil {
		return nil, errContractsUnavailable
	}

	if msg.To == "" {
		return nil, fmt.Errorf("eth_call without a 'to' address (contract creation) is not supported")
	}
	caller := common.FromHex(msg.From)
	contractAddr := common.FromHex(msg.To)

	// Simulate with the call's value and gas, as go-ethereum does: a payable
	// function previewed with value 0 fails its msg.value check. Nothing is
	// committed (the SmartContract service discards the StateDB).
	resp, err := sc.ExecuteContract(ctx, caller, contractAddr, msg.Data, callOptions(msg, callGasLimit(msg.Gas)))
	if err != nil {
		return nil, fmt.Errorf("smart contract call failed: %v", err)
	}
	return callResult(resp.GetResult())
}

// callOptions are the execution options for simulating msg with gas: its
// value travels with it.
func callOptions(msg Types.CallMsg, gas uint64) *client.ExecuteOptions {
	opts := &client.ExecuteOptions{GasLimit: gas}
	if msg.Value != nil && msg.Value.Sign() > 0 {
		opts.Value = msg.Value.Bytes()
	}
	return opts
}

// callGasDefault is the gas eth_call runs with when the call names none.
const callGasDefault = uint64(10_000_000)

// callGasLimit is the gas for an eth_call: the call's own, capped at the
// per-transaction maximum, or callGasDefault.
func callGasLimit(gas *big.Int) uint64 {
	if gas == nil || gas.Sign() <= 0 {
		return callGasDefault
	}
	if !gas.IsUint64() || gas.Uint64() > config.MaxTxGasLimit {
		return config.MaxTxGasLimit
	}
	return gas.Uint64()
}

// EstimateGas UNITS!! implements the Service interface - estimates gas needed for a transaction
func (s *ServiceImpl) EstimateGas(ctx context.Context, msg Types.CallMsg) (uint64, error) {
	// Create a new context with timeout for this operation
	opCtx, cancel := context.WithTimeout(ctx, contractReadTimeout)
	defer cancel()

	const blockGasLimit = uint64(30_000_000)

	// Intrinsic base: 21000 + contract-creation (32000) + EIP-2028 calldata cost.
	// The EVM's execution gas does NOT include this, so it is always added.
	intrinsic := uint64(21000)
	if msg.To == "" {
		intrinsic += 32000
	}
	for _, b := range msg.Data {
		if b == 0 {
			intrinsic += 4
		} else {
			intrinsic += 16
		}
	}

	isCreate := msg.To == ""
	isContractCall := false
	if !isCreate {
		// ctx, not opCtx: GetCode sets the same limit itself, and tells this
		// node's limit from the caller's by the context it is given.
		code, cerr := s.GetCode(ctx, msg.To, nil)
		if cerr != nil {
			// The code could not be read, so a contract cannot be told from a
			// plain account; do not estimate a contract call as a transfer.
			return 0, cerr
		}
		if code != "" && code != "0x" {
			isContractCall = true
		}
	}

	// Plain value transfer (no code at To) — no EVM execution; intrinsic only.
	// This is the old behaviour and is exact (~21000 for a bare transfer).
	if !isCreate && !isContractCall {
		intrinsic += newRecipientExtraGas(opCtx, msg.To)
		est := intrinsic + intrinsic*5/100
		if est > blockGasLimit {
			est = blockGasLimit
		}
		_ = Logger.LogData(opCtx, fmt.Sprintf("EstimateGas (plain transfer) returned: %d", est), "EstimateGas", 1)
		return est, nil
	}

	// Contract call/creation: run it through the EVM (side-effect-free, the same
	// read-only path eth_call uses) to get REAL execution gas — the old code
	// returned intrinsic-only, so MetaMask under-funded contract calls and they
	// execute-failed.
	sc := s.contracts()
	if sc == nil {
		return 0, errContractsUnavailable
	}
	caller := common.FromHex(msg.From)
	var contractAddr []byte
	if !isCreate {
		contractAddr = common.FromHex(msg.To)
	}
	// Forward value: payable calls (e.g. vault.deposit{value: x}) must be
	// estimated with the value they will carry, or msg.value checks revert.
	resp, err := sc.EstimateGas(opCtx, caller, contractAddr, msg.Data, msg.Value)
	if err != nil {
		return 0, fmt.Errorf("gas estimation failed: %w", err)
	}
	if resp.Error != "" {
		// EVM reverted during estimation — surface it (standard eth_estimateGas
		// behaviour) so MetaMask shows the failure instead of sending a tx that
		// reverts on-chain and burns the fee. A revert is answered with its
		// reason and data; the estimate response carries only a message, so
		// the call is simulated once more to read the revert data.
		if isRevertMessage(resp.Error) {
			if isCreate {
				return 0, &RevertError{}
			}
			if sim, serr := sc.ExecuteContract(opCtx, caller, contractAddr, msg.Data, callOptions(msg, callGasDefault)); serr == nil {
				if _, cerr := callResult(sim.GetResult()); cerr != nil {
					var rerr *RevertError
					if errors.As(cerr, &rerr) {
						return 0, rerr
					}
				}
			}
			return 0, &RevertError{}
		}
		return 0, fmt.Errorf("gas estimation failed: %s", resp.Error)
	}

	// Total = intrinsic + executor estimate (execution gas + the router's 20%),
	// then ~30% headroom, capped at the block gas limit.
	total := intrinsic + resp.GasEstimate
	total += total * 30 / 100
	if total > blockGasLimit {
		total = blockGasLimit
	}
	_ = Logger.LogData(opCtx, fmt.Sprintf("EstimateGas (evm) intrinsic=%d exec=%d returned: %d", intrinsic, resp.GasEstimate, total), "EstimateGas", 1)
	return total, nil
}

// GasPrice implements the Service interface - gets gas price from routing service
func (s *ServiceImpl) GasPrice(ctx context.Context) (*big.Int, error) {
	// Create a new context with timeout for this operation
	opCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	// Get fee statistics directly from routing service
	feeStats, err := block.GetFeeStatisticsFromRouting()
	if err != nil {
		if logErr := Logger.LogData(opCtx, fmt.Sprintf("GasPrice failed to get fee statistics: %v", err), "GasPrice", -1); logErr != nil {
			logger().Error(opCtx, "Failed to log GasPrice error", logErr)
		}
		// Return fallback value on error (use 35 gwei minimum)
		return big.NewInt(config.BaseFeeWei), nil
	}

	// Get standard recommended fee (wei)
	gasPrice := big.NewInt(int64(feeStats.RecommendedFees.Standard))

	// Enforce minimum gas price: use BaseFeeWei (35 gwei) as the floor.
	twentyGwei := big.NewInt(20_000_000_000)
	if gasPrice.Sign() <= 0 || gasPrice.Cmp(twentyGwei) < 0 {
		gasPrice = big.NewInt(config.BaseFeeWei)
	}

	// Log success
	if logErr := Logger.LogData(opCtx, fmt.Sprintf("GasPrice returned to client: %s", gasPrice.String()), "GasPrice", 1); logErr != nil {
		logger().Error(opCtx, "Failed to log GasPrice success", logErr)
	}

	return gasPrice, nil
}

// GetCode implements the Service interface - retrieves contract code at a specific address and block
func (s *ServiceImpl) GetCode(ctx context.Context, addr string, block *big.Int) (string, error) {
	// Create a new context with timeout for this operation
	opCtx, cancel := context.WithTimeout(ctx, contractReadTimeout)
	defer cancel()

	// Log the operation
	if err := Logger.LogData(opCtx, fmt.Sprintf("GetCode called for address: %s, block: %s", addr, block.String()), "GetCode", 1); err != nil {
		logger().Error(opCtx, "Failed to log GetCode operation", err)
	}

	sc := s.contracts()
	if sc == nil {
		return "0x", errContractsUnavailable
	}

	contractAddr := common.FromHex(addr)
	resp, err := sc.GetContractCode(opCtx, contractAddr)
	if err != nil {
		// NotFound is the service's answer for an address with no code. Any
		// other error is a failed read: answering "0x" would tell the caller
		// a contract address is a plain account.
		if status.Code(err) == codes.NotFound {
			return "0x", nil
		}
		switch {
		case ctx.Err() != nil:
			// The caller's cancel or deadline, not a failure of this node.
			logger().Debug(opCtx, "GetCode: request ended before the contract code was read", ion.Err(err), ion.String("address", addr))
			return "", errCodeRequestEnded
		case opCtx.Err() != nil:
			// This node's own limit: the contract service is still reading
			// and has logged nothing.
			logger().Error(opCtx, "GetCode: contract code read timed out", err, ion.String("address", addr))
		default:
			// The contract service has logged the cause at ERROR. WARN, not
			// silence: a response it could not encode is logged only here.
			logger().Warn(opCtx, "GetCode: contract code read failed", ion.Err(err), ion.String("address", addr))
		}
		return "", errContractCodeRead
	}

	// Log success
	if logErr := Logger.LogData(opCtx, fmt.Sprintf("GetCode returned for address: %s", addr), "GetCode", 1); logErr != nil {
		logger().Error(opCtx, "Failed to log GetCode success", logErr)
	}

	if resp.Code == "" {
		return "0x", nil
	}

	return resp.Code, nil
}

// Limits on one eth_feeHistory request, the same values geth uses. The reply
// holds one entry per block (times one per percentile), and blockCount comes
// straight from a public caller: without a cap, one request for millions of
// blocks makes the node allocate until it runs out of memory.
const (
	maxFeeHistoryBlocks      = 1024
	maxFeeHistoryPercentiles = 100
)

// FeeHistory implements the Service interface - retrieves fee history for the last N blocks
func (s *ServiceImpl) FeeHistory(ctx context.Context, blockCount uint64, newest *big.Int, perc []float64) (map[string]any, error) {
	// A larger blockCount is served as the newest maxFeeHistoryBlocks blocks,
	// as geth does, rather than refused: wallets ask for big ranges and expect
	// a shorter answer, not an error.
	if blockCount > maxFeeHistoryBlocks {
		blockCount = maxFeeHistoryBlocks
	}
	if len(perc) > maxFeeHistoryPercentiles {
		return nil, fmt.Errorf("too many reward percentiles: %d, at most %d", len(perc), maxFeeHistoryPercentiles)
	}
	for i, p := range perc {
		if p < 0 || p > 100 {
			return nil, fmt.Errorf("reward percentile %d (%v) is outside 0 to 100", i, p)
		}
		if i > 0 && p < perc[i-1] {
			return nil, fmt.Errorf("reward percentiles must be in ascending order: %v after %v", p, perc[i-1])
		}
	}

	// Create a new context with timeout for this operation
	opCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// Determine the newest block number
	var newestNum *big.Int
	if newest != nil {
		newestNum = newest
	} else {
		// Get latest block if newest not specified
		latest, err := s.BlockNumber(ctx)
		if err != nil {
			if logErr := Logger.LogData(opCtx, fmt.Sprintf("FeeHistory failed to get latest block: %v", err), "FeeHistory", -1); logErr != nil {
				logger().Error(opCtx, "Failed to log FeeHistory error", logErr)
			}
			return nil, err
		}
		newestNum = latest
	}
	// The reply size is newest - oldest + 1, and Uint64 of a negative newest
	// is its magnitude: -2^30 asked for a billion entries whatever blockCount
	// was. parseBlockTag refuses such a tag; this covers every other caller.
	if newestNum.Sign() < 0 || !newestNum.IsUint64() {
		return nil, fmt.Errorf("invalid newest block %s", newestNum)
	}

	// Same layout as geth: the range is the blockCount blocks ending at newest
	// (fewer near genesis), oldestBlock is its first block, gasUsedRatio and
	// reward have one entry per block, and baseFeePerGas has one more, for the
	// block after newest. A blockCount of 0 is an empty result.
	if blockCount == 0 {
		return map[string]any{
			"oldestBlock":   "0x0",
			"baseFeePerGas": []string{},
			"gasUsedRatio":  []float64{},
		}, nil
	}
	newestU := newestNum.Uint64()
	oldest := uint64(0)
	if newestU >= blockCount {
		oldest = newestU - blockCount + 1
	}
	count := newestU - oldest + 1

	// JMDN does not implement variable base fees — return the same 35 gwei constant
	// used by eth_getBlockByNumber. No DB reads needed.
	baseFeeConstant := "0x" + big.NewInt(config.BaseFeeWei).Text(16)

	baseFeePerGas := make([]string, count+1)
	for i := range baseFeePerGas {
		baseFeePerGas[i] = baseFeeConstant
	}
	gasUsedRatio := make([]float64, count)
	for i := range gasUsedRatio {
		gasUsedRatio[i] = 0.5 // neutral placeholder
	}

	var rewards [][]string
	if len(perc) > 0 {
		rewards = make([][]string, count)
		for i := range rewards {
			row := make([]string, len(perc))
			for j := range row {
				row[j] = "0x0"
			}
			rewards[i] = row
		}
	}

	// Build result map
	result := map[string]any{
		"oldestBlock":   fmt.Sprintf("0x%x", oldest),
		"baseFeePerGas": baseFeePerGas,
		"gasUsedRatio":  gasUsedRatio,
	}

	// Add rewards if provided
	if len(perc) > 0 && len(rewards) > 0 {
		result["reward"] = rewards
	}

	// Log success
	if logErr := Logger.LogData(opCtx, fmt.Sprintf("FeeHistory returned for blockCount: %d, newest: %s", blockCount, newestNum.String()), "FeeHistory", 1); logErr != nil {
		logger().Error(opCtx, "Failed to log FeeHistory success", logErr)
	}

	return result, nil
}

// GetStorageAt implements eth_getStorageAt from head storage. The handler
// admits only a block parameter that names the head (rpc.requireHeadBlock).
func (s *ServiceImpl) GetStorageAt(ctx context.Context, address string, slot string, blockNum string) (string, error) {
	sc := s.contracts()
	if sc == nil {
		// Not zero: a zero would read as a slot that is really unset.
		return "", errContractsUnavailable
	}
	resp, err := sc.GetStorage(ctx, common.HexToAddress(address).Bytes(), common.HexToHash(slot).Bytes())
	if err != nil {
		// An unreadable slot is an error, not zero: a zero would be
		// indistinguishable from a slot that is really unset.
		return "", fmt.Errorf("get storage: %w", err)
	}
	return resp.Value, nil
}

// blockNumberParam parses a lower-cased, trimmed block parameter that is
// "earliest" (block 0) or a number, with the handler's parseBlockTag
// acceptance: 0x-prefixed hex, leading zeros allowed, a uint64, never negative.
func blockNumberParam(tag string) (uint64, error) {
	if tag == "earliest" {
		return 0, nil
	}
	n, ok := new(big.Int), false
	if strings.HasPrefix(tag, "0x") {
		n, ok = n.SetString(tag[2:], 16)
	}
	if !ok || n.Sign() < 0 || !n.IsUint64() {
		return 0, fmt.Errorf("invalid block number %q", tag)
	}
	return n.Uint64(), nil
}

func (s *ServiceImpl) GetGasPrice(ctx context.Context) (string, error) {
	return hexutil.EncodeBig(config.DefaultGasPrice), nil
}

func (s *ServiceImpl) GetFeeHistory(ctx context.Context, blockCount int, newestBlock string, rewardPercentiles []float64) (interface{}, error) {
	history, err := s.FeeHistory(ctx, uint64(blockCount), nil, rewardPercentiles)
	if err != nil || len(history) == 0 {
		return map[string]interface{}{
			"oldestBlock":   "0x0",
			"baseFeePerGas": []string{hexutil.EncodeBig(config.DefaultGasPrice)},
			"gasUsedRatio":  []float64{0.0},
			"reward":        [][]string{},
		}, nil
	}
	return history, nil
}

func (s *ServiceImpl) GetMaxPriorityFeePerGas(ctx context.Context) (string, error) {
	return hexutil.EncodeBig(config.DefaultPriorityFeePerGas), nil
}

func (s *ServiceImpl) IsListening(ctx context.Context) (bool, error) {
	return true, nil
}

func (s *ServiceImpl) GetPeerCount(ctx context.Context) (string, error) {
	return "0x1", nil
}

// TraceTransaction implements debug_traceTransaction.
//
// KNOWN LIMITATION (Phase 5): This implementation re-executes the call
// against the CURRENT StateDB, not a historical snapshot of the pre-execution
// state.  For read-only / view calls the gas usage and return value are
// accurate.  For state-mutating calls the opcode trace may differ from the
// original execution if storage has changed since the transaction landed.
//
// Full historical tracing (fetching the Pebble snapshot at the parent block's
// stateRoot) is deferred to Phase 5.  Until then, Foundry users should pass
// --no-storage-caching to forge script/test when replay accuracy is required.
func (s *ServiceImpl) TraceTransaction(ctx context.Context, txHash string) (json.RawMessage, error) {
	_, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// Normalise hash
	if !strings.HasPrefix(strings.ToLower(txHash), "0x") {
		txHash = "0x" + txHash
	}

	// Fetch the original transaction from ThebeDB
	zkTx, err := DB_OPs.GetTransactionByHash(nil, txHash)
	if err != nil {
		return nil, fmt.Errorf("TraceTransaction: tx not found: %w", err)
	}
	if zkTx == nil {
		return nil, fmt.Errorf("TraceTransaction: tx not found")
	}

	// Derive call parameters
	var from common.Address
	if zkTx.From != nil {
		from = *zkTx.From
	}

	var to *common.Address
	if zkTx.To != nil {
		addr := *zkTx.To
		to = &addr
	}

	value := zkTx.Value
	if value == nil {
		value = new(big.Int)
	}

	gasLimit := zkTx.GasLimit
	if gasLimit == 0 {
		gasLimit = 3_000_000 // sensible default
	}

	// Initialise a best-effort current StateDB
	// NOTE: This uses the live state, not the historical pre-tx snapshot.
	traceResult, err := scTracer.TraceTransaction(
		from,
		to,
		zkTx.Data,
		value,
		gasLimit,
		s.ChainIDValue,
	)
	if err != nil {
		return nil, err
	}

	return traceResult, nil
}

func (s *ServiceImpl) TxPoolContent(ctx context.Context) (map[string]any, error) {
	routingClient, err := block.GetRoutingClient()
	if err != nil {
		return nil, fmt.Errorf("txpool_content: routing client unavailable: %w", err)
	}

	// Cap at 5000. MRE rejects limit <= 0, and pre-allocates make([]*Tx, 0, limit),
	// so MaxInt32 would be a memory bomb. True "unbounded" semantics would need an
	// MRE-side change to treat limit=0 as capped-prealloc; use this constant until then.
	batch, err := routingClient.PeekPendingTransactions(ctx, 5000)
	if err != nil {
		return nil, fmt.Errorf("txpool_content: %w", err)
	}

	// Group by sender → nonce → tx object (standard txpool_content shape).
	pending := make(map[string]map[string]any)
	for _, tx := range batch.GetTransactions() {
		from := strings.ToLower(tx.GetFrom())
		if from == "" {
			continue
		}
		if pending[from] == nil {
			pending[from] = make(map[string]any)
		}
		nonce := fmt.Sprintf("%d", tx.GetNonce())
		pending[from][nonce] = mempoolTxToRPCObject(tx)
	}

	return map[string]any{
		"pending": pending,
		"queued":  map[string]any{}, // JMDN mempool has no nonce-gap staging
	}, nil
}

// mempoolTxToRPCObject converts a proto Transaction to the Ethereum JSON-RPC tx object shape.
func mempoolTxToRPCObject(tx interface {
	GetHash() string
	GetFrom() string
	GetTo() string
	GetValue() string
	GetNonce() uint64
	GetGasLimit() string
	GetGasPrice() string
	GetMaxFee() string
	GetMaxPriorityFee() string
	GetData() []byte
	GetType() uint32
	GetV() string
	GetR() string
	GetS() string
}) map[string]any {
	decToHex := func(dec string) string {
		if dec == "" {
			return "0x0"
		}
		n, ok := new(big.Int).SetString(dec, 10)
		if !ok || n == nil {
			return "0x0"
		}
		return "0x" + n.Text(16)
	}

	// Contract creations have an empty "to" field; geth renders those as null.
	var to any
	if t := tx.GetTo(); t != "" {
		to = strings.ToLower(t)
	}

	obj := map[string]any{
		"blockHash":        nil,
		"blockNumber":      nil,
		"transactionIndex": nil,
		"hash":             tx.GetHash(),
		"from":             strings.ToLower(tx.GetFrom()),
		"to":               to,
		"nonce":            fmt.Sprintf("0x%x", tx.GetNonce()),
		"gas":              decToHex(tx.GetGasLimit()),
		"value":            decToHex(tx.GetValue()),
		"input":            "0x" + hex.EncodeToString(tx.GetData()),
		"type":             fmt.Sprintf("0x%x", tx.GetType()),
		"v":                tx.GetV(), // already "0x…" hex — see getSignatureString, gRPCclient.go:756
		"r":                tx.GetR(),
		"s":                tx.GetS(),
	}

	if tx.GetType() == 2 {
		obj["maxFeePerGas"] = decToHex(tx.GetMaxFee())
		obj["maxPriorityFeePerGas"] = decToHex(tx.GetMaxPriorityFee())
	} else {
		obj["gasPrice"] = decToHex(tx.GetGasPrice())
	}

	return obj
}
