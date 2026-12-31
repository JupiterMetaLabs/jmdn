package contractDB

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"sync"

	"github.com/JupiterMetaLabs/ion"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	pbdid "gossipnode/DID/proto"
)

// ============================================================================
// StateDB interface (public — extend vm.StateDB with JMDN-specific methods)
// ============================================================================

// StateDB extends go-ethereum's vm.StateDB with persistence and balance-tracking
// methods required by the JMDN node.
type StateDB interface {
	vm.StateDB

	// CommitToDB writes all pending state changes to the underlying database.
	// If deleteEmptyObjects is true, accounts that become empty are removed.
	CommitToDB(deleteEmptyObjects bool) (common.Hash, error)

	// Finalise is declared by the embedded vm.StateDB above. Do not redeclare it
	// here: since go-ethereum v1.17.5 its signature is
	// Finalise(bool) *bal.ConstructionBlockAccessList, and a second declaration
	// with any signature is a duplicate-method error.

	// GetBalanceChanges returns every address whose balance changed this
	// transaction and its new balance.
	GetBalanceChanges() map[common.Address]*uint256.Int
}

// ============================================================================
// ContractDB — the vm.StateDB implementation
// ============================================================================

// ContractDB implements vm.StateDB using a stateObject model backed by PebbleDB
// (via StateRepository) for code/storage and the JMDN DID service for balances/nonces.
type ContractDB struct {
	// Persistence backends
	didClient pbdid.DIDServiceClient // DID service — balance and nonce source (debug/RPC path)
	repo      StateRepository        // Local KV — code, storage, receipts, metadata

	// accountSrc, when non-nil, is the LOCAL committed-ledger balance/nonce source
	// used on the consensus apply path INSTEAD of the non-deterministic DID gRPC
	// read (audit EVM-A16). A read error is recorded in dbErr (sticky, fail-closed)
	// and MUST abort the tx/block — the executor checks DBError() after execution.
	accountSrc AccountReader
	dbErr      error

	// lazyDBErr is the sticky read error from the LAZY storage/code load paths
	// (getState/getCommittedState -> loadStorage, and getCode). Those paths run
	// OUTSIDE getStateObject's write lock, and via CommitToDB -> isEmpty ->
	// getCodeHash -> getCode they can also run while c.lock is already held, so a
	// dedicated mutex is used instead of the non-reentrant c.lock. Folded into
	// DBError() alongside dbErr so a genuine storage/code read failure aborts the
	// tx/block fail-closed (EVM-A16 parity with the balance/nonce read path).
	lazyDBErr   error
	lazyDBErrMu sync.Mutex

	// In-memory account cache
	stateObjects map[common.Address]*stateObject

	// Snapshot / revert support
	journal *journal

	// EVM execution state
	refund     uint64
	logs       []*types.Log
	accessList *accessList

	// Self-beneficiary SELFDESTRUCT tracking. Under the pre-Cancun opcode a
	// contract that names itself as beneficiary loses its balance without any
	// account being credited (go-ethereum skips AddBalance when this ==
	// beneficiary), so the value leaves circulation. sdCredited is set by the
	// beneficiary credit of the SELFDESTRUCT being executed and cleared by its
	// debit; selfBurns lists each debit that had no credit. selfBurns is
	// journaled, so a reverted call frame drops its entries.
	sdCredited bool
	selfBurns  []selfBurn

	// reads records the state the EVM read (StateReads).
	reads readSet

	// Current transaction context (for storage metadata timestamps)
	currentTxHash common.Hash
	currentBlock  uint64

	lock sync.RWMutex
}

// Ensure ContractDB satisfies both interfaces at compile time.
var _ vm.StateDB = (*ContractDB)(nil)
var _ StateDB = (*ContractDB)(nil)

