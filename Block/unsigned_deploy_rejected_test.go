package Block

import (
	"context"
	"math/big"
	"strings"
	"testing"

	"gossipnode/config"

	"github.com/ethereum/go-ethereum/common"
)

// An unsigned contract creation (To == nil, no signature) is refused even from a
// loopback caller: the former same-host signature bypass is removed.
func TestUnsignedContractCreationFromLoopbackIsRejected(t *testing.T) {
	from := common.HexToAddress("0x1111111111111111111111111111111111111111")
	tx := &config.Transaction{
		From:     &from,
		To:       nil,
		Value:    big.NewInt(0),
		Data:     common.FromHex("0x6000"),
		GasLimit: 100000,
		Hash:     common.HexToHash("0x01"),
	}
	for _, origin := range []TxOrigin{OriginHTTP("127.0.0.1:41234"), OriginGRPC("[::1]:41234")} {
		if !origin.Trusted() {
			t.Fatalf("test setup: %s origin should be loopback", origin.Transport)
		}
		_, err := SubmitRawTransaction(context.Background(), tx, origin)
		if err == nil {
			t.Fatalf("unsigned contract creation from loopback %s must be rejected", origin.Transport)
		}
		if strings.Contains(err.Error(), "hash is required") {
			t.Fatalf("rejected for the wrong reason: %v", err)
		}
	}
}
