package Security

import (
	"context"
	"math/big"
	"strings"
	"testing"

	"gossipnode/config"

	"github.com/ethereum/go-ethereum/common"
)

// CheckSignature refuses an unsigned contract creation (To == nil, no V/R/S).
// Together with Block's TestUnsignedContractCreationGoesThroughAllChecks this
// shows such a transaction can no longer be admitted by SubmitRawTransaction.
func TestCheckSignatureRefusesUnsignedContractCreation(t *testing.T) {
	from := common.HexToAddress("0x1111111111111111111111111111111111111111")
	tx := &config.Transaction{
		From:     &from,
		To:       nil,
		Value:    big.NewInt(0),
		Data:     common.FromHex("0x6000"),
		GasLimit: 100000,
		Hash:     common.HexToHash("0x01"),
	}
	ok, err := CheckSignature(tx, context.Background())
	if ok || err == nil {
		t.Fatalf("unsigned contract creation must be refused, got ok=%v err=%v", ok, err)
	}
	if !strings.Contains(err.Error(), "missing required signature fields") {
		t.Fatalf("refused for the wrong reason: %v", err)
	}
}