// NewContractDB creates a ContractDB instance ready for EVM execution.
func NewContractDB(didClient pbdid.DIDServiceClient, repo StateRepository) *ContractDB {
	return &ContractDB{
		didClient:    didClient,
		repo:         repo,
		stateObjects: make(map[common.Address]*stateObject),
		journal:      newJournal(),
		logs:         make([]*types.Log, 0),
		accessList:   newAccessList(),
	}
}

// SetBlockContext updates the transaction hash and block number used when
// recording storage metadata. Call this at the start of each transaction.
//
// Renamed from SetTxContext in the go-ethereum v1.17.5 migration: vm.StateDB now
// declares SetTxContext(common.Hash, int, uint32) with different arity and
// meaning (EIP-7928 block-access-list indices, no block number). Overwriting this
// method to satisfy the interface would have silently dropped currentBlock, which
// storage metadata depends on.
func (c *ContractDB) SetBlockContext(txHash common.Hash, blockNumber uint64) {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.currentTxHash = txHash
	c.currentBlock = blockNumber
}

// SetTxContext satisfies vm.StateDB (go-ethereum v1.17.5+). ti and
// blockAccessIndex are EIP-7928 block-access-list inputs, which JMDT does not
// build — see the note on Finalise. Block context is set via SetBlockContext.
func (c *ContractDB) SetTxContext(thash common.Hash, ti int, blockAccessIndex uint32) {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.currentTxHash = thash
}

// ============================================================================
// Persistence
// ============================================================================

// CommitToDB writes all dirty state to the store, key by key. It is NOT atomic: a
// crash or an error part-way leaves some keys written. Block apply does not use
// it; it stages the writes (StageCommit) so they are covered by the
// transaction's recovery record (DB_OPs.ApplyContractTx).
func (c *ContractDB) CommitToDB(deleteEmptyObjects bool) (common.Hash, error) {
	c.lock.Lock()
	defer c.lock.Unlock()

	batch := c.repo.NewBatch()
	defer batch.Close()

	digest, err := c.stageDirty(batch, deleteEmptyObjects)
	if err != nil {
		return common.Hash{}, err
	}
	if err := batch.Commit(); err != nil {
		return common.Hash{}, err
	}

	c.journal = newJournal()
	return digest, nil // deterministic state-change digest (P4: full MPT root)
}

// StageCommit returns the writes CommitToDB would perform, in the same order,
// and the same digest. It writes nothing. Like CommitToDB it ends this
// ContractDB's use: its state is considered committed.
func (c *ContractDB) StageCommit(deleteEmptyObjects bool) ([]KVWrite, common.Hash, error) {
	c.lock.Lock()
	defer c.lock.Unlock()

	batch := c.repo.NewBatch()
	defer batch.Close()

	stager, ok := batch.(interface{ KVWrites() ([]KVWrite, error) })
	if !ok {
		return nil, common.Hash{}, fmt.Errorf("StageCommit: %T cannot list its writes", batch)
	}
	digest, err := c.stageDirty(batch, deleteEmptyObjects)
	if err != nil {
		return nil, common.Hash{}, err
	}
	writes, err := stager.KVWrites()
	if err != nil {
		return nil, common.Hash{}, fmt.Errorf("StageCommit: %w", err)
	}

	c.journal = newJournal()
	return writes, digest, nil
}

