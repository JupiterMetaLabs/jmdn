package Block

import (
	"math/big"
	"testing"

	"gossipnode/config"

	"github.com/ethereum/go-ethereum/common"
)

// A zero-value transfer with no data and a transfer to the sender's own address
// are accepted, as on Ethereum (a 0-value self-transfer is how wallets cancel a
// pending transaction). Only a missing value is refused.
func TestCheckTransferBasics(t *testing.T) {
	a := common.HexToAddress("0x1111111111111111111111111111111111111111")
	b := common.HexToAddress("0x2222222222222222222222222222222222222222")
	self := a
	for name, tx := range map[string]*config.Transaction{
		"zero value, no data":  {From: &a, To: &b, Value: big.NewInt(0)},
		"self-transfer":        {From: &a, To: &self, Value: big.NewInt(5)},
		"zero-value self-send": {From: &a, To: &self, Value: new(big.Int)},
	} {
		if err := checkTransferBasics(tx); err != nil {
			t.Fatalf("%s must be accepted: %v", name, err)
		}
	}
	if err := checkTransferBasics(&config.Transaction{From: &a, To: &b}); err == nil {
		t.Fatal("a missing value must be refused")
	}
}
