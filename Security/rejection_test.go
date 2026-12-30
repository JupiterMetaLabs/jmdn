package Security

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"math/big"
	"strings"
	"testing"

	"gossipnode/DB_OPs"
	"gossipnode/config"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

const rejectionTestChainID = 7337

// withChainID configures the expected chain ID for one test and restores it.
func withChainID(t *testing.T, id *big.Int) {
	t.Helper()
	signerMu.RLock()
	prev := expectedChainID
	signerMu.RUnlock()
	if id == nil {
		signerMu.Lock()
		expectedChainID = nil
		signerMu.Unlock()
	} else {
		SetExpectedChainIDBig(id)
	}
	t.Cleanup(func() {
		if prev == nil {
			signerMu.Lock()
			expectedChainID = nil
			signerMu.Unlock()
			return
		}
		SetExpectedChainIDBig(prev)
	})
}

// signedTransfer builds an EIP-1559 transfer signed by key, in the node's
// transaction form, with a hash that matches its contents.
func signedTransfer(t *testing.T, key *ecdsa.PrivateKey, nonce uint64) *config.Transaction {
	t.Helper()
	chainID := big.NewInt(rejectionTestChainID)
	to := common.HexToAddress("0x2222222222222222222222222222222222222222")
	inner := &types.DynamicFeeTx{
		ChainID:   chainID,
		Nonce:     nonce,
		To:        &to,
		Value:     big.NewInt(1000),
		Gas:       21000,
		GasTipCap: big.NewInt(1),
		GasFeeCap: big.NewInt(2),
	}
	signed, err := types.SignNewTx(key, types.LatestSignerForChainID(chainID), inner)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	v, r, s := signed.RawSignatureValues()
	from := crypto.PubkeyToAddress(key.PublicKey)
	return &config.Transaction{
		Type:           types.DynamicFeeTxType,
		ChainID:        chainID,
		Nonce:          nonce,
		From:           &from,
		To:             &to,
		Value:          big.NewInt(1000),
		GasLimit:       21000,
		MaxPriorityFee: big.NewInt(1),
		MaxFee:         big.NewInt(2),
		V:              v,
		R:              r,
		S:              s,
		Hash:           signed.Hash(),
	}
}

func cacheFor(addr common.Address, balance string, nonce uint64) *SecurityCache {
	c := NewSecurityCache()
	c.RegisterAccount(addr, &DB_OPs.Account{Address: addr, Balance: balance, TxNonce: nonce})
	return c
}

func mustKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	return k
}

// The baseline must pass, so every refusal below is caused only by the one
// field each case changes.
func TestAllChecksWithConn_ValidTransactionPasses(t *testing.T) {
	withChainID(t, big.NewInt(rejectionTestChainID))
	key := mustKey(t)
	tx := signedTransfer(t, key, 5)
	cache := cacheFor(*tx.From, "1000000000000000000", 5)
	defer cache.Close()
	ok, err := allChecksWithConn(tx, cache, nil, context.Background())
	if !ok || err != nil {
		t.Fatalf("valid transaction refused: ok=%v err=%v", ok, err)
	}
}

// A transaction refused for its own content matches ErrTxRejected, carries a
// reason, and keeps exactly the error text clients saw before.
func TestAllChecksWithConn_ClientRejectionsAreTyped(t *testing.T) {
	withChainID(t, big.NewInt(rejectionTestChainID))
	key := mustKey(t)

	cases := []struct {
		name       string
		build      func() (*config.Transaction, *SecurityCache)
		wantReason string
		wantText   string // exact text, or prefix when wantPrefix
		wantPrefix bool
	}{
		{
			name: "nonce below the account nonce",
			build: func() (*config.Transaction, *SecurityCache) {
				tx := signedTransfer(t, key, 3)
				return tx, cacheFor(*tx.From, "1000000000000000000", 5)
			},
			wantReason: RejectNonceTooLow,
			wantText:   "submitted nonce 3 is too low, expected >= 5",
		},
		{
			name: "signature by another key",
			build: func() (*config.Transaction, *SecurityCache) {
				tx := signedTransfer(t, key, 5)
				other := crypto.PubkeyToAddress(mustKey(t).PublicKey)
				tx.From = &other
				return tx, cacheFor(other, "1000000000000000000", 5)
			},
			wantReason: RejectSignature,
			wantText:   "signature recovery failed: signature address does not match transaction From address",
		},
		{
			name: "hash that does not match the contents",
			build: func() (*config.Transaction, *SecurityCache) {
				tx := signedTransfer(t, key, 5)
				tx.Hash = common.HexToHash("0x01")
				return tx, cacheFor(*tx.From, "1000000000000000000", 5)
			},
			wantReason: RejectTxHash,
			wantText:   "transaction hash validation failed: transaction hash mismatch: computed ",
			wantPrefix: true,
		},
		{
			name: "wrong chain",
			build: func() (*config.Transaction, *SecurityCache) {
				tx := signedTransfer(t, key, 5)
				tx.ChainID = big.NewInt(1)
				return tx, cacheFor(*tx.From, "1000000000000000000", 5)
			},
			wantReason: RejectChainID,
			wantText:   "chain ID mismatch: got 1 (uint64: 1), expected 7337 (uint64: 7337)",
		},
		{
			name: "too little balance",
			build: func() (*config.Transaction, *SecurityCache) {
				tx := signedTransfer(t, key, 5)
				return tx, cacheFor(*tx.From, "1", 5)
			},
			wantReason: RejectInsufficientFund,
			wantText:   "insufficient funds for transaction",
		},
		{
			name: "unknown sender",
			build: func() (*config.Transaction, *SecurityCache) {
				tx := signedTransfer(t, key, 5)
				return tx, NewSecurityCache()
			},
			wantReason: RejectUnknownAccount,
			wantText:   "sender account ",
			wantPrefix: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tx, cache := tc.build()
			defer cache.Close()
			ok, err := allChecksWithConn(tx, cache, nil, context.Background())
			if ok || err == nil {
				t.Fatalf("want a refusal, got ok=%v err=%v", ok, err)
			}
			if !errors.Is(err, ErrTxRejected) {
				t.Fatalf("errors.Is(err, ErrTxRejected) = false for %v", err)
			}
			if reason, _ := RejectionReason(err); reason != tc.wantReason {
				t.Fatalf("reason = %q, want %q", reason, tc.wantReason)
			}
			if tc.wantPrefix {
				if !strings.HasPrefix(err.Error(), tc.wantText) {
					t.Fatalf("text %q, want prefix %q", err.Error(), tc.wantText)
				}
			} else if err.Error() != tc.wantText {
				t.Fatalf("text %q, want %q", err.Error(), tc.wantText)
			}
		})
	}
}

