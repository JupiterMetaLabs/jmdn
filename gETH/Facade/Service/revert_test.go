package Service

import (
	"errors"
	"math/big"
	"testing"

	smartcontractpb "gossipnode/SmartContract/proto"
	"gossipnode/config"
	"gossipnode/gETH/Facade/Service/Types"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

var errorNoPayload = common.FromHex("08c379a0" +
	"0000000000000000000000000000000000000000000000000000000000000020" +
	"0000000000000000000000000000000000000000000000000000000000000002" +
	"6e6f000000000000000000000000000000000000000000000000000000000000")

func TestCallResult(t *testing.T) {
	out, err := callResult(&smartcontractpb.ExecutionResult{ReturnData: "0x2a", Success: true})
	if err != nil || len(out) != 1 || out[0] != 0x2a {
		t.Fatalf("success: %x %v", out, err)
	}

	_, err = callResult(&smartcontractpb.ExecutionResult{Error: "execution reverted", ReturnData: hexutil.Encode(errorNoPayload)})
	var rerr *RevertError
	if !errors.As(err, &rerr) {
		t.Fatalf("a revert must be a RevertError, got %v", err)
	}
	if rerr.Error() != "execution reverted: no" || rerr.ErrorCode() != 3 || rerr.ErrorData() != hexutil.Encode(errorNoPayload) {
		t.Fatalf("revert: %q code %d data %v", rerr.Error(), rerr.ErrorCode(), rerr.ErrorData())
	}

	// A custom error: no reason, the data is still returned.
	_, err = callResult(&smartcontractpb.ExecutionResult{Error: "execution reverted", ReturnData: "0xdeadbeef"})
	if !errors.As(err, &rerr) || rerr.Error() != "execution reverted" || rerr.ErrorData() != "0xdeadbeef" {
		t.Fatalf("custom error: %v", err)
	}

	_, err = callResult(&smartcontractpb.ExecutionResult{Error: "out of gas"})
	if err == nil || errors.As(err, &rerr) {
		t.Fatalf("out of gas is not a revert: %v", err)
	}
}

func TestCallOptionsCarryValueAndGas(t *testing.T) {
	opts := callOptions(Types.CallMsg{Value: big.NewInt(1000)}, callGasLimit(big.NewInt(50_000)))
	if new(big.Int).SetBytes(opts.Value).Int64() != 1000 || opts.GasLimit != 50_000 {
		t.Fatalf("value and gas must be forwarded: %+v", opts)
	}
	if opts := callOptions(Types.CallMsg{}, callGasLimit(nil)); opts.Value != nil || opts.GasLimit != callGasDefault {
		t.Fatalf("defaults: %+v", opts)
	}
	if g := callGasLimit(new(big.Int).SetUint64(config.MaxTxGasLimit + 1)); g != config.MaxTxGasLimit {
		t.Fatalf("gas is capped, got %d", g)
	}
}
