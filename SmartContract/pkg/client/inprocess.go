package client

import (
	"context"
	"sync/atomic"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	gproto "google.golang.org/protobuf/proto"

	"gossipnode/SmartContract/proto"
)

// NewInProcess returns a Client that calls srv directly, in this process,
// with no network listener. Each request and response is copied through its
// protobuf encoding and errors are turned into gRPC status errors, as they
// were over the loopback gRPC connection the node used before, so callers see
// the same values and error codes.
func NewInProcess(srv proto.SmartContractServiceServer) *Client {
	return &Client{remote: inProcess{srv: srv}}
}

var defaultClient atomic.Pointer[Client]

// SetDefault registers the node's in-process contract client. The node calls
// it once, after the contract service is initialised; nil clears it.
func SetDefault(c *Client) { defaultClient.Store(c) }

// Default returns the client registered with SetDefault, or nil while the
// contract service is not initialised.
func Default() *Client { return defaultClient.Load() }

// inProcess implements proto.SmartContractServiceClient over a server value.
type inProcess struct {
	srv proto.SmartContractServiceServer
}

// call runs one RPC the way the gRPC transport did: a request whose ctx has
// already ended is not run, the request and response are deep copies made
// through their wire encoding, and a non-status error becomes a status error
// (context errors map to Canceled / DeadlineExceeded, anything else to Unknown).
func call[Req, Resp gproto.Message](ctx context.Context, in Req, newReq func() Req, newResp func() Resp, fn func(context.Context, Req) (Resp, error)) (Resp, error) {
	var zero Resp
	if err := ctx.Err(); err != nil {
		return zero, status.FromContextError(err).Err()
	}
	req := newReq()
	if err := copyMessage(in, req); err != nil {
		return zero, status.Errorf(codes.Internal, "in-process request encoding: %v", err)
	}
	// Run the handler so the caller is released at its deadline, as the gRPC
	// client was: handlers do not all honour ctx (the EVM executor and solc
	// run to completion), so a plain call could outlive the caller's
	// deadline. A late handler finishes in the background and its result is
	// dropped; the buffer lets it send without a receiver.
	type result struct {
		out Resp
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := fn(ctx, req)
		done <- result{out, err}
	}()
	var out Resp
	var err error
	select {
	case r := <-done:
		out, err = r.out, r.err
	case <-ctx.Done():
		return zero, status.FromContextError(ctx.Err()).Err()
	}
	if err != nil {
		if _, ok := status.FromError(err); ok {
			return zero, err
		}
		return zero, status.FromContextError(err).Err()
	}
	resp := newResp()
	if err := copyMessage(out, resp); err != nil {
		return zero, status.Errorf(codes.Internal, "in-process response encoding: %v", err)
	}
	return resp, nil
}

// copyMessage copies src into dst through the protobuf wire encoding, so dst
// shares no memory with src and holds exactly what a gRPC peer would receive.
func copyMessage(src, dst gproto.Message) error {
	b, err := gproto.Marshal(src)
	if err != nil {
		return err
	}
	return gproto.Unmarshal(b, dst)
}

func (p inProcess) CompileContract(ctx context.Context, in *proto.CompileRequest, _ ...grpc.CallOption) (*proto.CompileResponse, error) {
	return call(ctx, in, func() *proto.CompileRequest { return &proto.CompileRequest{} },
		func() *proto.CompileResponse { return &proto.CompileResponse{} }, p.srv.CompileContract)
}

func (p inProcess) DeployContract(ctx context.Context, in *proto.DeployContractRequest, _ ...grpc.CallOption) (*proto.DeployContractResponse, error) {
	return call(ctx, in, func() *proto.DeployContractRequest { return &proto.DeployContractRequest{} },
		func() *proto.DeployContractResponse { return &proto.DeployContractResponse{} }, p.srv.DeployContract)
}

func (p inProcess) ExecuteContract(ctx context.Context, in *proto.ExecuteContractRequest, _ ...grpc.CallOption) (*proto.ExecuteContractResponse, error) {
	return call(ctx, in, func() *proto.ExecuteContractRequest { return &proto.ExecuteContractRequest{} },
		func() *proto.ExecuteContractResponse { return &proto.ExecuteContractResponse{} }, p.srv.ExecuteContract)
}

func (p inProcess) CallContract(ctx context.Context, in *proto.CallContractRequest, _ ...grpc.CallOption) (*proto.CallContractResponse, error) {
	return call(ctx, in, func() *proto.CallContractRequest { return &proto.CallContractRequest{} },
		func() *proto.CallContractResponse { return &proto.CallContractResponse{} }, p.srv.CallContract)
}

func (p inProcess) GetContractCode(ctx context.Context, in *proto.GetContractCodeRequest, _ ...grpc.CallOption) (*proto.GetContractCodeResponse, error) {
	return call(ctx, in, func() *proto.GetContractCodeRequest { return &proto.GetContractCodeRequest{} },
		func() *proto.GetContractCodeResponse { return &proto.GetContractCodeResponse{} }, p.srv.GetContractCode)
}

func (p inProcess) GetStorage(ctx context.Context, in *proto.GetStorageRequest, _ ...grpc.CallOption) (*proto.GetStorageResponse, error) {
	return call(ctx, in, func() *proto.GetStorageRequest { return &proto.GetStorageRequest{} },
		func() *proto.GetStorageResponse { return &proto.GetStorageResponse{} }, p.srv.GetStorage)
}

func (p inProcess) ListContracts(ctx context.Context, in *proto.ListContractsRequest, _ ...grpc.CallOption) (*proto.ListContractsResponse, error) {
	return call(ctx, in, func() *proto.ListContractsRequest { return &proto.ListContractsRequest{} },
		func() *proto.ListContractsResponse { return &proto.ListContractsResponse{} }, p.srv.ListContracts)
}

func (p inProcess) EstimateGas(ctx context.Context, in *proto.EstimateGasRequest, _ ...grpc.CallOption) (*proto.EstimateGasResponse, error) {
	return call(ctx, in, func() *proto.EstimateGasRequest { return &proto.EstimateGasRequest{} },
		func() *proto.EstimateGasResponse { return &proto.EstimateGasResponse{} }, p.srv.EstimateGas)
}

func (p inProcess) EncodeFunctionCall(ctx context.Context, in *proto.EncodeFunctionCallRequest, _ ...grpc.CallOption) (*proto.EncodeFunctionCallResponse, error) {
	return call(ctx, in, func() *proto.EncodeFunctionCallRequest { return &proto.EncodeFunctionCallRequest{} },
		func() *proto.EncodeFunctionCallResponse { return &proto.EncodeFunctionCallResponse{} }, p.srv.EncodeFunctionCall)
}

func (p inProcess) DecodeFunctionOutput(ctx context.Context, in *proto.DecodeFunctionOutputRequest, _ ...grpc.CallOption) (*proto.DecodeFunctionOutputResponse, error) {
	return call(ctx, in, func() *proto.DecodeFunctionOutputRequest { return &proto.DecodeFunctionOutputRequest{} },
		func() *proto.DecodeFunctionOutputResponse { return &proto.DecodeFunctionOutputResponse{} }, p.srv.DecodeFunctionOutput)
}

var _ proto.SmartContractServiceClient = inProcess{}
