package client_test

import (
	"context"
	"testing"
	"time"

	"gossipnode/SmartContract/pkg/client"
	"gossipnode/SmartContract/proto"

	"github.com/stretchr/testify/require"
)

const (
	// serverAddr is the standalone SmartContract/cmd binary; a jmdn node opens
	// no port for this service, so the integration test skips without it.
	serverAddr = "localhost:15056"
	sourceCode = `
// SPDX-License-Identifier: MIT
pragma solidity ^0.8.0;

contract SimpleStorage {
    uint256 public storedData;
    address public owner;

    constructor() {
        owner = msg.sender;
        storedData = 100;
    }

    function set(uint256 x) public {
        storedData = x;
    }

    function get() public view returns (uint256) {
        return storedData;
    }
}
`
)

func TestClientIntegration(t *testing.T) {
	// Skip if server is not running (e.g., in CI without setup)
	// It expects the SmartContract service on its default port (ports.smart).
	ctx := context.Background()

	// 1. Connect
	c, err := client.NewClient(serverAddr)
	require.NoError(t, err, "Failed to create client")
	defer c.Close()

	// Wait for connection to be ready (retry for 5s)
	for i := 0; i < 10; i++ {
		err = c.CheckConnectivity(ctx)
		if err == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}

	if err != nil {
		t.Skipf("Skipping integration test: server not reachable at %s: %v", serverAddr, err)
	}

	// 2. Compile
	compileResp, err := c.CompileContract(ctx, &proto.CompileRequest{
		SourceCode: sourceCode,
	})
	require.NoError(t, err, "Compilation failed")
	require.NotEmpty(t, compileResp.Contract.Bytecode, "Bytecode should not be empty")
	t.Logf("Compiled contract: %s (len: %d)", compileResp.Contract.Name, len(compileResp.Contract.Bytecode))

	// Deployment is not part of this service any more (DeployContract is
	// retired): contracts are deployed as signed transactions through the
	// JSON-RPC facade.

	// Test ListContracts
	listResp, err := c.ListContracts(ctx, 10)
	require.NoError(t, err, "ListContracts failed")
	t.Logf("Found %d contracts", len(listResp.Contracts))
}
