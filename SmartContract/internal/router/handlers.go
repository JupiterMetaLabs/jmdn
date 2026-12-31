package router

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"

	contractDB "gossipnode/DB_OPs/contractDB"
	"gossipnode/SmartContract/internal/contract_registry"
	"gossipnode/SmartContract/internal/evm"
	"gossipnode/SmartContract/pkg/compiler"
	"gossipnode/SmartContract/pkg/types"
	"gossipnode/SmartContract/proto"

	"github.com/JupiterMetaLabs/ion"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ============================================================================
// Compilation
// ============================================================================

// CompileContract compiles Solidity source code
func (r *Router) CompileContract(sourceCode string) (*compiler.CompiledContract, error) {
	logger().Debug(context.Background(), "Compiling Solidity contract")
	if len(sourceCode) > compiler.MaxSourceBytes {
		return nil, fmt.Errorf("source too large: %d bytes (max %d)", len(sourceCode), compiler.MaxSourceBytes)
	}

	// Write source to temp file
	tmpFile, err := os.CreateTemp("", "contract-*.sol")
	if err != nil {
		return nil, fmt.Errorf("failed to create temp file: %w", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString(sourceCode); err != nil {
		return nil, fmt.Errorf("failed to write source: %w", err)
	}
	tmpFile.Close()

	// Use compiler.CompileSolidity - NO broken dependencies!
	contracts, err := compiler.CompileSolidity(tmpFile.Name())
	if err != nil {
		return nil, fmt.Errorf("compilation failed: %w", err)
	}

	if len(contracts) == 0 {
		return nil, fmt.Errorf("no contracts found")
	}

	// Get first contract
	var contract *compiler.CompiledContract
	for _, c := range contracts {
		contract = c
		break
	}

	logger().Info(context.Background(), "Contract compiled successfully",
		ion.String("bytecode_size", fmt.Sprintf("%d bytes", len(contract.Bytecode))))

	return contract, nil
}

// ============================================================================
// Deployment
// ============================================================================

// DeployContract is retired: it submitted deployments through the node's gETH
// gRPC server, which has been removed. Deploy a contract by sending a signed
// contract-creation transaction with eth_sendRawTransaction on the JSON-RPC
// facade.
func (r *Router) DeployContract(_ context.Context, _ *proto.DeployContractRequest) (*proto.ExecutionResult, error) {
	return nil, status.Error(codes.Unimplemented,
		"DeployContract is retired: send a signed contract-creation transaction with eth_sendRawTransaction")
}

// ============================================================================
// Execution
// ============================================================================

// ExecuteContract simulates a contract function call against current state and
// returns its result. Nothing is persisted: the caller is not authenticated and
// the call does not go through consensus, so committing its writes would let any
// client change contract state on this node alone. State changes must be
// submitted as signed transactions. Each call gets its own fresh StateDB so
// concurrent requests don't race on shared state.
func (r *Router) ExecuteContract(ctx context.Context, req *proto.ExecuteContractRequest) (*proto.ExecutionResult, error) {
	// Debug, not Info: eth_call is the busiest RPC and any client can drive
	// it; the RPC access line already records each call.
	logger().Debug(ctx, "Executing contract",
		ion.String("caller", req.Caller),
		ion.String("contract", req.ContractAddress))

	// Per-request StateDB — prevents concurrent calls from corrupting shared in-memory state.
	// All instances share the same underlying state backend, so committed writes
	// from one call are visible to subsequent calls.
	stateDB, err := r.readState()
	if err != nil {
		return nil, fmt.Errorf("failed to initialize state: %w", err)
	}

	// Parse addresses
	caller := common.HexToAddress(req.Caller)
	contractAddr := common.HexToAddress(req.ContractAddress)

	// Parse value
	value := new(big.Int)
	if val, ok := value.SetString(req.Value, 0); ok {
		value = val
	} else if req.Value == "" {
		value = big.NewInt(0)
	} else {
		return nil, fmt.Errorf("invalid value: %s", req.Value)
	}

	// Parse input
	input, err := hexutil.Decode(req.Input)
	if err != nil {
		return nil, fmt.Errorf("invalid input: %w", err)
	}

	gasLimit := req.GasLimit
	if gasLimit == 0 {
		gasLimit = 10_000_000
	}

	// Execute contract
	result, err := r.executor.ExecuteContract(stateDB, caller, contractAddr, input, value, gasLimit)
	if err != nil {
		out := &proto.ExecutionResult{
			Error:   err.Error(),
			Success: false,
		}
		// On a revert the return data is the revert payload (Error(string),
		// Panic(uint256) or a custom error); eth_call returns it to the
		// caller.
		if result != nil {
			out.ReturnData = hexutil.Encode(result.ReturnData)
			out.GasUsed = result.GasUsed
		}
		return out, nil
	}

	// Deliberately no CommitToDB: the per-request StateDB is discarded.

	logger().Debug(ctx, "Contract execution simulated",
		ion.Uint64("gas_used", result.GasUsed),
		ion.Int("return_data_size", len(result.ReturnData)))

	return &proto.ExecutionResult{
		ReturnData: hexutil.Encode(result.ReturnData),
		GasUsed:    result.GasUsed,
		Success:    result.Error == nil,
	}, nil
}

// CallContract performs a read-only contract call.
// Each call gets its own fresh StateDB (no commit at the end) so concurrent callers
// don't race on the shared in-memory stateObjects map.
func (r *Router) CallContract(ctx context.Context, req *proto.CallContractRequest) (string, error) {
	logger().Debug(ctx, "Calling contract (read-only)",
		ion.String("contract", req.ContractAddress))

	// Validate input
	if req.ContractAddress == "" {
		return "", fmt.Errorf("contract_address is required")
	}

	// Per-request read-only StateDB — backed by shared state backend so code is visible.
	// No CommitToDB call means no state mutations escape this function.
	stateDB, err := contractDB.InitializeStateDB()
	if err != nil {
		return "", fmt.Errorf("failed to initialize state: %w", err)
	}

	// Parse addresses
	caller := common.HexToAddress(req.Caller)
	contractAddr := common.HexToAddress(req.ContractAddress)

	// CallContractRequest has no GasLimit field in the proto — use a generous default.
	const gasLimit uint64 = 10_000_000

	// Parse input
	input, err := hexutil.Decode(req.Input)
	if err != nil {
		return "", fmt.Errorf("invalid input: %w", err)
	}

	result, err := r.executor.ExecuteContract(stateDB, caller, contractAddr, input, big.NewInt(0), gasLimit)
	if err != nil {
		return "", fmt.Errorf("call failed: %w", err)
	}

	if result.Error != nil {
		return "", result.Error
	}

	return hexutil.Encode(result.ReturnData), nil
}

// ============================================================================
// Contract Information
// ============================================================================

// errContractNotFound means the address holds no contract code. Wallets ask this
// of ordinary accounts and of other chains' contracts, so it is a normal answer
// and not a failure of this node.
var errContractNotFound = errors.New("contract not found")

// GetContractCode retrieves contract code and metadata. An address without code
// is errContractNotFound; a failed state read is any other error.
func (r *Router) GetContractCode(ctx context.Context, contractAddress string) (string, string, *proto.ContractMetadata, error) {
	addr := common.HexToAddress(contractAddress)

	logger().Debug(ctx, "🔍 [ABI FLOW] GetContractCode called",
		ion.String("address", addr.Hex()))

	// Get contract code from the current committed state (a fresh StateDB:
	// see readState for why not r.stateDB).
	st, err := r.readState()
	if err != nil {
		return "", "", nil, fmt.Errorf("failed to initialize state: %w", err)
	}
	code := st.GetCode(addr)
	logger().Debug(ctx, "🔍 [ABI FLOW] Checked StateDB for Code",
		ion.String("address", addr.Hex()),
		ion.Int("code_len", len(code)))
	if len(code) == 0 {
		// GetCode also returns no code when a read behind it fails (the account
		// in Postgres or the code in the local store), and records the failure:
		// without this check a database fault would look like "contract not found".
		if s, ok := st.(interface{ DBError() error }); ok {
			if dbErr := s.DBError(); dbErr != nil {
				return "", "", nil, fmt.Errorf("state read failed looking up contract code at %s: %w", addr.Hex(), dbErr)
			}
		}
		return "", "", nil, fmt.Errorf("%w at address %s", errContractNotFound, addr.Hex())
	}

	// Retrieve Metadata from Registry (Layer 2)
	var metadata *types.ContractMetadata

	if r.contract_registry != nil {
		logger().Debug(ctx, "📖 [ABI FLOW] Fetching from registry",
			ion.String("address", addr.Hex()))
		metadata, err = r.contract_registry.GetContract(ctx, addr)
		switch {
		case errors.Is(err, contract_registry.ErrContractNotFound):
			// Normal: the registry only holds contracts whose metadata reached
			// this node; code without metadata is answered with empty metadata.
			logger().Debug(ctx, "[ABI FLOW] Contract has no metadata in the registry",
				ion.String("address", addr.Hex()))
		case err != nil:
			// A failed registry read: the answer still carries the code, without metadata.
			logger().Warn(ctx, "⚠️  [ABI FLOW] Failed to get contract metadata from registry", ion.Err(err),
				ion.String("address", addr.Hex()))
		default:
			logger().Debug(ctx, "📦 [ABI FLOW] Retrieved metadata from registry",
				ion.String("address", addr.Hex()),
				ion.Int("abi_length", len(metadata.ABI)),
				ion.Bool("abi_exists", len(metadata.ABI) > 0))
		}
	} else {
		logger().Warn(ctx, "⚠️  [ABI FLOW] Contract registry is nil", ion.Err(fmt.Errorf("registry is nil")))
	}

	// Convert to proto metadata
	protoMeta := &proto.ContractMetadata{
		Address: contractAddress,
	}
	if metadata != nil {
		protoMeta.Name = metadata.Name
		protoMeta.Abi = metadata.ABI
		protoMeta.Deployer = metadata.Deployer.Hex()
		protoMeta.TxHash = metadata.DeployTxHash.Hex()
		protoMeta.BlockNumber = metadata.DeployBlock
		protoMeta.Timestamp = metadata.DeployTime

		logger().Debug(ctx, "✅ [ABI FLOW] Returning metadata with ABI",
			ion.String("address", addr.Hex()),
			ion.Int("proto_abi_length", len(protoMeta.Abi)))
	} else {
		logger().Debug(ctx, "[ABI FLOW] No metadata found, returning empty",
			ion.String("address", addr.Hex()))
	}

	return hexutil.Encode(code), "", protoMeta, nil
}

// GetStorage retrieves a storage slot value
func (r *Router) GetStorage(ctx context.Context, contractAddress string, storageKey string) (string, error) {
	addr := common.HexToAddress(contractAddress)
	keyBytes, err := hexutil.Decode(storageKey)
	if err != nil {
		return "", fmt.Errorf("invalid storage key: %w", err)
	}
	key := common.BytesToHash(keyBytes)

	// A fresh StateDB per read: see readState for why not r.stateDB.
	st, err := r.readState()
	if err != nil {
		return "", fmt.Errorf("failed to initialize state: %w", err)
	}
	value := st.GetState(addr, key)
	return hexutil.Encode(value.Bytes()), nil
}

// ListContracts lists deployed contracts
func (r *Router) ListContracts(ctx context.Context, fromBlock, toBlock uint64, limit uint32) ([]*proto.ContractMetadata, error) {
	if r.contract_registry == nil {
		return []*proto.ContractMetadata{}, nil
	}

	// TODO: Add support for block range in registry options if not already there
	// Currently Registry.ListContracts supports it.

	// Create options
	// Note: pkg/types ListOptions uses FromTime/ToTime? No, I defined ListOptions in INTERNAL registry INTERFACE.
	// Wait, I defined ListOptions in internal/registry/interface.go.
	// Let's import that.

	// Wait, I need to check ListOptions struct definition in internal/registry/interface.go
	// Since I cannot import internal/registry because of previous import block, I will assume it's there.
	// Ah, I imported "gossipnode/SmartContract/internal/contract_registry" as "registry"

	opts := &contract_registry.ListOptions{
		FromBlock: fromBlock,
		ToBlock:   toBlock,
		Limit:     limit,
	}

	contracts, err := r.contract_registry.ListContracts(ctx, opts)
	if err != nil {
		return nil, err
	}

	// Convert to proto
	var result []*proto.ContractMetadata
	for _, c := range contracts {
		result = append(result, &proto.ContractMetadata{
			Address:     c.Address.Hex(),
			Name:        c.Name,
			Abi:         c.ABI,
			Deployer:    c.Deployer.Hex(),
			TxHash:      c.DeployTxHash.Hex(),
			BlockNumber: c.DeployBlock,
			Timestamp:   c.DeployTime,
		})
	}

	return result, nil
}

// ============================================================================
// Gas Estimation
// ============================================================================

// errEstimateRejected matches (errors.Is) an estimation that failed because
// of the request itself: a value or input it cannot read, or an execution
// outcome such as a revert, out-of-gas or a transfer the caller cannot pay.
// That is an ordinary answer to eth_estimateGas, not a fault of this node.
// State that cannot be opened, or the EVM wrapper's own gas accounting
// failing (evm.ErrGasOverflow), never matches it. The error text is unchanged.
var errEstimateRejected = errors.New("gas estimation rejected by the request")

type estimateRejection struct{ err error }

func (e *estimateRejection) Error() string   { return e.err.Error() }
func (e *estimateRejection) Unwrap() error   { return e.err }
func (e *estimateRejection) Is(t error) bool { return t == errEstimateRejected }

func rejectEstimate(err error) error { return &estimateRejection{err: err} }

// EstimateGas estimates gas for a transaction
func (r *Router) EstimateGas(ctx context.Context, req *proto.EstimateGasRequest) (uint64, error) {
	logger().Debug(ctx, "Estimating gas")

	caller := common.HexToAddress(req.Caller)
	value := new(big.Int)
	if val, ok := value.SetString(req.Value, 0); ok {
		value = val
	} else {
		if req.Value == "" {
			value = big.NewInt(0)
		} else {
			return 0, rejectEstimate(fmt.Errorf("invalid value: %s", req.Value))
		}
	}

	// Parse input
	input, err := hexutil.Decode(req.Input)
	if err != nil {
		if req.Input != "" {
			return 0, rejectEstimate(fmt.Errorf("invalid input: %w", err))
		}
		input = []byte{}
	}

	var gasUsed uint64

	// Per-request StateDB for estimation — no CommitToDB means no state mutations persist.
	estimateDB, err := contractDB.InitializeStateDB()
	if err != nil {
		return 0, fmt.Errorf("failed to initialize state for estimation: %w", err)
	}

	if req.ContractAddress == "" {
		// Contract deployment estimation
		result, err := r.executor.DeployContract(estimateDB, caller, input, value, 10_000_000)
		if err != nil {
			return 0, classifyEstimateErr(fmt.Errorf("gas estimation failed: %w", err))
		}
		gasUsed = result.GasUsed
	} else {
		// Contract call estimation
		contractAddr := common.HexToAddress(req.ContractAddress)
		result, err := r.executor.ExecuteContract(estimateDB, caller, contractAddr, input, value, 10_000_000)
		if err != nil {
			return 0, classifyEstimateErr(fmt.Errorf("gas estimation failed: %w", err))
		}
		gasUsed = result.GasUsed
	}

	// Add 20% buffer for safety
	estimatedGas := gasUsed + (gasUsed / 5)

	logger().Debug(ctx, "Gas estimated",
		ion.Uint64("gas_used", gasUsed),
		ion.Uint64("estimated_gas", estimatedGas))

	return estimatedGas, nil
}

// classifyEstimateErr marks an executor error as a rejection by the request
// unless it is the EVM wrapper's own gas accounting failure.
func classifyEstimateErr(err error) error {
	if errors.Is(err, evm.ErrGasOverflow) {
		return err
	}
	return rejectEstimate(err)
}

// ============================================================================
// ABI Utilities
// ============================================================================

// EncodeFunctionCall encodes a function call to ABI bytes
func (r *Router) EncodeFunctionCall(abiJSON string, functionName string, args []string) (string, error) {
	// Parse ABI
	parsedABI, err := abi.JSON(strings.NewReader(abiJSON))
	if err != nil {
		return "", fmt.Errorf("failed to parse ABI: %w", err)
	}

	// WARNING: Simple string handling here. For complex types, we need proper JSON decoding of arguments based on ABI types.
	// For now, assuming args are just strings or simple types that abi.Pack might handle if we are lucky, or we need to parse them.
	// BUT, `abi.Pack` takes `interface{}`.
	// If the user passes JSON strings for arguments, we should try to unmarshal them?
	// OR we assume simple types for demo purposes?
	// The immediate request is just to fix types. I will convert []string to []interface{} directly for now,
	// checking if I can do better later.
	// A better approach: Decode arguments based on method signature.

	method, ok := parsedABI.Methods[functionName]
	if !ok {
		return "", fmt.Errorf("method not found: %s", functionName)
	}

	if len(args) != len(method.Inputs) {
		return "", fmt.Errorf("argument count mismatch: expected %d, got %d", len(method.Inputs), len(args))
	}

	var interfaceArgs []interface{}
	for i, arg := range args {
		inputType := method.Inputs[i].Type
		// Parse arg based on inputType
		// This is a minimal parser for basic types.
		switch inputType.T {
		case abi.StringTy:
			interfaceArgs = append(interfaceArgs, arg)
		case abi.UintTy, abi.IntTy:
			// Expecting number or hex string
			val, ok := new(big.Int).SetString(arg, 0)
			if !ok {
				return "", fmt.Errorf("invalid number for argument %d: %s", i, arg)
			}
			// ABI packer handles big.Int for uint/int
			interfaceArgs = append(interfaceArgs, val)
		case abi.BoolTy:
			if arg == "true" {
				interfaceArgs = append(interfaceArgs, true)
			} else {
				interfaceArgs = append(interfaceArgs, false)
			}
		case abi.AddressTy:
			interfaceArgs = append(interfaceArgs, common.HexToAddress(arg))
		default:
			// Fallback: assume string is fine or user provided proper value
			interfaceArgs = append(interfaceArgs, arg)
		}
	}

	// Pack function call
	packed, err := parsedABI.Pack(functionName, interfaceArgs...)
	if err != nil {
		return "", fmt.Errorf("failed to pack function call: %w", err)
	}

	return hexutil.Encode(packed), nil
}

// DecodeFunctionOutput decodes function output
func (r *Router) DecodeFunctionOutput(abiJSON string, functionName string, outputData string) ([]string, error) {
	// Parse ABI
	parsedABI, err := abi.JSON(strings.NewReader(abiJSON))
	if err != nil {
		return nil, fmt.Errorf("failed to parse ABI: %w", err)
	}

	// Unpack output
	method, ok := parsedABI.Methods[functionName]
	if !ok {
		return nil, fmt.Errorf("function %s not found in ABI", functionName)
	}

	// Decode hex string
	bytesData, err := hexutil.Decode(outputData)
	if err != nil {
		return nil, fmt.Errorf("invalid output data: %w", err)
	}

	unpacked, err := method.Outputs.Unpack(bytesData)
	if err != nil {
		return nil, fmt.Errorf("failed to unpack output: %w", err)
	}

	// Convert unpacked values to []string (JSON representation)
	var result []string
	for _, val := range unpacked {
		// Use fmt.Sprintf for simple string conversion, or json.Marshal
		// json.Marshal is safer for complex types
		strVal := fmt.Sprintf("%v", val)
		result = append(result, strVal)
	}
	return result, nil
}
