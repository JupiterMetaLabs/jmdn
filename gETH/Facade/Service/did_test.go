package Service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"gossipnode/DB_OPs"
	"gossipnode/config"

	"github.com/ethereum/go-ethereum/common"
)

func withDIDAccountFn(t *testing.T, fn func(*config.PooledConnection, string) (*DB_OPs.Account, error)) {
	t.Helper()
	old := didAccountFn
	didAccountFn = fn
	t.Cleanup(func() { didAccountFn = old })
}

const svcTestDID = "did:jmdt:metamask:0x930Bb547D78d08114732977e80763B2E145f0E39"

func TestDIDAccount_Found(t *testing.T) {
	created := time.Date(2026, 12, 10, 8, 30, 0, 0, time.UTC)
	updated := time.Date(2026, 12, 16, 9, 0, 5, 123456789, time.UTC)
	var asked string
	withDIDAccountFn(t, func(_ *config.PooledConnection, did string) (*DB_OPs.Account, error) {
		asked = did
		return &DB_OPs.Account{
			DIDAddress:  svcTestDID,
			Address:     common.HexToAddress("0x930bb547d78d08114732977e80763b2e145f0e39"),
			AccountType: "did",
			CreatedAt:   created.Unix(),     // seconds, as block apply stamps
			UpdatedAt:   updated.UnixNano(), // nanoseconds, as sync stamps
		}, nil
	})
	rec, err := (&ServiceImpl{}).DIDAccount(context.Background(), "did:jmdt:metamask:0x930bb547d78d08114732977e80763b2e145f0e39")
	if err != nil || rec == nil {
		t.Fatalf("got %+v, %v", rec, err)
	}
	if asked != "did:jmdt:metamask:0x930bb547d78d08114732977e80763b2e145f0e39" {
		t.Fatalf("read asked for %q", asked)
	}
	if rec.DID != svcTestDID || rec.Address != "0x930Bb547D78d08114732977e80763B2E145f0E39" || rec.AccountType != "did" {
		t.Fatalf("record %+v", rec)
	}
	if !rec.Created.Equal(created) || !rec.Updated.Equal(updated.Truncate(time.Second)) {
		t.Fatalf("times %v / %v, want %v / %v", rec.Created, rec.Updated, created, updated.Truncate(time.Second))
	}
}

func TestDIDAccount_NotFound(t *testing.T) {
	for _, e := range []error{
		DB_OPs.ErrNotFound,
		fmt.Errorf("GetAccountByDID(x): %w", errors.New("sql: no rows in result set")),
	} {
		withDIDAccountFn(t, func(*config.PooledConnection, string) (*DB_OPs.Account, error) { return nil, e })
		rec, err := (&ServiceImpl{}).DIDAccount(context.Background(), svcTestDID)
		if rec != nil || err != nil {
			t.Fatalf("%v: got %+v, %v; want nil, nil", e, rec, err)
		}
	}
}

func TestDIDAccount_ReadError(t *testing.T) {
	boom := errors.New("pq: connection refused")
	withDIDAccountFn(t, func(*config.PooledConnection, string) (*DB_OPs.Account, error) { return nil, boom })
	rec, err := (&ServiceImpl{}).DIDAccount(context.Background(), svcTestDID)
	if rec != nil || !errors.Is(err, boom) {
		t.Fatalf("got %+v, %v; want the read error", rec, err)
	}
}

// A row whose stored DID is not the one asked for is not an answer.
func TestDIDAccount_OtherRowIsNotFound(t *testing.T) {
	withDIDAccountFn(t, func(*config.PooledConnection, string) (*DB_OPs.Account, error) {
		return &DB_OPs.Account{DIDAddress: "", Address: common.HexToAddress("0x1")}, nil
	})
	rec, err := (&ServiceImpl{}).DIDAccount(context.Background(), svcTestDID)
	if rec != nil || err != nil {
		t.Fatalf("got %+v, %v; want nil, nil", rec, err)
	}
}
