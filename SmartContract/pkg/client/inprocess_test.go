package client

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	gproto "google.golang.org/protobuf/proto"

	"gossipnode/SmartContract/proto"
)

// fakeServer answers ExecuteContract and GetStorage from fixed behaviour so the
// in-process client can be compared with a real gRPC transport.
type fakeServer struct {
	proto.UnimplementedSmartContractServiceServer
	calls   int
	lastReq *proto.ExecuteContractRequest
}

func (f *fakeServer) ExecuteContract(ctx context.Context, req *proto.ExecuteContractRequest) (*proto.ExecuteContractResponse, error) {
	f.calls++
	f.lastReq = req
	switch req.GetInput() {
	case "0xstatus":
		return nil, status.Error(codes.InvalidArgument, "bad input")
	case "0xplain":
		return nil, errors.New("plain failure")
	case "0xwait":
		<-ctx.Done()
		return nil, ctx.Err()
	case "0xslow":
		time.Sleep(500 * time.Millisecond) // ignores ctx, like the EVM executor
	}
	req.Input = "mutated-by-server" // must not leak back to the caller
	return &proto.ExecuteContractResponse{Result: &proto.ExecutionResult{Success: true, ReturnData: "0x", GasUsed: 21000}}, nil
}

func (f *fakeServer) GetStorage(_ context.Context, req *proto.GetStorageRequest) (*proto.GetStorageResponse, error) {
	f.calls++
	return &proto.GetStorageResponse{Value: "0x01" + req.GetStorageKey()}, nil
}

// grpcClient serves srv over an in-memory gRPC connection, the transport the
// node used before.
func grpcClient(t *testing.T, srv proto.SmartContractServiceServer) proto.SmartContractServiceClient {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	s := grpc.NewServer()
	proto.RegisterSmartContractServiceServer(s, srv)
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return proto.NewSmartContractServiceClient(conn)
}

func TestInProcessMatchesGRPC(t *testing.T) {
	cases := []string{"0xok", "0xstatus", "0xplain"}
	for _, input := range cases {
		over := grpcClient(t, &fakeServer{})
		in := inProcess{srv: &fakeServer{}}
		req := &proto.ExecuteContractRequest{Caller: "0x01", ContractAddress: "0x02", Input: input}

		gotG, errG := over.ExecuteContract(context.Background(), gproto.Clone(req).(*proto.ExecuteContractRequest))
		gotI, errI := in.ExecuteContract(context.Background(), gproto.Clone(req).(*proto.ExecuteContractRequest))

		if status.Code(errG) != status.Code(errI) || status.Convert(errG).Message() != status.Convert(errI).Message() {
			t.Fatalf("%s: error grpc=%v in-process=%v", input, errG, errI)
		}
		if !gproto.Equal(gotG, gotI) {
			t.Fatalf("%s: response grpc=%v in-process=%v", input, gotG, gotI)
		}
	}
}

func TestInProcessCopiesRequestAndResponse(t *testing.T) {
	f := &fakeServer{}
	in := inProcess{srv: f}
	req := &proto.ExecuteContractRequest{Input: "0xok"}
	if _, err := in.ExecuteContract(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if req.Input != "0xok" {
		t.Fatalf("caller's request was changed by the server: %q", req.Input)
	}
	if f.lastReq == req {
		t.Fatal("server received the caller's request object, not a copy")
	}

	resp, err := in.GetStorage(context.Background(), &proto.GetStorageRequest{StorageKey: "aa"})
	if err != nil || resp.GetValue() != "0x01aa" {
		t.Fatalf("GetStorage = %v, %v", resp, err)
	}
}

func TestInProcessContextErrors(t *testing.T) {
	f := &fakeServer{}
	in := inProcess{srv: f}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := in.ExecuteContract(ctx, &proto.ExecuteContractRequest{Input: "0xok"}); status.Code(err) != codes.Canceled {
		t.Fatalf("cancelled ctx: code %v, want Canceled", status.Code(err))
	}
	if f.calls != 0 {
		t.Fatal("a request with an ended ctx reached the server")
	}

	dctx, dcancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer dcancel()
	if _, err := in.ExecuteContract(dctx, &proto.ExecuteContractRequest{Input: "0xwait"}); status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("deadline: code %v, want DeadlineExceeded", status.Code(err))
	}
}

func TestDefaultClient(t *testing.T) {
	t.Cleanup(func() { SetDefault(nil) })
	if Default() != nil {
		t.Fatal("Default set before SetDefault")
	}
	c := NewInProcess(&fakeServer{})
	SetDefault(c)
	if Default() != c {
		t.Fatal("Default did not return the registered client")
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close on an in-process client: %v", err)
	}
	if err := c.CheckConnectivity(context.Background()); err != nil {
		t.Fatalf("CheckConnectivity on an in-process client: %v", err)
	}
}

// A handler that ignores ctx must not hold the caller past its deadline: the
// gRPC client returned DeadlineExceeded at the deadline, and so must the
// in-process client.
func TestInProcessDeadlineWithSlowHandler(t *testing.T) {
	for name, c := range map[string]proto.SmartContractServiceClient{
		"grpc":       grpcClient(t, &fakeServer{}),
		"in-process": inProcess{srv: &fakeServer{}},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		start := time.Now()
		_, err := c.ExecuteContract(ctx, &proto.ExecuteContractRequest{Input: "0xslow"})
		elapsed := time.Since(start)
		cancel()
		if status.Code(err) != codes.DeadlineExceeded {
			t.Fatalf("%s: code %v, want DeadlineExceeded", name, status.Code(err))
		}
		if elapsed > 200*time.Millisecond {
			t.Fatalf("%s: returned after %v, want about 50ms", name, elapsed)
		}
	}
}
