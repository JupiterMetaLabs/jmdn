package Service

import (
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"gossipnode/DB_OPs"
	"gossipnode/SmartContract/pkg/client"
	"gossipnode/SmartContract/proto"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
)

var (
	regAddr     = common.HexToAddress("0xfB8496d86F2bD5B950dBf3134C39c3B70F8877F8")
	superjAddr  = common.HexToAddress("0x06516aE1375B691e3c45aE62658627CF3aada181")
	superjDID   = "did:jmdt:superj:" + superjAddr.Hex()
	metamaskDID = "did:jmdt:metamask:" + superjAddr.Hex()
	regCreated  = time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	regUpdated  = time.Date(2026, 7, 2, 11, 30, 0, 0, time.UTC)
)

// registryReply is what the fake registry answers for resolveDID.
type registryReply struct {
	result string // execution error ("" = success)
	data   []byte // return data, or revert data with an execution error
	wait   bool   // block until the call's context ends
}

// fakeRegistry is the SmartContract service with one DIDRegistry deployed. It
// records every call so tests can assert which DIDs cost a contract call.
type fakeRegistry struct {
	proto.UnimplementedSmartContractServiceServer
	mu     sync.Mutex
	calls  []string // decoded resolveDID argument of each call
	target []string // contract address of each call
	reply  func(did string) registryReply
}

