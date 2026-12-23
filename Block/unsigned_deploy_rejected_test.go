package Block

import (
	"context"
	"errors"
	"math/big"
	"os"
	"testing"

	"gossipnode/config"
	"gossipnode/config/settings"

	"github.com/ethereum/go-ethereum/common"
)

// Every submitted transaction goes through Security.AllChecks, an unsigned
// contract creation (To == nil, no V/R/S) from a loopback caller included: the
// former same-host signature bypass is removed. AllChecks is stubbed so the test
// proves the call itself; Security's own tests prove that CheckSignature
// refuses the unsigned transaction.
func TestUnsignedContractCreationGoesThroughAllChecks(t *testing.T) {
	// Settings are loaded so that, if a bypass ever skipped AllChecks, the
	// submission would run on and fail this test's own checks below instead of
	// panicking in a later settings read.
	if !settings.IsLoaded() {
		if _, err := settings.Load(); err != nil {
			t.Fatalf("settings: %v", err)
		}
		t.Cleanup(func() {
			_ = os.Remove("config/bls.json")
			_ = os.Remove("config/peer.json")
			_ = os.Remove("config")
		})
	}
	refused := errors.New("refused by AllChecks stub")
	var seen []*config.Transaction
	orig := allChecksFn
	allChecksFn = func(tx *config.Transaction) (bool, error) {
		seen = append(seen, tx)
		return false, refused
	}
	t.Cleanup(func() { allChecksFn = orig })

	from := common.HexToAddress("0x1111111111111111111111111111111111111111")
	tx := &config.Transaction{
		From:     &from,
		To:       nil,
		Value:    big.NewInt(0),
		Data:     common.FromHex("0x6000"),
		GasLimit: 100000,
		Hash:     common.HexToHash("0x01"),
	}
	origins := []TxOrigin{OriginHTTP("127.0.0.1:41234"), OriginHTTP("[::1]:41234"), OriginUntrusted("grpc")}
	for _, origin := range origins {
		_, err := SubmitRawTransaction(context.Background(), tx, origin)
		if !errors.Is(err, refused) {
			t.Fatalf("%s %s: want the AllChecks refusal, got %v", origin.Transport, origin.RemoteAddr, err)
		}
	}
	if len(seen) != len(origins) {
		t.Fatalf("AllChecks called %d times, want %d (once per submission)", len(seen), len(origins))
	}
	for _, got := range seen {
		if got != tx {
			t.Fatal("AllChecks was not given the submitted transaction")
		}
	}
}