// Faults of this node never match ErrTxRejected.
func TestAllChecksWithConn_NodeFaultsAreNotRejections(t *testing.T) {
	key := mustKey(t)

	t.Run("no security cache", func(t *testing.T) {
		withChainID(t, big.NewInt(rejectionTestChainID))
		_, err := allChecksWithConn(signedTransfer(t, key, 5), nil, nil, context.Background())
		if err == nil || errors.Is(err, ErrTxRejected) {
			t.Fatalf("want a non-rejection fault, got %v", err)
		}
	})
	t.Run("chain ID not configured", func(t *testing.T) {
		withChainID(t, nil)
		tx := signedTransfer(t, key, 5)
		cache := cacheFor(*tx.From, "1000000000000000000", 5)
		defer cache.Close()
		_, err := allChecksWithConn(tx, cache, nil, context.Background())
		if err == nil || errors.Is(err, ErrTxRejected) {
			t.Fatalf("want a non-rejection fault, got %v", err)
		}
	})
	t.Run("unreadable stored balance", func(t *testing.T) {
		withChainID(t, big.NewInt(rejectionTestChainID))
		tx := signedTransfer(t, key, 5)
		cache := cacheFor(*tx.From, "not-a-number", 5)
		defer cache.Close()
		_, err := allChecksWithConn(tx, cache, nil, context.Background())
		if err == nil || errors.Is(err, ErrTxRejected) {
			t.Fatalf("want a non-rejection fault, got %v", err)
		}
	})
	t.Run("account store unavailable in AllChecks", func(t *testing.T) {
		withChainID(t, big.NewInt(rejectionTestChainID))
		// No ThebeDB handle in a unit test: loading the accounts fails, which
		// AllChecks reports as a read failure, not as the client's mistake.
		_, err := AllChecks(signedTransfer(t, key, 5))
		if errors.Is(err, ErrTxRejected) {
			// An account store is reachable here (integration setup), so the
			// unknown sender was refused instead; nothing to prove.
			t.Skipf("account store available: %v", err)
		}
		if err == nil || !strings.Contains(err.Error(), "failed to load accounts") {
			t.Fatalf("want the account-load fault, got %v", err)
		}
	})
}

// AllChecks' own pre-checks (before any store access) are rejections too.
func TestAllChecks_PreChecksAreRejections(t *testing.T) {
	withChainID(t, big.NewInt(rejectionTestChainID))

	_, err := AllChecks(&config.Transaction{})
	if reason, ok := RejectionReason(err); !ok || reason != RejectMalformed {
		t.Fatalf("no sender: reason=%q ok=%v err=%v", reason, ok, err)
	}

	tx := signedTransfer(t, mustKey(t), 5)
	tx.Value = big.NewInt(-1)
	_, err = AllChecks(tx)
	if reason, ok := RejectionReason(err); !ok || reason != RejectInvalidValue {
		t.Fatalf("negative value: reason=%q ok=%v err=%v", reason, ok, err)
	}
	if err.Error() != "negative transaction value: -1" {
		t.Fatalf("text changed: %q", err.Error())
	}
}

func TestRejectionError_Semantics(t *testing.T) {
	if NewRejection("x", nil) != nil {
		t.Fatal("NewRejection(nil) must stay nil")
	}
	base := errors.New("base")
	err := NewRejection(RejectMalformed, base)
	if !errors.Is(err, ErrTxRejected) || !errors.Is(err, base) {
		t.Fatal("rejection must match ErrTxRejected and its cause")
	}
	if err.Error() != "base" {
		t.Fatalf("text = %q", err.Error())
	}
	if _, ok := RejectionReason(base); ok {
		t.Fatal("a plain error has no rejection reason")
	}
}
