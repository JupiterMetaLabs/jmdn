package Service

import (
	"errors"
	"strings"

	smartcontractpb "gossipnode/SmartContract/proto"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/vm"
)

// RevertError is an EVM revert seen by eth_call or eth_estimateGas. It is
// answered the way go-ethereum answers it: JSON-RPC code 3, message
// "execution reverted: <reason>" when the revert data decodes as Error(string)
// or Panic(uint256), and the raw revert data as "data", so wallets, Forge and
// front ends can show the reason or decode a custom error.
type RevertError struct {
	Reason string
	Data   []byte
}

// NewRevertError builds a RevertError from the revert data.
func NewRevertError(data []byte) *RevertError {
	reason, err := abi.UnpackRevert(data)
	if err != nil {
		reason = ""
	}
	return &RevertError{Reason: reason, Data: common.CopyBytes(data)}
}

func (e *RevertError) Error() string {
	if e.Reason != "" {
		return vm.ErrExecutionReverted.Error() + ": " + e.Reason
	}
	return vm.ErrExecutionReverted.Error()
}

// ErrorCode is the JSON-RPC error code go-ethereum uses for a revert.
func (e *RevertError) ErrorCode() int { return 3 }

// ErrorData is the revert data, hex-encoded.
func (e *RevertError) ErrorData() interface{} { return hexutil.Encode(e.Data) }

// isRevertMessage reports whether an execution error string from the
// SmartContract service is an EVM revert (as opposed to out of gas, invalid
// opcode or an infrastructure failure).
func isRevertMessage(msg string) bool {
	return strings.Contains(msg, vm.ErrExecutionReverted.Error())
}

// callResult turns the SmartContract service's execution result into eth_call's
// answer: the return data, a *RevertError carrying the revert data, or the
// execution error.
func callResult(r *smartcontractpb.ExecutionResult) ([]byte, error) {
	if r == nil {
		return nil, errors.New("smart contract call returned no result")
	}
	if r.Error != "" {
		if isRevertMessage(r.Error) {
			return nil, NewRevertError(common.FromHex(r.ReturnData))
		}
		return nil, errors.New(r.Error)
	}
	return common.FromHex(r.ReturnData), nil
}
