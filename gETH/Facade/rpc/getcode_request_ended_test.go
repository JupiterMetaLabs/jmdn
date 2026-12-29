package rpc

import (
	"context"
	"testing"
	"time"

	"gossipnode/SmartContract/pkg/client"
	"gossipnode/SmartContract/proto"
	"gossipnode/gETH/Facade/Service"
)

// slowCode answers a contract code read later than its caller waits.
type slowCode struct {
	proto.UnimplementedSmartContractServiceServer
}

func (slowCode) GetContractCode(context.Context, *proto.GetContractCodeRequest) (*proto.GetContractCodeResponse, error) {
	time.Sleep(100 * time.Millisecond)
	return &proto.GetContractCodeResponse{}, nil
}

// A caller whose own deadline passes during the code read is told so. An
// "internal error (ref …)" answer would mean publicErrorMessage took it for a
// failure of this node and logged it at ERROR.
func TestCodeReadCallerDeadlineIsNotInternalError(t *testing.T) {
	client.SetDefault(client.NewInProcess(slowCode{}))
	t.Cleanup(func() { client.SetDefault(nil) })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	const addr = "0x2222222222222222222222222222222222222222"
	resp, _ := NewHandlers(Service.NewService(7000700)).Handle(ctx, Request{
		ID: 1, Method: "eth_estimateGas",
		Params: []any{map[string]any{"from": addr, "to": addr, "data": "0xa905"}},
	})
	const want = "request ended before the contract code was read"
	if resp.Error == nil || resp.Error.Message != want {
		t.Fatalf("error = %+v, want message %q", resp.Error, want)
	}
}
