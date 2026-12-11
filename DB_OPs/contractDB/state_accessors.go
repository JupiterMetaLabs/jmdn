package contractDB

import (
	"context"

	"github.com/JupiterMetaLabs/ion"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/holiman/uint256"
)

// ============================================================================
// Internal state object access
// ============================================================================

// getStateObject returns the state object for addr (lazy-loading from DB).
// Returns nil only if addr has never been touched and doesn't exist in DB.
func (c *ContractDB) getStateObject(addr common.Address) *stateObject {
	c.lock.RLock()
	if obj, ok := c.stateObjects[addr]; ok {
		c.lock.RUnlock()
		return obj
	}
	c.lock.RUnlock()

	c.lock.Lock()
	defer c.lock.Unlock()

	// Double-check after acquiring write lock.
	if obj, ok := c.stateObjects[addr]; ok {
		return obj
	}

	// Balance/nonce source. On the consensus apply path use the LOCAL committed
	// ledger (deterministic, EVM-A16) and FAIL CLOSED on a read error; otherwise
	// fall back to the DID service (loopback debug/RPC path, unchanged).
	var accountData *AccountData
	if c.accountSrc != nil {
		ad, err := loadAccountFromReader(c.accountSrc, addr)
		if err != nil {
			if isAccountNotFound(err) {
				// Unknown account = empty (balance 0, nonce 0). This is NOT a read
				// error: eth_call must work from ANY address (cast/viem default
				// from=0x0), and on the apply path a genuinely new account is empty.
				// Do NOT set the sticky error — that would fail the call/block closed.
				ad = NewAccountData()
			} else {
				// Genuine read error (overflow, backend down): fail closed. We hold
				// the write lock; the executor aborts the tx/block after execution.
				// Use a zero account meanwhile so unwind has no nil deref.
				c.setDBError(err)
				ad = NewAccountData()
			}
		}
		accountData = ad
	} else {
		accountData = loadAccountFromDID(c.didClient, addr)
	}
	localData := loadAccountFromLocalDB(c.repo, addr)
	if localData.Nonce > accountData.Nonce {
		accountData.Nonce = localData.Nonce
	}

	obj := newStateObject(c, addr, accountData)
	c.stateObjects[addr] = obj
	return obj
}

// getOrNewStateObject returns the state object for addr, creating it if absent.
func (c *ContractDB) getOrNewStateObject(addr common.Address) *stateObject {
	if obj := c.getStateObject(addr); obj != nil {
		return obj
	}

	c.lock.Lock()
	defer c.lock.Unlock()

	if obj, ok := c.stateObjects[addr]; ok {
		return obj
	}

	obj := newStateObject(c, addr, NewAccountData())
	c.stateObjects[addr] = obj
	c.journal.append(createObjectChange{account: &addr})
	return obj
}

// ============================================================================
// Account lifecycle
// ============================================================================

// CreateAccount creates a new account for addr (or marks it dirty if it exists).
func (c *ContractDB) CreateAccount(addr common.Address) {
	obj := c.getOrNewStateObject(addr)
	if obj != nil {
		obj.markDirty()
	}
}

// CreateContract is an alias for CreateAccount used during contract deployment.
func (c *ContractDB) CreateContract(addr common.Address) {
	c.CreateAccount(addr)
}

// ============================================================================
// Balance
// ============================================================================

func (c *ContractDB) SubBalance(addr common.Address, amount *uint256.Int, reason tracing.BalanceChangeReason) uint256.Int {
	obj := c.getStateObject(addr)
	if obj == nil {
		return uint256.Int{}
	}
	prev := obj.getBalance()
	c.journal.append(balanceChange{account: &addr, prev: prev})
	obj.subBalance(amount)
	if reason == tracing.BalanceDecreaseSelfdestruct {
		c.recordSelfDestructDebit(addr, amount)
	}
	if l := logger(); l != nil {
		l.Debug(context.Background(), "SubBalance",
			ion.String("addr", addr.Hex()),
			ion.String("amount", amount.String()),
			ion.String("new_balance", obj.getBalance().String()),
		)
	}
	return *obj.getBalance()
}

