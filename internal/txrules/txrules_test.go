package txrules

import (
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"gossipnode/config"
	"gossipnode/config/settings"
)

func TestMain(m *testing.M) {
	if _, err := settings.Load(); err != nil {
		panic("txrules tests: load settings: " + err.Error())
	}
	code := m.Run()
	_ = os.Remove("config/bls.json")
	_ = os.Remove("config/peer.json")
	_ = os.Remove("config")
	os.Exit(code)
}

func tx(to *common.Address, data []byte, gas uint64, price int64) *config.Transaction {
	from := common.HexToAddress("0xa11ce")
	return &config.Transaction{From: &from, To: to, Data: data, GasLimit: gas, GasPrice: big.NewInt(price), Value: big.NewInt(0)}
}

func TestIntrinsicGas(t *testing.T) {
	to := common.HexToAddress("0xb0b")
	cases := []struct {
		name string
		tx   *config.Transaction
		want uint64
	}{
		{"transfer", tx(&to, nil, 21000, 1), 21000},
		{"empty create", tx(nil, nil, 0, 1), 53000},
		{"calldata", tx(&to, []byte{0, 1, 0, 2}, 0, 1), 21000 + 2*4 + 2*16},
		// 33 bytes of init code = 2 words: 2 × 2 EIP-3860 word cost on top.
		{"create 33 bytes", tx(nil, make([]byte, 33), 0, 1), 53000 + 33*4 + 2*2},
	}
	for _, c := range cases {
		got, err := IntrinsicGas(c.tx)
		if err != nil || got != c.want {
			t.Fatalf("%s: got %d (%v), want %d", c.name, got, err, c.want)
		}
	}
	al := tx(&to, nil, 0, 1)
	al.AccessList = config.AccessList{{Address: to, StorageKeys: []common.Hash{{1}, {2}}}}
	if got, _ := IntrinsicGas(al); got != 21000+2400+2*1900 {
		t.Fatalf("access list: got %d", got)
	}
}

func TestCheckStatic(t *testing.T) {
	to := common.HexToAddress("0xb0b")
	if err := CheckStatic(tx(&to, nil, 21000, 1)); err != nil {
		t.Fatalf("plain transfer: %v", err)
	}
	if err := CheckStatic(tx(&to, nil, 0, 1)); err != nil {
		t.Fatalf("gas limit 0 uses the 21000 fallback: %v", err)
	}
	if err := CheckStatic(tx(&to, []byte{1}, 21000, 1)); err == nil || !strings.Contains(err.Error(), "intrinsic") {
		t.Fatalf("calldata over 21000: %v", err)
	}
	if err := CheckStatic(tx(nil, make([]byte, MaxInitCodeSize), 30_000_000, 1)); err != nil {
		t.Fatalf("init code at the limit: %v", err)
	}
	if err := CheckStatic(tx(nil, make([]byte, MaxInitCodeSize+1), 30_000_000, 1)); err == nil || !strings.Contains(err.Error(), "creation code") {
		t.Fatalf("init code over the limit: %v", err)
	}
	// Large calldata on a call is bounded by gas, not size.
	if err := CheckStatic(tx(&to, make([]byte, MaxInitCodeSize+1), 30_000_000, 1)); err != nil {
		t.Fatalf("large calldata with enough gas: %v", err)
	}
}

func TestCheckPrice(t *testing.T) {
	to := common.HexToAddress("0xb0b")
	if err := CheckPrice(tx(&to, nil, 21000, MinGasPriceWei)); err != nil {
		t.Fatalf("at the floor: %v", err)
	}
	for _, p := range []int64{0, 1, MinGasPriceWei - 1} {
		if err := CheckPrice(tx(&to, nil, 21000, p)); err == nil {
			t.Fatalf("price %d must be refused", p)
		}
	}
	// EIP-1559: the effective price is min(maxFee, base + tip).
	d := tx(&to, nil, 21000, 0)
	d.Type, d.GasPrice = 2, nil
	d.MaxFee, d.MaxPriorityFee = big.NewInt(MinGasPriceWei-1), big.NewInt(0)
	if err := CheckPrice(d); err == nil {
		t.Fatal("type-2 max fee below the floor must be refused")
	}
	d.MaxFee = big.NewInt(config.BaseFeeWei)
	if err := CheckPrice(d); err != nil {
		t.Fatalf("type-2 at the base fee: %v", err)
	}
}

func TestCheckActivation(t *testing.T) {
	cfg := settings.Get()
	old := cfg.Consensus.TxGasRulesHeight
	t.Cleanup(func() { cfg.Consensus.TxGasRulesHeight = old })

	to := common.HexToAddress("0xb0b")
	bad := tx(&to, nil, 21000, 0)

	cfg.Consensus.TxGasRulesHeight = 0
	if Configured() || Active(1) || Check(bad, 1_000_000) != nil {
		t.Fatal("height 0 must mean off")
	}
	cfg.Consensus.TxGasRulesHeight = 100
	if !Configured() {
		t.Fatal("a non-zero height is configured")
	}
	if Check(bad, 99) != nil {
		t.Fatal("below the height the rules do not apply")
	}
	if Check(bad, 100) == nil {
		t.Fatal("at the height a zero price must be refused")
	}
}
