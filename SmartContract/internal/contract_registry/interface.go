package contract_registry

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"

	"gossipnode/SmartContract/pkg/types"
)

// ErrContractNotFound means the registry holds no metadata for the address.
// The registry is filled only for contracts whose metadata reached this node
// (a deploy that carried an ABI); a contract deployed by an ordinary raw
// transaction has code in state but no registry entry, so a miss is a normal
// answer, not a failure. GetContract wraps it (errors.Is); the text stays
// "contract not found: <address>".
var ErrContractNotFound = errors.New("contract not found")

// RegistryDB defines the interface for contract registry operations
// This stores and queries contract metadata in contractsdb
type RegistryDB interface {
	// RegisterContract stores a new deployed contract in the registry
	RegisterContract(ctx context.Context, metadata *types.ContractMetadata) error

	// GetContract retrieves contract metadata by address
	GetContract(ctx context.Context, address common.Address) (*types.ContractMetadata, error)

	// ListContracts returns contracts matching the given options
	// If limit is 0, a default limit is applied
	ListContracts(ctx context.Context, opts *ListOptions) ([]*types.ContractMetadata, error)

	// ContractExists checks if a contract exists at the given address
	ContractExists(ctx context.Context, address common.Address) (bool, error)

	// GetTotalCount returns the total number of registered contracts
	GetTotalCount(ctx context.Context) (uint64, error)

	// Close closes the database connection
	Close() error
}

// ListOptions defines filtering options for listing contracts
type ListOptions struct {
	// Filter by deployer address (optional)
	Deployer common.Address

	// Filter by time range (optional)
	FromTime int64
	ToTime   int64

	// Filter by block range (optional)
	FromBlock uint64
	ToBlock   uint64

	// Pagination
	Offset uint64
	Limit  uint32
}