func (c *ContractDB) AddBalance(addr common.Address, amount *uint256.Int, reason tracing.BalanceChangeReason) uint256.Int {
	obj := c.getStateObject(addr)
	if obj == nil {
		return uint256.Int{}
	}
	prev := obj.getBalance()
	c.journal.append(balanceChange{account: &addr, prev: prev})
	obj.addBalance(amount)
	if reason == tracing.BalanceIncreaseSelfdestruct {
		c.sdCredited = true
	}
	if l := logger(); l != nil {
		l.Debug(context.Background(), "AddBalance",
			ion.String("addr", addr.Hex()),
			ion.String("amount", amount.String()),
			ion.String("new_balance", obj.getBalance().String()),
		)
	}
	return *obj.getBalance()
}

func (c *ContractDB) GetBalance(addr common.Address) *uint256.Int {
	c.readAccount(addr, StateBalance)
	obj := c.getStateObject(addr)
	if obj == nil {
		return uint256.NewInt(0)
	}
	return obj.getBalance()
}

// ============================================================================
// Nonce
// ============================================================================

func (c *ContractDB) GetNonce(addr common.Address) uint64 {
	c.readAccount(addr, StateNonce)
	obj := c.getStateObject(addr)
	if obj == nil {
		return 0
	}
	return obj.getNonce()
}

func (c *ContractDB) SetNonce(addr common.Address, nonce uint64, reason tracing.NonceChangeReason) {
	obj := c.getOrNewStateObject(addr)
	if obj == nil {
		return
	}
	c.journal.append(nonceChange{account: &addr, prev: obj.getNonce()})
	obj.setNonce(nonce)
}

// ============================================================================
// Code
// ============================================================================

func (c *ContractDB) GetCodeHash(addr common.Address) common.Hash {
	c.readAccount(addr, StateCode)
	obj := c.getStateObject(addr)
	if obj == nil {
		return common.Hash{}
	}
	return common.BytesToHash(obj.getCodeHash())
}

func (c *ContractDB) GetCode(addr common.Address) []byte {
	c.readAccount(addr, StateCode)
	obj := c.getStateObject(addr)
	if obj == nil {
		return nil
	}
	return obj.getCode()
}

func (c *ContractDB) SetCode(addr common.Address, code []byte, reason tracing.CodeChangeReason) []byte {
	obj := c.getOrNewStateObject(addr)
	if obj == nil {
		return nil
	}
	c.journal.append(codeChange{
		account:  &addr,
		prevcode: obj.getCode(),
		prevhash: obj.getCodeHash(),
	})
	obj.setCode(code)
	return code
}

func (c *ContractDB) GetCodeSize(addr common.Address) int {
	c.readAccount(addr, StateCode)
	obj := c.getStateObject(addr)
	if obj == nil {
		return 0
	}
	return obj.getCodeSize()
}

// ============================================================================
// Storage
// ============================================================================

func (c *ContractDB) GetState(addr common.Address, key common.Hash) common.Hash {
	c.readSlot(addr, key)
	obj := c.getStateObject(addr)
	if obj == nil {
		return common.Hash{}
	}
	return obj.getState(key)
}

func (c *ContractDB) SetState(addr common.Address, key common.Hash, value common.Hash) common.Hash {
	obj := c.getOrNewStateObject(addr)
	if obj == nil {
		return common.Hash{}
	}
	c.journal.append(storageChange{account: &addr, key: key, prevalue: obj.getState(key)})
	obj.setState(key, value)
	return value
}

func (c *ContractDB) GetCommittedState(addr common.Address, key common.Hash) common.Hash {
	c.readSlot(addr, key)
	obj := c.getStateObject(addr)
	if obj == nil {
		return common.Hash{}
	}
	return obj.getCommittedState(key)
}