// stageDirty adds every dirty object's writes to batch and returns their digest.
// Caller holds c.lock.
func (c *ContractDB) stageDirty(batch StateBatch, deleteEmptyObjects bool) (common.Hash, error) {
	// Deterministic order (audit EVM-09): collect dirty addresses and iterate
	// them sorted, so the batch WRITE order and the returned state digest are
	// identical on every node regardless of Go's random map iteration.
	dirty := make([]common.Address, 0, len(c.stateObjects))
	for addr, obj := range c.stateObjects {
		if obj.isDirty() {
			dirty = append(dirty, addr)
		}
	}
	hasher := newStateHasher()

	for _, addr := range sortedAddrs(dirty) {
		obj := c.stateObjects[addr]

		if deleteEmptyObjects && (obj.deleted || (obj.suicided && obj.isEmpty())) {
			batch.DeleteCode(addr)
			for _, key := range sortedHashKeys(obj.dirtyStorage) {
				batch.DeleteStorage(addr, key)
			}
			batch.DeleteNonce(addr)
			hasher.foldTombstone(addr)
			obj.commitState()
			continue
		}

		toWrite, toDelete, metaUpdates := obj.finalizeStorage()

		// Storage writes in sorted key order; metadata rides with its key.
		for _, key := range sortedHashKeys(toWrite) {
			value := toWrite[key]
			if err := batch.SaveStorage(addr, key, value); err != nil {
				return common.Hash{}, err
			}
			if meta, ok := metaUpdates[key]; ok {
				if err := batch.SaveStorageMetadata(addr, key, meta); err != nil {
					return common.Hash{}, err
				}
			}
			hasher.foldStorageWrite(addr, key, value)
		}
		// Storage deletions in sorted key order.
		sort.Slice(toDelete, func(i, j int) bool { return bytes.Compare(toDelete[i][:], toDelete[j][:]) < 0 })
		for _, key := range toDelete {
			if err := batch.DeleteStorage(addr, key); err != nil {
				return common.Hash{}, err
			}
			if err := batch.DeleteStorageMetadata(addr, key); err != nil {
				return common.Hash{}, err
			}
			hasher.foldStorageDelete(addr, key)
		}

		if obj.dirtyCode {
			code := obj.getCode()
			if l := logger(); l != nil {
				l.Debug(context.Background(), "CommitToDB: writing code",
					ion.String("addr", addr.Hex()),
					ion.Int("code_len", len(code)),
				)
			}
			if len(code) == 0 {
				if err := batch.DeleteCode(addr); err != nil {
					return common.Hash{}, err
				}
			} else {
				if err := batch.SaveCode(addr, code); err != nil {
					return common.Hash{}, err
				}
			}
			hasher.foldCode(addr, code)
		}

		if obj.dirtyNonce {
			if err := batch.SaveNonce(addr, obj.getNonce()); err != nil {
				return common.Hash{}, err
			}
			hasher.foldNonce(addr, obj.getNonce())
		}

		obj.commitState()
	}
	return hasher.sum(), nil
}

// GetBalanceChanges returns addresses whose balance changed and their new values.
func (c *ContractDB) GetBalanceChanges() map[common.Address]*uint256.Int {
	c.lock.RLock()
	defer c.lock.RUnlock()

	changes := make(map[common.Address]*uint256.Int)
	for addr, obj := range c.stateObjects {
		if !obj.isDirty() {
			continue
		}
		if obj.data.Balance == nil || obj.originAccount.Balance == nil {
			continue
		}
		if obj.data.Balance.Cmp(obj.originAccount.Balance) != 0 {
			changes[addr] = new(uint256.Int).Set(obj.data.Balance)
		}
	}
	return changes
}

// Finalise is called after each EVM transaction to mark the end of that
// transaction's state.
//
// Returns nil: the *bal.ConstructionBlockAccessList return value was added in
// go-ethereum v1.17.5 for EIP-7928 block access lists, which JMDT does not build.
// nil is safe — every go-ethereum caller nil-checks it (bal.Merge early-returns
// on nil, core/types/bal/bal.go:158) and go-ethereum's own StateDB.Finalise also
// returns nil on the non-Amsterdam path. Nothing in core/vm calls Finalise at all;
// jmdn drives the EVM through NewEVM/Call/Create.
//
// TODO(EIP-7928): return a populated *bal.ConstructionBlockAccessList if JMDT
// ever activates Amsterdam.
func (c *ContractDB) Finalise(deleteEmptyObjects bool) *bal.ConstructionBlockAccessList {
	return nil
}

