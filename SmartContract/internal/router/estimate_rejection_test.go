package router

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"gossipnode/SmartContract/internal/evm"
	"gossipnode/SmartContract/proto"

	"github.com/ethereum/go-ethereum/core/vm"
)

// A revert or out-of-gas during estimation is the request's outcome; the EVM
// wrapper's own gas accounting failure is a fault. Texts are unchanged.
func TestClassifyEstimateErr(t *testing.T) {
	for _, cause := range []error{vm.ErrExecutionReverted, vm.ErrOutOfGas, vm.ErrInsufficientBalance} {
		err := classifyEstimateErr(fmt.Errorf("gas estimation failed: %w", cause))
		if !errors.Is(err, errEstimateRejected) || !errors.Is(err, cause) {
			t.Fatalf("%v: want a rejection wrapping the cause, got %v", cause, err)
		}
		if err.Error() != "gas estimation failed: "+cause.Error() {
			t.Fatalf("text changed: %q", err.Error())
		}
	}
	overflow := fmt.Errorf("gas estimation failed: %w", fmt.Errorf("%w: leftOverGas=2 exceeds gasLimit=1", evm.ErrGasOverflow))
	if err := classifyEstimateErr(overflow); errors.Is(err, errEstimateRejected) {
		t.Fatalf("gas accounting failure classified as the request's: %v", err)
	}
	if overflow.Error() != "gas estimation failed: gas uint64 overflow: leftOverGas=2 exceeds gasLimit=1" {
		t.Fatalf("overflow text changed: %q", overflow.Error())
	}
}

// Unreadable request fields are rejections, before any state is opened.
func TestEstimateGas_UnreadableRequestIsRejection(t *testing.T) {
	r := &Router{}
	_, err := r.EstimateGas(context.Background(), &proto.EstimateGasRequest{Value: "zz"})
	if !errors.Is(err, errEstimateRejected) || err.Error() != "invalid value: zz" {
		t.Fatalf("invalid value: %v", err)
	}
	_, err = r.EstimateGas(context.Background(), &proto.EstimateGasRequest{Input: "0xzz"})
	if !errors.Is(err, errEstimateRejected) {
		t.Fatalf("invalid input: %v", err)
	}
}
