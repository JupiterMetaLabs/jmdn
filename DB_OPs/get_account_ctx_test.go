package DB_OPs

import (
	"context"
	"errors"
	"testing"
	"time"

	"gossipnode/DB_OPs/store"

	"github.com/ethereum/go-ethereum/common"
)

// ctxAccountsHandle answers GetAccount from one account and records the ctx
// the read ran under; anything else panics (nil embedded interface).
type ctxAccountsHandle struct {
	store.ThebeHandle
	acct *store.Account
	ctx  context.Context
	// deadline and ctxErr are read inside GetAccount, while the caller's
	// ctx is still live (GetAccountCtx cancels its own ctx on return).
	deadline time.Time
	hasDL    bool
	ctxErr   error
}

func (h *ctxAccountsHandle) GetAccount(ctx context.Context, _ string) (*store.Account, error) {
	h.ctx = ctx
	h.deadline, h.hasDL = ctx.Deadline()
	h.ctxErr = ctx.Err()
	if h.ctxErr != nil {
		return nil, h.ctxErr
	}
	return h.acct, nil
}

func (h *ctxAccountsHandle) Close() error { return nil }

type getAccountCtxKey struct{}

var ctxTestAddr = common.HexToAddress("0x6666666666666666666666666666666666666666")

func installCtxHandle(t *testing.T) *ctxAccountsHandle {
	t.Helper()
	h := &ctxAccountsHandle{acct: &store.Account{Address: ctxTestAddr, Balance: "7", AccountType: "user"}}
	SetGlobalHandle(h)
	t.Cleanup(func() { SetGlobalHandle(nil) })
	return h
}

// GetAccountCtx reads under the caller's ctx (its values reach the store),
// still capped at 5 s.
func TestGetAccountCtx_UsesCallerContextWithCap(t *testing.T) {
	h := installCtxHandle(t)
	parent := context.WithValue(context.Background(), getAccountCtxKey{}, "req-1")
	start := time.Now()
	acc, err := GetAccountCtx(parent, ctxTestAddr)
	if err != nil || acc == nil || acc.Address != ctxTestAddr || acc.Balance != "7" {
		t.Fatalf("got %+v, %v", acc, err)
	}
	if h.ctx.Value(getAccountCtxKey{}) != "req-1" {
		t.Fatal("read did not run under the caller's ctx")
	}
	if !h.hasDL || h.deadline.After(start.Add(5*time.Second+time.Second)) || h.deadline.Before(start) {
		t.Fatalf("read deadline %v (set %v), want about 5 s after %v", h.deadline, h.hasDL, start)
	}
}

// A cancelled caller ctx ends the read: the store sees it cancelled and the
// error is returned (not a not-found).
func TestGetAccountCtx_CancelledCallerEndsRead(t *testing.T) {
	h := installCtxHandle(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	acc, err := GetAccountCtx(ctx, ctxTestAddr)
	if acc != nil || !errors.Is(err, context.Canceled) || IsNotFound(err) {
		t.Fatalf("got %+v, %v; want nil and context.Canceled", acc, err)
	}
	if !errors.Is(h.ctxErr, context.Canceled) {
		t.Fatalf("store saw ctx err %v, want context.Canceled", h.ctxErr)
	}
}

// A shorter caller deadline wins over the 5 s cap.
func TestGetAccountCtx_ShorterCallerDeadlineWins(t *testing.T) {
	h := installCtxHandle(t)
	want := time.Now().Add(time.Second)
	ctx, cancel := context.WithDeadline(context.Background(), want)
	defer cancel()
	if _, err := GetAccountCtx(ctx, ctxTestAddr); err != nil {
		t.Fatal(err)
	}
	if !h.hasDL || !h.deadline.Equal(want) {
		t.Fatalf("read deadline %v, want the caller's %v", h.deadline, want)
	}
}

// GetAccount keeps its behaviour: a live ctx capped at 5 s, same result.
func TestGetAccount_UnchangedFiveSecondCap(t *testing.T) {
	h := installCtxHandle(t)
	start := time.Now()
	acc, err := GetAccount(nil, ctxTestAddr)
	if err != nil || acc == nil || acc.Address != ctxTestAddr {
		t.Fatalf("got %+v, %v", acc, err)
	}
	if h.ctxErr != nil || !h.hasDL || h.deadline.After(start.Add(5*time.Second+time.Second)) || h.deadline.Before(start.Add(4*time.Second)) {
		t.Fatalf("read ctx err %v, deadline %v (set %v); want live, about 5 s after %v", h.ctxErr, h.deadline, h.hasDL, start)
	}
}
