package router

import (
	"context"
	"strings"
	"testing"

	"gossipnode/SmartContract/proto"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// DeployContract is retired: it answers Unimplemented and names the
// replacement, through the router and through the gRPC service wrapper.
func TestDeployContractIsRetired(t *testing.T) {
	req := &proto.DeployContractRequest{
		Caller:   "0x1111111111111111111111111111111111111111",
		Bytecode: "0x6000",
		GasLimit: 100000,
	}

	r := &Router{}
	res, err := r.DeployContract(context.Background(), req)
	if res != nil {
		t.Fatalf("router returned a result: %+v", res)
	}
	assertRetired(t, err)

	s := &Server{router: r}
	resp, err := s.DeployContract(context.Background(), req)
	if resp != nil {
		t.Fatalf("server returned a response: %+v", resp)
	}
	assertRetired(t, err)
}

func assertRetired(t *testing.T, err error) {
	t.Helper()
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.Unimplemented {
		t.Fatalf("want codes.Unimplemented, got %v", err)
	}
	if !strings.Contains(st.Message(), "eth_sendRawTransaction") {
		t.Fatalf("error does not name the replacement: %q", st.Message())
	}
}
