package contract_registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

// A registry miss is ErrContractNotFound by type, with the old text.
func TestGetContractMissIsTypedNotFound(t *testing.T) {
	addr := common.HexToAddress("0xF8f3F00fE505C284bE5c03E43eeeA0d090e5b502")
	_, err := NewInMemoryRegistryDB().GetContract(context.Background(), addr)
	if !errors.Is(err, ErrContractNotFound) {
		t.Fatalf("want ErrContractNotFound, got %v", err)
	}
	if err.Error() != "contract not found: "+addr.Hex() {
		t.Fatalf("text changed: %q", err.Error())
	}
}

// A missing row is told apart by type, not by the words in an error.
func TestIsRegistryNotFoundByType(t *testing.T) {
	if !isRegistryNotFound(fmt.Errorf("cassata.GetContractFromRegistry: %w", sql.ErrNoRows)) {
		t.Fatal("wrapped sql.ErrNoRows must be a miss")
	}
	for _, err := range []error{nil, errors.New("connection not found to host"), errors.New("no rows of text, but a failed read")} {
		if isRegistryNotFound(err) {
			t.Fatalf("%v must not be a miss", err)
		}
	}
}
