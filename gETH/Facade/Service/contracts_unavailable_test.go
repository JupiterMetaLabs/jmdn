package Service

import (
	"context"
	"errors"
	"testing"

	"gossipnode/SmartContract/pkg/client"
	"gossipnode/gETH/Facade/Service/Types"
)

// With no contract client registered (start-up not finished, the contract
// service failed to start, or after shutdown), every contract method returns
// an error. None may answer as if the read succeeded: a zero storage slot,
// "0x" code or a plain-transfer gas estimate would be wrong answers.
func TestContractMethodsFailWithoutClient(t *testing.T) {
	client.SetDefault(nil)
	s := &ServiceImpl{ChainIDValue: 7000700}
	ctx := context.Background()
	const addr = "0x1111111111111111111111111111111111111111"

	if v, err := s.GetStorageAt(ctx, addr, "0x0", "latest"); !errors.Is(err, errContractsUnavailable) || v != "" {
		t.Fatalf("GetStorageAt = %q, %v; want \"\", errContractsUnavailable", v, err)
	}
	if _, err := s.Call(ctx, Types.CallMsg{From: addr, To: addr, Data: []byte{1}}, nil); !errors.Is(err, errContractsUnavailable) {
		t.Fatalf("Call err = %v; want errContractsUnavailable", err)
	}
	if _, err := s.GetCode(ctx, addr, nil); !errors.Is(err, errContractsUnavailable) {
		t.Fatalf("GetCode err = %v; want errContractsUnavailable", err)
	}
	if _, err := s.EstimateGas(ctx, Types.CallMsg{From: addr, To: addr, Data: []byte{1}}); !errors.Is(err, errContractsUnavailable) {
		t.Fatalf("EstimateGas err = %v; want errContractsUnavailable", err)
	}
	if _, err := s.CompileSolidity(ctx, "contract C {}", false, 0); !errors.Is(err, errContractsUnavailable) {
		t.Fatalf("CompileSolidity err = %v; want errContractsUnavailable", err)
	}
}