// ============================================================================
// Snapshot / revert
// ============================================================================

func (c *ContractDB) Snapshot() int {
	c.lock.RLock()
	defer c.lock.RUnlock()
	return c.journal.length()
}

// RevertToSnapshot undoes all state changes since snapshot.
// NOTE: Must NOT hold c.lock here — journal revert callbacks call getStateObject
// which acquires the same RWMutex (Go's RWMutex is not re-entrant).
func (c *ContractDB) RevertToSnapshot(snapshot int) {
	c.journal.revert(c, snapshot)
}

// ============================================================================
// Account existence
// ============================================================================

func (c *ContractDB) Exist(addr common.Address) bool {
	c.readAccount(addr, StateExistence)
	obj := c.getStateObject(addr)
	return obj != nil && !obj.isEmpty()
}

func (c *ContractDB) Empty(addr common.Address) bool {
	c.readAccount(addr, StateExistence)
	obj := c.getStateObject(addr)
	return obj == nil || obj.isEmpty()
}

// ============================================================================
// Self-destruct
// ============================================================================

func (c *ContractDB) Suicide(addr common.Address) bool {
	obj := c.getStateObject(addr)
	if obj == nil {
		return false
	}
	c.journal.append(suicideChange{
		account:     &addr,
		prev:        obj.suicided,
		prevDeleted: obj.deleted,
		prevbalance: obj.getBalance(),
	})
	obj.suicide()
	return true
}

// recordSelfDestructDebit is called for the contract-side debit of a
// SELFDESTRUCT. go-ethereum credits the beneficiary first (AddBalance with
// BalanceIncreaseSelfdestruct) unless the beneficiary is the contract itself,
// then debits the contract (SubBalance with BalanceDecreaseSelfdestruct). A
// debit with no preceding credit is a self-beneficiary SELFDESTRUCT, whose
// amount leaves circulation; it is recorded even when the amount is zero, so a
// caller can tell that such a SELFDESTRUCT ran.
//
// This relies on the pre-Cancun call order. Cancun's SELFDESTRUCT (EIP-6780)
// debits an existing contract before crediting the beneficiary, which this
// would record as a burn; the apply-path executor refuses to start with Cancun
// or a later fork enabled (SmartContract/evmexec requirePreCancunForkSet).
func (c *ContractDB) recordSelfDestructDebit(addr common.Address, amount *uint256.Int) {
	credited := c.sdCredited
	c.sdCredited = false
	if credited {
		return
	}
	amt := new(uint256.Int)
	if amount != nil {
		amt.Set(amount)
	}
	c.journal.append(selfBurnChange{prevLen: len(c.selfBurns)})
	c.selfBurns = append(c.selfBurns, selfBurn{addr: addr, amount: amt})
}

// SelfBurns reports the self-beneficiary SELFDESTRUCTs of the execution that
// were not reverted: how many ran, and the total value they took out of
// circulation.
func (c *ContractDB) SelfBurns() (count int, total *uint256.Int) {
	total = new(uint256.Int)
	for _, b := range c.selfBurns {
		total.Add(total, b.amount)
	}
	return len(c.selfBurns), total
}

func (c *ContractDB) SelfDestruct(addr common.Address) {
	// The SELFDESTRUCT's credit/debit pair is complete by now; never let a
	// pending credit flag carry into a later SELFDESTRUCT.
	c.sdCredited = false
	c.Suicide(addr)
}

func (c *ContractDB) HasSuicided(addr common.Address) bool {
	c.readAccount(addr, StateCode)
	obj := c.getStateObject(addr)
	return obj != nil && obj.suicided
}

func (c *ContractDB) HasSelfDestructed(addr common.Address) bool {
	return c.HasSuicided(addr)
}

func (c *ContractDB) Selfdestruct6780(addr common.Address) {
	c.Suicide(addr)
}