// Touch satisfies vm.StateDB (go-ethereum v1.17.5+).
//
// go-ethereum calls this only under rules.IsAmsterdam, from
// RunPrecompiledContract (core/vm/contracts.go:278), to register precompile
// accounts in the block access list. JMDT does not activate Amsterdam, so it is
// never invoked. If Amsterdam is ever activated this must load the state object —
// go-ethereum's own implementation is `s.getStateObject(addr)` — or precompile
// accounts will be silently omitted from BAL recording.
func (c *ContractDB) Touch(common.Address) {}

// ============================================================================
// Metadata & Receipt persistence
// ============================================================================

// SetContractMetadata stores deployment metadata for a contract address.
func (c *ContractDB) SetContractMetadata(addr common.Address, meta ContractMetadata) error {
	c.lock.Lock()
	defer c.lock.Unlock()

	data, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("failed to marshal contract metadata: %w", err)
	}
	batch := c.repo.NewBatch()
	defer batch.Close()
	if err := batch.SaveContractMetadata(addr, data); err != nil {
		return err
	}
	return batch.Commit()
}

// GetContractMetadata retrieves deployment metadata for a contract address.
func (c *ContractDB) GetContractMetadata(addr common.Address) (*ContractMetadata, error) {
	c.lock.RLock()
	defer c.lock.RUnlock()

	data, err := c.repo.GetContractMetadata(context.Background(), addr)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, nil
	}
	var meta ContractMetadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, fmt.Errorf("failed to unmarshal contract metadata: %w", err)
	}
	return &meta, nil
}

// WriteReceipt stores a transaction receipt.
func (c *ContractDB) WriteReceipt(receipt TransactionReceipt) error {
	c.lock.Lock()
	defer c.lock.Unlock()

	data, err := json.Marshal(receipt)
	if err != nil {
		return fmt.Errorf("failed to marshal receipt: %w", err)
	}
	batch := c.repo.NewBatch()
	defer batch.Close()
	if err := batch.SaveReceipt(receipt.TxHash, data); err != nil {
		return err
	}
	return batch.Commit()
}

// GetReceipt retrieves a transaction receipt by its hash.
func (c *ContractDB) GetReceipt(txHash common.Hash) (*TransactionReceipt, error) {
	c.lock.RLock()
	defer c.lock.RUnlock()

	data, err := c.repo.GetReceipt(context.Background(), txHash)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, nil
	}
	var receipt TransactionReceipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		return nil, fmt.Errorf("failed to unmarshal receipt: %w", err)
	}
	return &receipt, nil
}

// ============================================================================
// EVM Mechanics
// ============================================================================

func (c *ContractDB) AddRefund(gas uint64) {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.journal.append(refundChange{prev: c.refund})
	c.refund += gas
}

func (c *ContractDB) SubRefund(gas uint64) {
	c.lock.Lock()
	defer c.lock.Unlock()
	if gas > c.refund {
		if l := logger(); l != nil {
			l.Warn(context.Background(), "SubRefund underflow prevented, clamping to 0",
				ion.Uint64("current_refund", c.refund),
				ion.Uint64("sub_amount", gas),
			)
		}
		c.refund = 0
		return
	}
	c.refund -= gas
}

func (c *ContractDB) GetRefund() uint64 {
	c.lock.RLock()
	defer c.lock.RUnlock()
	return c.refund
}

func (c *ContractDB) AddLog(log *types.Log) {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.journal.append(addLogChange{txhash: log.TxHash})
	c.logs = append(c.logs, log)
}

func (c *ContractDB) GetLogs(_ common.Hash, _ uint64, _ common.Hash) []*types.Log {
	c.lock.RLock()
	defer c.lock.RUnlock()
	return c.logs
}

// Logs returns all logs captured since the last reset.
func (c *ContractDB) Logs() []*types.Log {
	c.lock.RLock()
	defer c.lock.RUnlock()
	return c.logs
}

// ============================================================================
// Required vm.StateDB interface stubs
// ============================================================================

func (c *ContractDB) Witness() *stateless.Witness { return nil }

func (c *ContractDB) AccessEvents() *state.AccessEvents { return nil }

