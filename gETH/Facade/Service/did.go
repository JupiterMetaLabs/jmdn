package Service

import (
	"context"
	"regexp"
	"strings"
	"time"

	"gossipnode/DB_OPs"
	"gossipnode/DB_OPs/store"
	"gossipnode/gETH/Facade/Service/Types"

	"github.com/ethereum/go-ethereum/common"
)

// didAddressRe takes the account address from the end of a DID. Every DID
// the node stores ends in its account's address: did:jmdt:<issuer>:<address>
// (block apply) and did:jmdn:<address> (genesis seed). The 0x prefix may be in
// either case, as the rest of the match is.
var didAddressRe = regexp.MustCompile(`:(0[xX][0-9a-fA-F]{40})$`)

// accountByAddressFn is the DB read behind DIDAccount; a seam for tests. It is
// the account read eth_getBalance and eth_getTransactionCount make: one
// Postgres lookup on idx_accounts_address_lower_leaf. Nodes wire no account
// cache, so every well-formed DID costs one such read, misses included. It
// takes the request's ctx (still capped at 5 s): over HTTP, single or batch,
// a client that goes away ends the read. A WebSocket connection's ctx is
// cancelled only once its read loop ends, so a WS request keeps the 5 s cap.
var accountByAddressFn = DB_OPs.GetAccountCtx

// DIDAccount implements jmdt_getDID. It reads the account by the address the
// DID ends in and answers if that account's stored DID is this DID (compared
// without case, as DB_OPs.GetAccountByDID compares). For did:jmdt:<issuer>:...
// with a registry in rpc.did_registries it also asks that registry
// (lookupRegistry):
//
//   - account row holds the DID: the row's answer, Deactivated when the
//     registry reports it revoked;
//   - only the registry holds it: the registry's answer (EIP-55 DID, address,
//     accountType "did", the contract's times);
//   - neither: (nil, nil).
//
// A DID that does not end in an address, or a missing or different account
// with no registry entry, is (nil, nil); any read or registry failure is
// returned, never answered as nil. Issuers without a registry cost no
// contract call.
//
// It does not use DB_OPs.GetAccountByDID: that query's
// LOWER(did_address) = ... OR LOWER(address) = ... has no index for its DID
// arm, so it scans the accounts table, which a public RPC method must not do.
func (s *ServiceImpl) DIDAccount(ctx context.Context, did string) (*Types.DIDRecord, error) {
	m := didAddressRe.FindStringSubmatch(did)
	if m == nil {
		return nil, nil
	}
	rowRec, err := accountRowDID(ctx, did, common.HexToAddress(m[1]))
	if err != nil {
		return nil, err
	}
	reg, ok := registryFor(did)
	if !ok {
		return rowRec, nil
	}
	entry, err := s.lookupRegistry(ctx, reg)
	if err != nil {
		return nil, err
	}
	switch {
	case rowRec != nil:
		rowRec.Deactivated = entry != nil && entry.revoked
		return rowRec, nil
	case entry != nil:
		return &Types.DIDRecord{
			DID:         reg.canonical,
			Address:     reg.address.Hex(),
			AccountType: "did",
			Created:     entry.created,
			Updated:     entry.updated,
			Deactivated: entry.revoked,
		}, nil
	default:
		return nil, nil
	}
}

// accountRowDID is the account-row answer: the record when the account at
// addr holds exactly this DID (without case), nil when there is no account or
// it holds another DID, or the read error.
func accountRowDID(ctx context.Context, did string, addr common.Address) (*Types.DIDRecord, error) {
	acct, err := accountByAddressFn(ctx, addr)
	if err != nil {
		if DB_OPs.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if acct == nil || acct.DIDAddress == "" || !strings.EqualFold(acct.DIDAddress, did) {
		return nil, nil
	}
	return &Types.DIDRecord{
		DID:         acct.DIDAddress,
		Address:     acct.Address.Hex(),
		AccountType: acct.AccountType,
		Created:     didTime(acct.CreatedAt),
		Updated:     didTime(acct.UpdatedAt),
	}, nil
}

// didTime turns a stored account timestamp, which may be seconds or
// nanoseconds (see store.NormalizeUpdatedAtNanos), into UTC whole seconds.
func didTime(ts int64) time.Time {
	t := store.NormalizedUnixTime(ts)
	if t.IsZero() {
		return t
	}
	return t.Truncate(time.Second)
}
