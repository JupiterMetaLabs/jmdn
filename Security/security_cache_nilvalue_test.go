package Security

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"gossipnode/DB_OPs"
	"gossipnode/config"
)

// A transaction with no Value is a zero-value transaction, as on the apply
// path: the balance check charges gas only and does not panic.
func TestCheckBalanceWithCache_NilValueIsZero(t *testing.T) {
	from := common.HexToAddress("0xa11ce")
	to := common.HexToAddress("0xb0b")
	c := NewSecurityCache()
	c.accounts[from.Hex()] = &DB_OPs.Account{Address: from, Balance: "21000"}
	c.accounts[to.Hex()] = &DB_OPs.Account{Address: to, Balance: "0"}

	tx := &config.Transaction{From: &from, To: &to, GasLimit: 21000, GasPrice: big.NewInt(1)}
	ok, err := c.CheckBalanceWithCache(tx, context.Background())
	if err != nil || !ok {
		t.Fatalf("nil value with exactly enough for gas: ok=%v err=%v", ok, err)
	}
}
