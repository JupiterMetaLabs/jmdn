package Service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"gossipnode/DB_OPs"

	"github.com/ethereum/go-ethereum/common"
)

// withAccounts makes the address read answer from accounts (keyed by
// address) and records each address asked for.
func withAccounts(t *testing.T, accounts map[common.Address]*DB_OPs.Account, readErr error) *[]common.Address {
	t.Helper()
	var asked []common.Address
	old := accountByAddressFn
	accountByAddressFn = func(_ context.Context, addr common.Address) (*DB_OPs.Account, error) {
		asked = append(asked, addr)
		if readErr != nil {
			return nil, readErr
		}
		if a, ok := accounts[addr]; ok {
			return a, nil
		}
		return nil, fmt.Errorf("GetAccount(%s): %w", addr.Hex(), errors.New("sql: no rows in result set"))
	}
	t.Cleanup(func() { accountByAddressFn = old })
	return &asked
}

var (
	svcAddr    = common.HexToAddress("0x930bb547d78d08114732977e80763b2e145f0e39")
	svcTestDID = "did:jmdt:metamask:0x930Bb547D78d08114732977e80763B2E145f0E39"
	created    = time.Date(2026, 12, 10, 8, 30, 0, 0, time.UTC)
	updated    = time.Date(2026, 12, 16, 9, 0, 5, 123456789, time.UTC)
)

func svcAccounts() map[common.Address]*DB_OPs.Account {
	return map[common.Address]*DB_OPs.Account{
		svcAddr: {
			DIDAddress:  svcTestDID,
			Address:     svcAddr,
			AccountType: "did",
			CreatedAt:   created.Unix(),     // seconds, as block apply stamps
			UpdatedAt:   updated.UnixNano(), // nanoseconds, as sync stamps
		},
	}
}

func TestDIDAccount_Found(t *testing.T) {
	for _, did := range []string{
		svcTestDID,
		"did:jmdt:metamask:0x930bb547d78d08114732977e80763b2e145f0e39",
		"DID:JMDT:METAMASK:0x930BB547D78D08114732977E80763B2E145F0E39",
		// An upper-case 0X prefix is the same address (case-insensitive match).
		"did:jmdt:metamask:0X930Bb547D78d08114732977e80763B2E145f0E39",
		"DID:JMDT:METAMASK:0X930BB547D78D08114732977E80763B2E145F0E39",
	} {
		asked := withAccounts(t, svcAccounts(), nil)
		rec, err := (&ServiceImpl{}).DIDAccount(context.Background(), did)
		if err != nil || rec == nil {
			t.Fatalf("%s: got %+v, %v", did, rec, err)
		}
		if len(*asked) != 1 || (*asked)[0] != svcAddr {
			t.Fatalf("%s: read asked for %v, want one read of %s", did, *asked, svcAddr.Hex())
		}
		if rec.DID != svcTestDID || rec.Address != "0x930Bb547D78d08114732977e80763B2E145f0E39" || rec.AccountType != "did" {
			t.Fatalf("record %+v", rec)
		}
		if !rec.Created.Equal(created) || !rec.Updated.Equal(updated.Truncate(time.Second)) {
			t.Fatalf("times %v / %v, want %v / %v", rec.Created, rec.Updated, created, updated.Truncate(time.Second))
		}
	}
}

// The account exists but its stored DID is another one (another issuer, or
// none): not an answer for this DID.
func TestDIDAccount_OtherDIDIsNull(t *testing.T) {
	for _, did := range []string{
		"did:jmdt:superj:0x930Bb547D78d08114732977e80763B2E145f0E39",
		"did:jmdn:0x930bb547d78d08114732977e80763b2e145f0e39",
		"did:other:0x930Bb547D78d08114732977e80763B2E145f0E39",
	} {
		withAccounts(t, svcAccounts(), nil)
		rec, err := (&ServiceImpl{}).DIDAccount(context.Background(), did)
		if rec != nil || err != nil {
			t.Fatalf("%s: got %+v, %v; want nil, nil", did, rec, err)
		}
	}
	accts := svcAccounts()
	accts[svcAddr].DIDAddress = ""
	withAccounts(t, accts, nil)
	if rec, err := (&ServiceImpl{}).DIDAccount(context.Background(), svcTestDID); rec != nil || err != nil {
		t.Fatalf("account without DID: got %+v, %v", rec, err)
	}
}

// A DID that does not end in an address is null with no read at all.
func TestDIDAccount_NoAddressNoRead(t *testing.T) {
	for _, did := range []string{
		"did:jmdt:metamask",
		"did:jmdt:metamask:0x1234",
		"did:jmdt:metamask:0x930Bb547D78d08114732977e80763B2E145f0E39:extra",
		"did:web:example.com",
	} {
		asked := withAccounts(t, svcAccounts(), nil)
		rec, err := (&ServiceImpl{}).DIDAccount(context.Background(), did)
		if rec != nil || err != nil || len(*asked) != 0 {
			t.Fatalf("%s: got %+v, %v after %d reads; want nil, nil, no read", did, rec, err, len(*asked))
		}
	}
}

func TestDIDAccount_NotFound(t *testing.T) {
	withAccounts(t, nil, nil)
	if rec, err := (&ServiceImpl{}).DIDAccount(context.Background(), svcTestDID); rec != nil || err != nil {
		t.Fatalf("got %+v, %v; want nil, nil", rec, err)
	}
	withAccounts(t, nil, DB_OPs.ErrNotFound)
	if rec, err := (&ServiceImpl{}).DIDAccount(context.Background(), svcTestDID); rec != nil || err != nil {
		t.Fatalf("key not found: got %+v, %v; want nil, nil", rec, err)
	}
}

func TestDIDAccount_ReadError(t *testing.T) {
	boom := errors.New("pq: connection refused")
	withAccounts(t, nil, boom)
	rec, err := (&ServiceImpl{}).DIDAccount(context.Background(), svcTestDID)
	if rec != nil || !errors.Is(err, boom) {
		t.Fatalf("got %+v, %v; want the read error", rec, err)
	}
}

type didCtxKey struct{}

// The read runs under the request's ctx, so a client that goes away ends it:
// the read sees the caller's ctx (its values and its cancellation) and its
// error comes back, not null.
func TestDIDAccount_ReadUsesRequestContext(t *testing.T) {
	var got context.Context
	old := accountByAddressFn
	accountByAddressFn = func(ctx context.Context, _ common.Address) (*DB_OPs.Account, error) {
		got = ctx
		return nil, ctx.Err()
	}
	t.Cleanup(func() { accountByAddressFn = old })

	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), didCtxKey{}, "req-1"))
	cancel()
	rec, err := (&ServiceImpl{}).DIDAccount(ctx, svcTestDID)
	if got == nil {
		t.Fatal("no read made")
	}
	if got.Value(didCtxKey{}) != "req-1" || !errors.Is(got.Err(), context.Canceled) {
		t.Fatalf("read ctx value %v, err %v; want the request ctx (req-1, canceled)", got.Value(didCtxKey{}), got.Err())
	}
	if rec != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("got %+v, %v; want nil and context.Canceled", rec, err)
	}
}
