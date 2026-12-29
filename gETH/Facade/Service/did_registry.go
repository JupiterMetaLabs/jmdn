package Service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"time"

	"gossipnode/config/settings"
	"gossipnode/gETH/Facade/Service/Types"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// didRegistryCallTimeout caps one registry lookup, on top of the request's
// own context.
var didRegistryCallTimeout = 5 * time.Second

// didJMDTRe splits did:jmdt:<issuer>:<address>. The method and issuer are
// matched without case (the account-row lookup compares the whole DID without
// case too); the registry is always asked with the canonical string.
var didJMDTRe = regexp.MustCompile(`^(?i:did:jmdt):([A-Za-z0-9]+):(0[xX][0-9a-fA-F]{40})$`)

// didRegistryABI is the part of the issuer's DIDRegistry contract the node
// reads: resolveDID(string) and its not-registered error.
const didRegistryABI = `[
 {"type":"function","name":"resolveDID","stateMutability":"view",
  "inputs":[{"name":"did","type":"string"}],
  "outputs":[{"name":"didHash","type":"bytes32"},{"name":"controllerWallet","type":"address"},
             {"name":"status","type":"uint8"},{"name":"createdAt","type":"uint256"},{"name":"updatedAt","type":"uint256"}]},
 {"type":"error","name":"DID__NotFound","inputs":[{"name":"didHash","type":"bytes32"}]}
]`

var (
	didRegistry = mustParseABI(didRegistryABI)
	// didNotFoundSelector is DID__NotFound(bytes32): the only revert that
	// means "not registered".
	didNotFoundSelector = didRegistry.Errors["DID__NotFound"].ID.Bytes()[:4]
)

// DID registry status values.
const (
	didStatusActive  = 0
	didStatusRevoked = 1
)

func mustParseABI(def string) abi.ABI {
	a, err := abi.JSON(strings.NewReader(def))
	if err != nil {
		panic(err)
	}
	return a
}

// didRegistriesFn returns rpc.did_registries; a seam for tests.
var didRegistriesFn = func() map[string]string {
	if !settings.IsLoaded() {
		return nil
	}
	return settings.Get().RPC.DIDRegistries
}

// registryDID is a did:jmdt DID whose issuer has a configured registry.
type registryDID struct {
	canonical string         // "did:jmdt:" + issuer + ":" + EIP-55 address
	address   common.Address // the address the DID ends in
	registry  common.Address // the issuer's registry contract
}

// registryFor returns the registry lookup for did, or false when the DID is
// not did:jmdt:<issuer>:<address> or its issuer has no configured registry.
// Such DIDs cost no contract call.
func registryFor(did string) (registryDID, bool) {
	m := didJMDTRe.FindStringSubmatch(did)
	if m == nil {
		return registryDID{}, false
	}
	issuer := strings.ToLower(m[1])
	regAddr, ok := didRegistriesFn()[issuer]
	if !ok || !common.IsHexAddress(regAddr) {
		return registryDID{}, false
	}
	addr := common.HexToAddress(m[2])
	return registryDID{
		canonical: "did:jmdt:" + issuer + ":" + addr.Hex(),
		address:   addr,
		registry:  common.HexToAddress(regAddr),
	}, true
}

// registryEntry is what a registry says about one DID.
type registryEntry struct {
	created, updated time.Time
	revoked          bool
}

// errDIDRegistry marks every registry failure; jmdt_getDID answers it as a
// -32000 error, never as null.
var errDIDRegistry = errors.New("DID registry lookup failed")

// lookupRegistry calls resolveDID on the registry through the same
// in-process path eth_call uses. (nil, nil) means the registry reverted with
// DID__NotFound. Every other outcome that is not a well-formed, consistent
// answer is an error wrapping errDIDRegistry; a revert is never passed on as
// an EVM revert (JSON-RPC code 3).
func (s *ServiceImpl) lookupRegistry(ctx context.Context, d registryDID) (*registryEntry, error) {
	input, err := didRegistry.Pack("resolveDID", d.canonical)
	if err != nil {
		return nil, fmt.Errorf("%w: encode: %v", errDIDRegistry, err)
	}
	cctx, cancel := context.WithTimeout(ctx, didRegistryCallTimeout)
	defer cancel()
	out, err := s.Call(cctx, Types.CallMsg{
		From: common.Address{}.Hex(),
		To:   d.registry.Hex(),
		Data: input,
	}, nil)
	if err != nil {
		var rev *RevertError
		if errors.As(err, &rev) {
			if len(rev.Data) >= 4 && bytes.Equal(rev.Data[:4], didNotFoundSelector) {
				return nil, nil
			}
			return nil, fmt.Errorf("%w: registry %s reverted", errDIDRegistry, d.registry.Hex())
		}
		return nil, fmt.Errorf("%w: %v", errDIDRegistry, err)
	}
	vals, err := didRegistry.Unpack("resolveDID", out)
	if err != nil || len(vals) != 5 {
		return nil, fmt.Errorf("%w: registry %s returned %d bytes, not a resolveDID result", errDIDRegistry, d.registry.Hex(), len(out))
	}
	didHash, ok1 := vals[0].([32]byte)
	controller, ok2 := vals[1].(common.Address)
	status, ok3 := vals[2].(uint8)
	createdAt, ok4 := vals[3].(*big.Int)
	updatedAt, ok5 := vals[4].(*big.Int)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
		return nil, fmt.Errorf("%w: registry %s returned unexpected types", errDIDRegistry, d.registry.Hex())
	}
	if common.Hash(didHash) != crypto.Keccak256Hash([]byte(d.canonical)) {
		return nil, fmt.Errorf("%w: registry %s answered for another DID", errDIDRegistry, d.registry.Hex())
	}
	if controller != d.address {
		return nil, fmt.Errorf("%w: registry %s names controller %s, not the DID's address", errDIDRegistry, d.registry.Hex(), controller.Hex())
	}
	if status != didStatusActive && status != didStatusRevoked {
		return nil, fmt.Errorf("%w: registry %s returned status %d", errDIDRegistry, d.registry.Hex(), status)
	}
	created, err := registryTime(createdAt)
	if err != nil {
		return nil, fmt.Errorf("%w: createdAt: %v", errDIDRegistry, err)
	}
	updated, err := registryTime(updatedAt)
	if err != nil {
		return nil, fmt.Errorf("%w: updatedAt: %v", errDIDRegistry, err)
	}
	return &registryEntry{created: created, updated: updated, revoked: status == didStatusRevoked}, nil
}

// registryTime turns a contract timestamp (Unix seconds) into UTC; 0 is "not
// stored" and is left out of the answer.
func registryTime(v *big.Int) (time.Time, error) {
	if v == nil || v.Sign() == 0 {
		return time.Time{}, nil
	}
	if !v.IsInt64() || v.Sign() < 0 {
		return time.Time{}, fmt.Errorf("timestamp %s out of range", v)
	}
	return time.Unix(v.Int64(), 0).UTC(), nil
}
