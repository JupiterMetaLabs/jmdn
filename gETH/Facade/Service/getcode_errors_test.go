package Service

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gossipnode/SmartContract/pkg/client"
	"gossipnode/SmartContract/proto"
	"gossipnode/gETH/Facade/Service/Types"
)

// codeServer answers GetContractCode with a fixed gRPC status.
type codeServer struct {
	proto.UnimplementedSmartContractServiceServer
	code codes.Code
}

func (f codeServer) GetContractCode(context.Context, *proto.GetContractCodeRequest) (*proto.GetContractCodeResponse, error) {
	return nil, status.Error(f.code, "test failure")
}

// Only NotFound means "no code". Any other failed read must be an error from
// eth_getCode and eth_estimateGas, never "0x" or a plain-transfer estimate.
func TestGetCodeOnlyNotFoundIsNoCode(t *testing.T) {
	const addr = "0x2222222222222222222222222222222222222222"
	ctx := context.Background()
	for _, c := range []codes.Code{codes.NotFound, codes.Internal, codes.Unknown, codes.DeadlineExceeded} {
		s := &ServiceImpl{ChainIDValue: 7000700, scClient: client.NewInProcess(codeServer{code: c})}
		code, err := s.GetCode(ctx, addr, nil)
		if c == codes.NotFound {
			if err != nil || code != "0x" {
				t.Fatalf("NotFound: GetCode = %q, %v; want \"0x\", nil", code, err)
			}
			continue
		}
		if err == nil {
			t.Fatalf("%v: GetCode = %q, nil; want an error", c, code)
		}
		if est, err := s.EstimateGas(ctx, Types.CallMsg{From: addr, To: addr, Data: []byte{0xa9, 0x05}}); err == nil {
			t.Fatalf("%v: EstimateGas = %d, nil; want an error", c, est)
		}
	}
}
