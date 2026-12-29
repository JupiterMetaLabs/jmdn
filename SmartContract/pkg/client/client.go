package client

import (
	"context"
	"fmt"
	"math/big"

	"gossipnode/SmartContract/proto"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
)

// Client is a high-level wrapper for the SmartContract service
type Client struct {
	conn   *grpc.ClientConn
	remote proto.SmartContractServiceClient
}

// NewClient creates a new SmartContract client connection
func NewClient(address string) (*Client, error) {
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("failed to connect to smart contract server: %w", err)
	}

	return &Client{
		conn:   conn,
		remote: proto.NewSmartContractServiceClient(conn),
	}, nil
}

// Close closes the underlying connection. An in-process client has none.
func (c *Client) Close() error {
	if c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// CheckConnectivity verifies connection to the server
//
// The connection is created lazily, so this starts connecting and waits until
// it is ready, fails, or ctx ends.
func (c *Client) CheckConnectivity(ctx context.Context) error {
	if c.conn == nil {
		return nil // in-process: always reachable
	}
	c.conn.Connect()
	for {
		state := c.conn.GetState()
		switch state {
		case connectivity.Ready:
			return nil
		case connectivity.TransientFailure, connectivity.Shutdown:
			return fmt.Errorf("connection not ready: %s", state)
		}
		if !c.conn.WaitForStateChange(ctx, state) {
			return fmt.Errorf("connection not ready: %s: %w", state, ctx.Err())
		}
	}
}

// CompileContract compiles Solidity source code
func (c *Client) CompileContract(ctx context.Context, req *proto.CompileRequest) (*proto.CompileResponse, error) {
	return c.remote.CompileContract(ctx, req)
}

// There is no DeployContract method: the service's DeployContract RPC is
// retired. Deploy by sending a signed contract-creation transaction with
// eth_sendRawTransaction on the JSON-RPC facade.

// ExecuteOptions handles optional parameters for execution
type ExecuteOptions struct {
	GasLimit uint64
	Value    []byte
}

// ExecuteContract executes a state-changing function
func (c *Client) ExecuteContract(ctx context.Context, caller []byte, contractAddr []byte, input []byte, opts *ExecuteOptions) (*proto.ExecuteContractResponse, error) {
	req := &proto.ExecuteContractRequest{
		Caller:          hexutil.Encode(caller),
		ContractAddress: hexutil.Encode(contractAddr),
		Input:           hexutil.Encode(input),
		GasLimit:        100000, // Default
	}

	if opts != nil {
		if opts.GasLimit > 0 {
			req.GasLimit = opts.GasLimit
		}
		if len(opts.Value) > 0 {
			req.Value = hexutil.Encode(opts.Value)
		}
	}

	return c.remote.ExecuteContract(ctx, req)
}

// CallContract calls a read-only function
func (c *Client) CallContract(ctx context.Context, caller []byte, contractAddr []byte, input []byte) (*proto.CallContractResponse, error) {
	return c.remote.CallContract(ctx, &proto.CallContractRequest{
		Caller:          hexutil.Encode(caller),
		ContractAddress: hexutil.Encode(contractAddr),
		Input:           hexutil.Encode(input),
	})
}

// EstimateGas runs the tx through the EVM against the shared (repo-backed) state
// WITHOUT committing (same read-only path CallContract uses) and returns the
// executor's estimate = EXECUTION gas + the router's 20% buffer. The 21000
// intrinsic base is NOT included; the caller adds it. An empty contractAddr means
// contract creation. value is the native amount the tx would carry (nil = 0);
// it MUST be forwarded so payable functions estimate correctly — the old
// hard-coded "0x0" made every `require(msg.value > 0)` revert in estimation.
func (c *Client) EstimateGas(ctx context.Context, caller []byte, contractAddr []byte, input []byte, value *big.Int) (*proto.EstimateGasResponse, error) {
	ca := ""
	if len(contractAddr) > 0 {
		ca = hexutil.Encode(contractAddr)
	}
	v := "0x0"
	if value != nil && value.Sign() > 0 {
		v = hexutil.EncodeBig(value)
	}
	return c.remote.EstimateGas(ctx, &proto.EstimateGasRequest{
		Caller:          hexutil.Encode(caller),
		ContractAddress: ca,
		Input:           hexutil.Encode(input),
		Value:           v,
	})
}

// GetContractCode retrieves the bytecode of a contract
func (c *Client) GetContractCode(ctx context.Context, contractAddr []byte) (*proto.GetContractCodeResponse, error) {
	return c.remote.GetContractCode(ctx, &proto.GetContractCodeRequest{
		ContractAddress: hexutil.Encode(contractAddr),
	})
}

// GetStorage reads a storage slot
func (c *Client) GetStorage(ctx context.Context, contractAddr []byte, key []byte) (*proto.GetStorageResponse, error) {
	req := &proto.GetStorageRequest{
		ContractAddress: hexutil.Encode(contractAddr),
		// Proto field is named 'storage_key', not 'Key'
		StorageKey: hexutil.Encode(key),
	}
	return c.remote.GetStorage(ctx, req)
}

// ListContracts retrieves deployed contracts
func (c *Client) ListContracts(ctx context.Context, limit uint32) (*proto.ListContractsResponse, error) {
	return c.remote.ListContracts(ctx, &proto.ListContractsRequest{
		Limit: limit,
	})
}