func (f *fakeRegistry) ExecuteContract(ctx context.Context, req *proto.ExecuteContractRequest) (*proto.ExecuteContractResponse, error) {
	input := common.FromHex(req.GetInput())
	did := ""
	if len(input) >= 4 {
		if vals, err := didRegistry.Methods["resolveDID"].Inputs.Unpack(input[4:]); err == nil && len(vals) == 1 {
			did, _ = vals[0].(string)
		}
	}
	f.mu.Lock()
	f.calls = append(f.calls, did)
	f.target = append(f.target, req.GetContractAddress())
	f.mu.Unlock()
	r := f.reply(did)
	if r.wait {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &proto.ExecuteContractResponse{Result: &proto.ExecutionResult{
		ReturnData: hexutil.Encode(r.data), Error: r.result, Success: r.result == "",
	}}, nil
}

func (f *fakeRegistry) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// resolveOK encodes a resolveDID result for did.
func resolveOK(t *testing.T, did string, controller common.Address, status uint8) []byte {
	t.Helper()
	out, err := didRegistry.Methods["resolveDID"].Outputs.Pack(
		crypto.Keccak256Hash([]byte(did)), controller, status,
		big.NewInt(regCreated.Unix()), big.NewInt(regUpdated.Unix()))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func notFoundRevert(did string) registryReply {
	h := crypto.Keccak256Hash([]byte(did))
	return registryReply{result: "execution reverted", data: append(append([]byte{}, didNotFoundSelector...), h.Bytes()...)}
}

// registry knows which DIDs are registered and their status.
func registry(t *testing.T, registered map[string]uint8) *fakeRegistry {
	return &fakeRegistry{reply: func(did string) registryReply {
		st, ok := registered[did]
		if !ok {
			return notFoundRevert(did)
		}
		return registryReply{data: resolveOK(t, did, superjAddr, st)}
	}}
}

// setup wires the fake registry for issuer superj and the account rows.
func setup(t *testing.T, f *fakeRegistry, rows map[common.Address]*DB_OPs.Account) *ServiceImpl {
	t.Helper()
	oldReg := didRegistriesFn
	didRegistriesFn = func() map[string]string { return map[string]string{"superj": regAddr.Hex()} }
	t.Cleanup(func() { didRegistriesFn = oldReg })
	withAccounts(t, rows, nil)
	return &ServiceImpl{ChainIDValue: 7000700, scClient: client.NewInProcess(f)}
}

func metamaskRow() map[common.Address]*DB_OPs.Account {
	return map[common.Address]*DB_OPs.Account{superjAddr: {
		DIDAddress: metamaskDID, Address: superjAddr, AccountType: "did",
		CreatedAt: created.Unix(), UpdatedAt: updated.UnixNano(),
	}}
}

func TestDIDNotFoundSelector(t *testing.T) {
	if got := hex.EncodeToString(didNotFoundSelector); got != "bcf48fbd" {
		t.Fatalf("DID__NotFound selector = %s, want bcf48fbd", got)
	}
}

// The reported case: the row holds did:jmdt:metamask, the registry holds the
// superj DID. Lower-case and EIP-55 input give the same answer, and the
// registry is asked with the canonical EIP-55 string.
func TestDIDRegistryOnlyResolves(t *testing.T) {
	f := registry(t, map[string]uint8{superjDID: didStatusActive})
	s := setup(t, f, metamaskRow())
	for _, in := range []string{superjDID, strings.ToLower(superjDID)} {
		rec, err := s.DIDAccount(context.Background(), in)
		if err != nil || rec == nil {
			t.Fatalf("%s: got %+v, %v", in, rec, err)
		}
		if rec.DID != superjDID || rec.Address != superjAddr.Hex() || rec.AccountType != "did" ||
			!rec.Created.Equal(regCreated) || !rec.Updated.Equal(regUpdated) || rec.Deactivated {
			t.Fatalf("%s: record %+v", in, rec)
		}
	}
	for i, c := range f.calls {
		if c != superjDID || !strings.EqualFold(f.target[i], regAddr.Hex()) {
			t.Fatalf("call %d asked %q at %s, want %q at %s", i, c, f.target[i], superjDID, regAddr.Hex())
		}
	}
}

// The metamask DID for the same address resolves from the row as before,
// with no contract call.
func TestDIDMetamaskUnchanged(t *testing.T) {
	f := registry(t, map[string]uint8{superjDID: didStatusActive})
	s := setup(t, f, metamaskRow())
	rec, err := s.DIDAccount(context.Background(), metamaskDID)
	if err != nil || rec == nil || rec.DID != metamaskDID || rec.Deactivated {
		t.Fatalf("got %+v, %v", rec, err)
	}
	if f.callCount() != 0 {
		t.Fatalf("metamask DID made %d contract calls, want 0", f.callCount())
	}
}

// A row that holds an active registered DID answers exactly as without
// registries.
func TestDIDRowActiveUnchanged(t *testing.T) {
	rows := map[common.Address]*DB_OPs.Account{superjAddr: {
		DIDAddress: superjDID, Address: superjAddr, AccountType: "did",
		CreatedAt: created.Unix(), UpdatedAt: updated.UnixNano(),
	}}
	withAccounts(t, rows, nil)
	before, err := (&ServiceImpl{}).DIDAccount(context.Background(), superjDID)
	if err != nil || before == nil {
		t.Fatalf("without registries: %+v, %v", before, err)
	}
	f := registry(t, map[string]uint8{superjDID: didStatusActive})
	s := setup(t, f, rows)
	after, err := s.DIDAccount(context.Background(), superjDID)
	if err != nil || after == nil || *after != *before {
		t.Fatalf("with registry: %+v, %v; want %+v", after, err, before)
	}
}

func TestDIDRevoked(t *testing.T) {
	f := registry(t, map[string]uint8{superjDID: didStatusRevoked})
	// Registry only.
	s := setup(t, f, metamaskRow())
	rec, err := s.DIDAccount(context.Background(), superjDID)
	if err != nil || rec == nil || !rec.Deactivated || rec.DID != superjDID {
		t.Fatalf("registry only: %+v, %v", rec, err)
	}
	// Row holds the DID too.
	rows := map[common.Address]*DB_OPs.Account{superjAddr: {DIDAddress: superjDID, Address: superjAddr, AccountType: "did"}}
	s = setup(t, f, rows)
	rec, err = s.DIDAccount(context.Background(), superjDID)
	if err != nil || rec == nil || !rec.Deactivated || rec.AccountType != "did" {
		t.Fatalf("row and registry: %+v, %v", rec, err)
	}
}

func TestDIDNotRegisteredIsNull(t *testing.T) {
	f := registry(t, map[string]uint8{})
	s := setup(t, f, metamaskRow())
	if rec, err := s.DIDAccount(context.Background(), superjDID); rec != nil || err != nil {
		t.Fatalf("got %+v, %v; want nil, nil", rec, err)
	}
	if f.callCount() != 1 {
		t.Fatalf("calls = %d, want 1", f.callCount())
	}
}

// Every failure is an error (JSON-RPC -32000), never nil and never an EVM
// revert (code 3).
func TestDIDRegistryFailuresAreErrors(t *testing.T) {
	errorString, err := abi.NewType("string", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	reason, _ := abi.Arguments{{Type: errorString}}.Pack("paused")
	otherRevert := append(crypto.Keccak256([]byte("Error(string)"))[:4], reason...)
	wrongHash := func(did string) registryReply {
		out, _ := didRegistry.Methods["resolveDID"].Outputs.Pack(crypto.Keccak256Hash([]byte("did:jmdt:superj:other")), superjAddr, uint8(0), big.NewInt(1), big.NewInt(1))
		return registryReply{data: out}
	}
	cases := map[string]func(string) registryReply{
		"other revert": func(string) registryReply { return registryReply{result: "execution reverted", data: otherRevert} },
		"empty revert": func(string) registryReply { return registryReply{result: "execution reverted"} },
		"short revert": func(string) registryReply {
			return registryReply{result: "execution reverted", data: []byte{0xbc, 0xf4}}
		},
		"empty data":       func(string) registryReply { return registryReply{} }, // also a missing contract
		"short data":       func(string) registryReply { return registryReply{data: make([]byte, 64)} },
		"execution error":  func(string) registryReply { return registryReply{result: "out of gas"} },
		"unknown status":   func(did string) registryReply { return registryReply{data: resolveOK(t, did, superjAddr, 2)} },
		"other controller": func(did string) registryReply { return registryReply{data: resolveOK(t, did, regAddr, 0)} },
		"other DID hash":   wrongHash,
		"timeout":          func(string) registryReply { return registryReply{wait: true} },
	}
	for name, reply := range cases {
		f := &fakeRegistry{reply: reply}
		s := setup(t, f, metamaskRow())
		ctx := context.Background()
		if name == "timeout" {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel()
		}
		rec, err := s.DIDAccount(ctx, superjDID)
		var rev *RevertError
		if rec != nil || !errors.Is(err, errDIDRegistry) || errors.As(err, &rev) {
			t.Fatalf("%s: got %+v, %v; want a registry error that is not a revert", name, rec, err)
		}
	}
	// The contract service unavailable.
	oldReg := didRegistriesFn
	didRegistriesFn = func() map[string]string { return map[string]string{"superj": regAddr.Hex()} }
	defer func() { didRegistriesFn = oldReg }()
	withAccounts(t, metamaskRow(), nil)
	client.SetDefault(nil)
	if rec, err := (&ServiceImpl{}).DIDAccount(context.Background(), superjDID); rec != nil || err == nil {
		t.Fatalf("no contract service: got %+v, %v; want an error", rec, err)
	}
}

// DIDs whose issuer has no registry, and did:jmdn, cost no contract call.
func TestDIDOtherIssuersMakeNoCall(t *testing.T) {
	f := registry(t, map[string]uint8{})
	s := setup(t, f, metamaskRow())
	for _, did := range []string{
		metamaskDID,
		"did:jmdn:" + superjAddr.Hex(),
		"did:jmdt:otherissuer:" + superjAddr.Hex(),
		"did:jmdt:superj:0x1234",
		"did:web:example.com",
	} {
		if _, err := s.DIDAccount(context.Background(), did); err != nil {
			t.Fatalf("%s: %v", did, err)
		}
	}
	if f.callCount() != 0 {
		t.Fatalf("made %d contract calls (%v), want 0", f.callCount(), f.calls)
	}
}

// With no registries configured (the compiled default) a superj DID costs no
// call and answers from the row only.
func TestDIDNoRegistriesKeepsToday(t *testing.T) {
	f := registry(t, map[string]uint8{superjDID: didStatusActive})
	oldReg := didRegistriesFn
	didRegistriesFn = func() map[string]string { return nil }
	defer func() { didRegistriesFn = oldReg }()
	withAccounts(t, metamaskRow(), nil)
	s := &ServiceImpl{scClient: client.NewInProcess(f)}
	if rec, err := s.DIDAccount(context.Background(), superjDID); rec != nil || err != nil {
		t.Fatalf("got %+v, %v; want nil, nil", rec, err)
	}
	if f.callCount() != 0 {
		t.Fatalf("calls = %d, want 0", f.callCount())
	}
}

// The lookup is capped at didRegistryCallTimeout even when the request's own
// context has no deadline.
func TestDIDRegistryCallCapped(t *testing.T) {
	old := didRegistryCallTimeout
	didRegistryCallTimeout = 50 * time.Millisecond
	defer func() { didRegistryCallTimeout = old }()
	f := &fakeRegistry{reply: func(string) registryReply { return registryReply{wait: true} }}
	s := setup(t, f, metamaskRow())
	start := time.Now()
	rec, err := s.DIDAccount(context.Background(), superjDID)
	if rec != nil || !errors.Is(err, errDIDRegistry) {
		t.Fatalf("got %+v, %v; want a registry error", rec, err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("lookup took %v, want about 50ms", time.Since(start))
	}
}