func (c *ContractDB) Prepare(_ params.Rules, _, _ common.Address, _ *common.Address, _ []common.Address, _ types.AccessList) {
}

func (c *ContractDB) AddressInAccessList(addr common.Address) bool {
	return c.accessList.ContainsAddress(addr)
}

func (c *ContractDB) SlotInAccessList(addr common.Address, slot common.Hash) (bool, bool) {
	return c.accessList.Contains(addr, slot)
}

func (c *ContractDB) AddAddressToAccessList(addr common.Address) {
	c.journal.append(accessListAddAccountChange{address: &addr})
	c.accessList.AddAddress(addr)
}

func (c *ContractDB) AddSlotToAccessList(addr common.Address, slot common.Hash) {
	c.journal.append(accessListAddSlotChange{address: &addr, slot: &slot})
	c.accessList.AddSlot(addr, slot)
}

func (c *ContractDB) AddPreimage(_ common.Hash, _ []byte) {}

func (c *ContractDB) ForEachStorage(_ common.Address, _ func(key, value common.Hash) bool) error {
	return nil
}

func (c *ContractDB) GetStateAndCommittedState(addr common.Address, key common.Hash) (common.Hash, common.Hash) {
	return c.GetState(addr, key), c.GetCommittedState(addr, key)
}

func (c *ContractDB) IsNewContract(_ common.Address) bool { return false }

func (c *ContractDB) GetTransientState(_ common.Address, _ common.Hash) common.Hash {
	return common.Hash{}
}

func (c *ContractDB) SetTransientState(_ common.Address, _, _ common.Hash) {}
func (c *ContractDB) GetStorageRoot(_ common.Address) common.Hash          { return common.Hash{} }

func (c *ContractDB) GetSelfDestruction(_ common.Address) bool { return false }

// ============================================================================
// Lightweight helpers (use shared singletons directly — no full StateDB needed)
// ============================================================================

// HasCode returns true if the given address has contract bytecode stored in the
// shared KVStore.  This is a cheap read-only check that avoids the overhead of
// spinning up a full ContractDB / StateDB.  Returns false when the store is
// uninitialised or the address holds no code; a GENUINE backend read error
// fails closed (returns true) so the tx routes to the EVM apply path and
// aborts there via the sticky dbErr — see the err != nil branch below.
func HasCode(addr common.Address) bool {
	if sharedKVStore == nil {
		return false
	}
	val, err := sharedKVStore.Get(makeCodeKey(addr))
	if err != nil {
		// Fail closed (EVM-A16). The KVStore contract is not-found = (nil, nil), so
		// a non-nil err is ALWAYS a genuine backend read failure, never absence.
		// Returning false here would let a transient local read degrade a contract
		// CALL onto the plain value-transfer path (via IsContractTx) on only the
		// erroring node -> silent chain split. Report presence=true instead so the
		// tx is routed to the EVM apply path, where ContractDB.getCode re-hits the
		// same read error, sets the sticky lazyDBErr, and DBError() aborts the block.
		return true
	}
	return len(val) > 0
}

// GetCodeBytes returns the raw bytecode for a contract from the shared KVStore.
// Returns (nil, false) when the KVStore is uninitialised or no code is found.
// Used by the pull-on-demand responder to transfer bytecode to requesting nodes.
func GetCodeBytes(addr common.Address) ([]byte, bool) {
	if sharedKVStore == nil {
		return nil, false
	}
	val, err := sharedKVStore.Get(makeCodeKey(addr))
	if err != nil || len(val) == 0 {
		return nil, false
	}
	return val, true
}

// StoreCodeBytes writes raw bytecode for a contract into the shared KVStore.
// Used by the pull-on-demand client to persist bytecode received from a peer.
// No-op if the KVStore is uninitialised.
func StoreCodeBytes(addr common.Address, code []byte) error {
	if sharedKVStore == nil {
		return fmt.Errorf("contractDB: KVStore not initialised, cannot store code for %s", addr.Hex())
	}
	if len(code) == 0 {
		return nil
	}
	return sharedKVStore.Set(makeCodeKey(addr), code)
}

