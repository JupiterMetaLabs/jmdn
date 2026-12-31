package Service

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"gossipnode/DB_OPs"
	"gossipnode/DB_OPs/backend"
	"gossipnode/DB_OPs/logstore"
	"gossipnode/txstatus"
)

// mempoolHasIt answers that every hash is queued in the mempool.
type mempoolHasIt struct{}

func (mempoolHasIt) Lookup(_ context.Context, h string) (*txstatus.MempoolResult, error) {
	return &txstatus.MempoolResult{Found: true, Tx: &txstatus.PendingTx{Hash: h}}, nil
}

func installUnknownHashStore(t *testing.T) {
	t.Helper()
	DB_OPs.SetGlobalHandle(backend.NewComposite(backend.New(nil, newUnknownHashReader(), logstore.New(failingKV{})), nil))
	t.Cleanup(func() { DB_OPs.SetGlobalHandle(nil) })
}

// "Not mined" is decided by error type. Only a transaction the store does not
// have is (false, nil); a failed read and a transaction whose block cannot be
// read are errors, although their texts read "tx not found" and "no rows".
func TestChainStoreAdapterIsMinedByType(t *testing.T) {
	installUnknownHashStore(t)
	ctx := context.Background()
	adapter := NewChainStoreAdapter()

	if mined, err := adapter.IsMined(ctx, txUnknownHash); mined || err != nil {
		t.Fatalf("unknown hash: got (%v, %v), want (false, nil)", mined, err)
	}

	mined, err := adapter.IsMined(ctx, txReadFailHash)
	if mined || !errors.Is(err, errTxRead) || errors.Is(err, DB_OPs.ErrTxNotFound) {
		t.Fatalf("failed read: got (%v, %v), want the read error", mined, err)
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Fatalf("premise changed: the failed read's text no longer reads \"not found\": %q", err)
	}

	mined, err = adapter.IsMined(ctx, txNoBlockHash)
	if mined || err == nil || errors.Is(err, DB_OPs.ErrTxNotFound) {
		t.Fatalf("tx whose block is missing: got (%v, %v), want an error", mined, err)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("tx whose block is missing: want the block read's error, got %v", err)
	}
}

// With the real chain-store adapter, a failed read never lets the status
// lookup go on to the mempool and answer "queued": it is an error, and
// eth_getTransactionByHash's pending lookup returns no transaction. A hash
// the store does not have still resolves from the mempool.
func TestTxStatusChainFaultIsNotQueued(t *testing.T) {
	installUnknownHashStore(t)
	SetTxStatusResolver(txstatus.NewResolver(txstatus.Deps{Chain: NewChainStoreAdapter(), Mempool: mempoolHasIt{}}))
	SetPendingTxByHashEnabled(true)
	t.Cleanup(func() {
		SetPendingTxByHashEnabled(false)
		SetTxStatusResolver(nil)
	})
	s := &ServiceImpl{}
	ctx := context.Background()

	res, err := s.TxStatus(ctx, txUnknownHash)
	if err != nil || res == nil || res.Status != txstatus.StatusQueued {
		t.Fatalf("unknown hash queued in the mempool: got (%+v, %v), want queued", res, err)
	}

	for _, h := range []string{txReadFailHash, txNoBlockHash} {
		if res, err := s.TxStatus(ctx, h); err == nil {
			t.Fatalf("%s: chain-store fault answered %+v, want an error", h, res)
		}
		out := s.pendingLookup(ctx, h)
		if out.tx != nil || out.err == nil {
			t.Fatalf("%s: pending lookup got tx=%v err=%v, want no transaction and the fault", h, out.tx, out.err)
		}
	}
}
