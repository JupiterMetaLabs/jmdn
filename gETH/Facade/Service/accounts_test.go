package Service

import (
	"context"
	"encoding/json"
	"testing"
)

// eth_accounts lists the keys this node can sign with: none. The answer must
// be an empty JSON array, never null and never the ledger's accounts.
func TestAccounts_IsEmptyList(t *testing.T) {
	got, err := (&ServiceImpl{}).Accounts(context.Background())
	if err != nil {
		t.Fatalf("Accounts: %v", err)
	}
	b, _ := json.Marshal(got)
	if string(b) != "[]" {
		t.Fatalf("Accounts marshals to %s, want []", b)
	}
}