// ============================================================================
// Process-wide singletons (set at startup by server_integration.go / cmd/main.go)
// ============================================================================

// sharedKVStore is the singleton KVStore shared across all EVM executions in this process.
// It prevents multiple PebbleDB file locks from being acquired.
var sharedKVStore KVStore

// sharedStateRepo is the singleton StateRepository used by request-scoped
// InitializeStateDB calls (router handlers, estimators, tracers).
var sharedStateRepo StateRepository

// SetSharedStateRepository stores the process-wide StateRepository singleton.
// Must be configured during startup before any EVM processing begins.
func SetSharedStateRepository(repo StateRepository) {
	sharedStateRepo = repo
}

// sharedDIDClient is the singleton gRPC client for the DID service.
// Reusing one connection avoids dialling per deployment.
var sharedDIDClient pbdid.DIDServiceClient

// SetSharedDIDClient stores the process-wide DID gRPC client singleton.
// Must be called once at startup (by server_integration.go or cmd/main.go).
func SetSharedDIDClient(client pbdid.DIDServiceClient) {
	sharedDIDClient = client
}

// sharedAccountSrc is the process-wide local-ledger balance/nonce source
// (DB_OPs.ContractAccountSource) — the SAME authority the consensus apply path
// uses (EVM-A16). When set, request-scoped StateDBs built by InitializeStateDB
// (eth_call, eth_estimateGas, tracers) read balances from the committed ledger
// instead of the DID gRPC service.
//
// Why this matters: the DID service only knows EOA/DID accounts. A CONTRACT
// address has no DID document, so loadAccountFromDID returned balance 0 for
// every contract on the read path. address(this).balance / SELFBALANCE / BALANCE
// inside eth_call were therefore always 0 for contracts, and eth_estimateGas
// reverted on any require(address(this).balance >= x) — while the same tx
// succeeded when applied in a block (ledger-backed). Observed on JMDT testnet
// with JMDTVault.release(): "insufficient locked balance" in estimation only.
var sharedAccountSrc AccountReader

// SetSharedAccountSource stores the process-wide ledger account source used by
// InitializeStateDB. Must be called once at startup (cmd/main.go), alongside
// evmexec.Register, so the RPC read path and the apply path agree on balances.
func SetSharedAccountSource(src AccountReader) {
	sharedAccountSrc = src
}

// InitializeStateDB creates a new StateDB instance for EVM execution.
// It reuses the process-wide singletons where available and falls back to
// env-var-configured connections for standalone / test use.
//
// Balance/nonce authority, in order of preference:
//  1. sharedAccountSrc (local committed ledger — identical to the apply path)
//  2. DID gRPC client (legacy; EOAs only, contracts read as balance 0)
func InitializeStateDB() (StateDB, error) {
	if sharedAccountSrc != nil {
		if sharedStateRepo == nil {
			return nil, fmt.Errorf("contractDB: StateRepository not initialised (Thebe repository is required)")
		}
		return NewContractDBWithAccountSource(sharedAccountSrc, sharedStateRepo), nil
	}

	// Resolve DID client
	var didClient pbdid.DIDServiceClient
	if sharedDIDClient != nil {
		didClient = sharedDIDClient
	} else {
		didAddr := "localhost:15052"
		if addr := os.Getenv("JMDN_PORTS_DID_ADDR"); addr != "" {
			didAddr = addr
		}
		didConn, connErr := grpc.NewClient(didAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if connErr != nil {
			return nil, fmt.Errorf("failed to connect to DID service at %s: %w", didAddr, connErr)
		}
		didClient = pbdid.NewDIDServiceClient(didConn)
	}

	// Resolve StateRepository
	if sharedStateRepo == nil {
		return nil, fmt.Errorf("contractDB: StateRepository not initialised (Thebe repository is required)")
	}

	return NewContractDB(didClient, sharedStateRepo), nil
}
