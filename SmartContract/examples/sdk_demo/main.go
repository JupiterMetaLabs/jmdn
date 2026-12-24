package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"gossipnode/SmartContract/pkg/client"
	"gossipnode/SmartContract/proto"

	"github.com/ethereum/go-ethereum/common"
)

const (
	// serverAddr is the standalone SmartContract/cmd binary; a jmdn node runs
	// the service in-process and opens no port for it.
	serverAddr       = "localhost:15056"
	helloWorldSource = `
// SPDX-License-Identifier: MIT
pragma solidity ^0.8.0;

contract Empty {}
`
)

func main() {
	fmt.Println("🚀 Starting SDK Demo - Testing Empty Contract...")

	// 1. Create Client
	c, err := client.NewClient(serverAddr)
	if err != nil {
		log.Fatalf("Failed to create client: %v", err)
	}
	defer c.Close()

	// 2. Check Connectivity
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	fmt.Print("Connecting...")
	time.Sleep(1 * time.Second)
	if err := c.CheckConnectivity(ctx); err != nil {
		fmt.Printf(" (Not ready yet: %v) ", err)
	}
	fmt.Println(" Connected!")

	// 3. Compile
	fmt.Println("\n[1] Compiling Empty Contract...")
	var bytecode []byte
	compileResp, err := c.CompileContract(context.Background(), &proto.CompileRequest{
		SourceCode: helloWorldSource,
	})
	if err != nil {
		log.Fatalf("❌ Compilation failed (gRPC error): %v", err)
	}
	if compileResp == nil || compileResp.Error != "" {
		errMsg := "unknown error"
		if compileResp != nil {
			errMsg = compileResp.Error
		}
		log.Fatalf("❌ Compilation failed (Server Error: %s)", errMsg)
	}
	bytecode = common.FromHex(compileResp.Contract.Bytecode)
	fmt.Printf("✅ Compiled! Bytecode size: %d bytes\n", len(bytecode))

	// 4. Deploy: not through this service. Its DeployContract RPC is retired;
	// send the bytecode as a signed contract-creation transaction with
	// eth_sendRawTransaction on the JSON-RPC facade (see
	// docs/quickstart-foundry.md), e.g.
	//   cast send --create <bytecode> --rpc-url http://localhost:8545 --private-key <key>
	fmt.Println("\n[2] Deploy: send the bytecode as a signed contract-creation transaction")           //nolint:forbidigo // CLI output: example program printing to the terminal.
	fmt.Println("    with eth_sendRawTransaction on the JSON-RPC facade (DeployContract is retired).") //nolint:forbidigo // CLI output: example program printing to the terminal.
	fmt.Println("\n🎉 SDK Demo Complete!")
}
