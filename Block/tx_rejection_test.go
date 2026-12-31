package Block

import (
	"context"
	"errors"
	"math/big"
	"os"
	"strings"
	"testing"

	"gossipnode/Security"
	"gossipnode/config"
	"gossipnode/config/settings"

	"github.com/ethereum/go-ethereum/common"
)

func loadSettingsForSubmit(t *testing.T) {
	t.Helper()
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
}

func submitTx() *config.Transaction {
	from := common.HexToAddress("0x1111111111111111111111111111111111111111")
	to := common.HexToAddress("0x2222222222222222222222222222222222222222")
	return &config.Transaction{
		From:     &from,
		To:       &to,
		Value:    big.NewInt(1),
		GasLimit: 21000,
		Nonce:    3,
		Hash:     common.HexToHash("0x01"),
	}
}

// A rejection from the security checks reaches the caller of
// SubmitRawTransaction still typed, with its reason and its exact text.
func TestSubmitRawTransaction_RejectionStaysTyped(t *testing.T) {
	loadSettingsForSubmit(t)
	cause := errors.New("submitted nonce 3 is too low, expected >= 5")
	orig := allChecksFn
	allChecksFn = func(*config.Transaction) (bool, error) {
		return false, Security.NewRejection(Security.RejectNonceTooLow, cause)
	}
	t.Cleanup(func() { allChecksFn = orig })

	_, err := SubmitRawTransaction(context.Background(), submitTx(), OriginUntrusted("grpc"))
	if !errors.Is(err, Security.ErrTxRejected) || !errors.Is(err, cause) {
		t.Fatalf("want a typed rejection wrapping the cause, got %v", err)
	}
	if reason, _ := Security.RejectionReason(err); reason != Security.RejectNonceTooLow {
		t.Fatalf("reason = %q", reason)
	}
	if err.Error() != cause.Error() {
		t.Fatalf("client text changed: %q", err.Error())
	}
}

// A fault in the security checks is not reported as the client's mistake.
func TestSubmitRawTransaction_FaultIsNotARejection(t *testing.T) {
	loadSettingsForSubmit(t)
	fault := errors.New("failed to load accounts for validation: store down")
	orig := allChecksFn
	allChecksFn = func(*config.Transaction) (bool, error) { return false, fault }
	t.Cleanup(func() { allChecksFn = orig })

	_, err := SubmitRawTransaction(context.Background(), submitTx(), OriginHTTP("10.0.0.1:1234"))
	if !errors.Is(err, fault) || errors.Is(err, Security.ErrTxRejected) {
		t.Fatalf("want the fault, not a rejection, got %v", err)
	}
}

// The real security checks with no account store (unit context) fail as a
// fault of this node, through the full submission path.
func TestSubmitRawTransaction_RealChecksStoreFaultIsNotARejection(t *testing.T) {
	loadSettingsForSubmit(t)
	tx := submitTx()
	tx.ChainID = big.NewInt(1)
	_, err := SubmitRawTransaction(context.Background(), tx, OriginUntrusted("grpc"))
	if errors.Is(err, Security.ErrTxRejected) {
		// An account store is reachable here (integration setup), so the
		// unsigned transaction was refused instead; nothing to prove.
		t.Skipf("account store available: %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "failed to load accounts") {
		t.Fatalf("want the account-load fault, got %v", err)
	}
}

// Refusals SubmitRawTransaction makes itself, before the security checks, are
// rejections with their old text.
func TestSubmitRawTransaction_OwnRefusalsAreRejections(t *testing.T) {
	loadSettingsForSubmit(t)
	orig := allChecksFn
	allChecksFn = func(*config.Transaction) (bool, error) { return true, nil }
	t.Cleanup(func() { allChecksFn = orig })

	noHash := submitTx()
	noHash.Hash = common.Hash{}
	_, err := SubmitRawTransaction(context.Background(), noHash, OriginUntrusted("grpc"))
	if reason, ok := Security.RejectionReason(err); !ok || reason != Security.RejectMalformed {
		t.Fatalf("missing hash: reason=%q ok=%v err=%v", reason, ok, err)
	}
	if err.Error() != "invalid transaction: hash is required and must be provided by the client" {
		t.Fatalf("text changed: %q", err.Error())
	}

	_, err = SubmitRawTransaction(context.Background(), &config.Transaction{}, OriginUntrusted("grpc"))
	if reason, ok := Security.RejectionReason(err); !ok || reason != Security.RejectMalformed {
		t.Fatalf("no sender: reason=%q ok=%v err=%v", reason, ok, err)
	}

	noValue := submitTx()
	noValue.Value = nil
	_, err = SubmitRawTransaction(context.Background(), noValue, OriginUntrusted("grpc"))
	if reason, ok := Security.RejectionReason(err); !ok || reason != Security.RejectMalformed {
		t.Fatalf("nil value: reason=%q ok=%v err=%v", reason, ok, err)
	}
	if err.Error() != "transaction value must not be nil" {
		t.Fatalf("text changed: %q", err.Error())
	}
}

// A false result without an error is refused, never reported as success.
func TestSubmitRawTransaction_FalseWithoutErrorIsRefused(t *testing.T) {
	loadSettingsForSubmit(t)
	orig := allChecksFn
	allChecksFn = func(*config.Transaction) (bool, error) { return false, nil }
	t.Cleanup(func() { allChecksFn = orig })

	hash, err := SubmitRawTransaction(context.Background(), submitTx(), OriginUntrusted("grpc"))
	if err == nil || hash != "" {
		t.Fatalf("want a refusal, got hash=%q err=%v", hash, err)
	}
}

func TestLogSubmitFailure_NilTransaction(t *testing.T) {
	loadSettingsForSubmit(t)
	logSubmitFailure(context.Background(), nil, OriginUntrusted("grpc"), errors.New("x"))
	logSubmitFailure(context.Background(), nil, OriginUntrusted("grpc"), Security.NewRejection(Security.RejectMalformed, errors.New("y")))
}
