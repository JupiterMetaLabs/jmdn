package router

import (
	contractDB "gossipnode/DB_OPs/contractDB"
	"gossipnode/SmartContract/internal/contract_registry"
	"gossipnode/SmartContract/internal/evm"
	"gossipnode/config"
	pb "gossipnode/gETH/proto"

	"github.com/ethereum/go-ethereum/core/vm"
)

// Router handles Smart Contract gRPC requests
type Router struct {
	executor          evm.Executor
	stateDB           contractDB.StateDB
	contract_registry contract_registry.RegistryDB
	dbConn            *config.PooledConnection
	chainClient       pb.ChainClient
	chainID           int
	// newState builds a fresh StateDB over the shared state backend for one
	// read. nil: contractDB.InitializeStateDB. A seam for tests.
	newState func() (contractDB.StateDB, error)
}

// readState returns a StateDB for a single read at the current committed
// state. Reads never go through r.stateDB: a ContractDB caches every slot and
// code it has read (originStorage) and nothing invalidates that cache when a
// block commits, so a long-lived one keeps answering with the value it first
// saw.
func (r *Router) readState() (contractDB.StateDB, error) {
	if r.newState != nil {
		return r.newState()
	}
	return contractDB.InitializeStateDB()
}

// NewRouter creates a new Smart Contract Router
func NewRouter(chainID int, stateDB contractDB.StateDB, reg contract_registry.RegistryDB, dbConn *config.PooledConnection, chainClient pb.ChainClient) *Router {
	return &Router{
		executor:          evm.NewEVMExecutor(chainID),
		stateDB:           stateDB,
		contract_registry: reg,
		dbConn:            dbConn,
		chainClient:       chainClient,
		chainID:           chainID,
	}
}

// Close cleans up resources
func (r *Router) Close() error {
	// If stateDB has a Close method, call it
	// If registry has a Close method, call it
	if r.contract_registry != nil {
		return r.contract_registry.Close()
	}
	return nil
}

// StateDB returns the underlying StateDB
func (r *Router) StateDB() vm.StateDB {
	return r.stateDB
}

// Registry returns the underlying RegistryDB
func (r *Router) Registry() contract_registry.RegistryDB {
	return r.contract_registry
}
