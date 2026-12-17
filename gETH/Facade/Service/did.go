package Service

import (
	"context"
	"strings"
	"time"

	"gossipnode/DB_OPs"
	"gossipnode/DB_OPs/store"
	"gossipnode/gETH/Facade/Service/Types"
)

// didAccountFn is the DB read behind DIDAccount; a seam for tests. It is the
// same read the DID gRPC service's GetDID uses.
var didAccountFn = DB_OPs.GetAccountByDID

// DIDAccount implements jmdt_getDID: one indexed account read by DID
// (DB_OPs.GetAccountByDID, case-insensitive). A missing account is (nil, nil);
// any other read failure is returned.
func (s *ServiceImpl) DIDAccount(ctx context.Context, did string) (*Types.DIDRecord, error) {
	acct, err := didAccountFn(nil, did)
	if err != nil {
		if DB_OPs.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	// GetAccountByDID also matches the address column. A DID never equals an
	// address, but only answer for a row whose stored DID is the one asked for.
	if acct == nil || !strings.EqualFold(acct.DIDAddress, did) {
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
