package Service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"gossipnode/SmartContract/pkg/client"
	"gossipnode/SmartContract/proto"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// evmRegistry runs the compiled DIDRegistry in an in-memory EVM and serves it
// as the SmartContract service, so DIDAccount talks to the real contract code.
type evmRegistry struct {
	proto.UnimplementedSmartContractServiceServer
	t       *testing.T
	abi     abi.ABI
	state   *state.StateDB
	address common.Address
	now     uint64
}

const evmGas = 30_000_000

// evmChainConfig activates every fork up to Cancun from genesis; the contract
// is compiled for shanghai.
func evmChainConfig() *params.ChainConfig {
	zero := uint64(0)
	return &params.ChainConfig{
		ChainID: big.NewInt(7000700), HomesteadBlock: new(big.Int), EIP150Block: new(big.Int),
		EIP155Block: new(big.Int), EIP158Block: new(big.Int), ByzantiumBlock: new(big.Int),
		ConstantinopleBlock: new(big.Int), PetersburgBlock: new(big.Int), IstanbulBlock: new(big.Int),
		MuirGlacierBlock: new(big.Int), BerlinBlock: new(big.Int), LondonBlock: new(big.Int),
		TerminalTotalDifficulty: new(big.Int), ShanghaiTime: &zero, CancunTime: &zero,
	}
}

// evm returns an EVM over the registry state with from as the transaction origin.
func (e *evmRegistry) evm(from common.Address) *vm.EVM {
	blockCtx := vm.BlockContext{
		CanTransfer: func(db vm.StateDB, a common.Address, v *uint256.Int) bool { return db.GetBalance(a).Cmp(v) >= 0 },
		Transfer:    func(vm.StateDB, common.Address, common.Address, *uint256.Int, *params.Rules) {},
		GetHash:     func(uint64) common.Hash { return common.Hash{} },
		BlockNumber: big.NewInt(1),
		Time:        e.now,
		Difficulty:  new(big.Int),
		GasLimit:    evmGas,
		Random:      new(common.Hash),
		BaseFee:     new(big.Int),
	}
	evm := vm.NewEVM(blockCtx, e.state, evmChainConfig(), vm.Config{})
	evm.SetTxContext(vm.TxContext{Origin: from, GasPrice: uint256.NewInt(0)})
	return evm
}

func (e *evmRegistry) call(from, to common.Address, input []byte) ([]byte, error) {
	ret, _, err := e.evm(from).Call(from, to, input, vm.NewGasBudget(evmGas, 0), uint256.NewInt(0))
	return ret, err
}

func (e *evmRegistry) ExecuteContract(_ context.Context, req *proto.ExecuteContractRequest) (*proto.ExecuteContractResponse, error) {
	snap := e.state.Snapshot()
	defer e.state.RevertToSnapshot(snap)
	to := common.HexToAddress(req.GetContractAddress())
	ret, err := e.call(common.HexToAddress(req.GetCaller()), to, common.FromHex(req.GetInput()))
	res := &proto.ExecutionResult{ReturnData: hexutil.Encode(ret), Success: err == nil}
	if err != nil {
		res.Error = err.Error()
	}
	return &proto.ExecuteContractResponse{Result: res}, nil
}

// send runs a state-changing call and fails the test if it reverts.
func (e *evmRegistry) send(from common.Address, method string, args ...any) {
	e.t.Helper()
	input, err := e.abi.Pack(method, args...)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.call(from, e.address, input); err != nil {
		e.t.Fatalf("%s: %v", method, err)
	}
	e.state.Finalise(true)
}

func (e *evmRegistry) didFor(wallet common.Address) string {
	e.t.Helper()
	input, err := e.abi.Pack("didFor", wallet)
	if err != nil {
		e.t.Fatal(err)
	}
	ret, err := e.call(common.Address{}, e.address, input)
	if err != nil {
		e.t.Fatal(err)
	}
	out, err := e.abi.Unpack("didFor", ret)
	if err != nil {
		e.t.Fatal(err)
	}
	return out[0].(string)
}

// deployRegistry deploys testdata/DIDRegistry.json (compiled from
// JupiterMetaLabs/superjContracts, see the file's source and compiler fields).
func deployRegistry(t *testing.T, relayer common.Address) *evmRegistry {
	t.Helper()
	raw, err := os.ReadFile("testdata/DIDRegistry.json")
	if err != nil {
		t.Fatal(err)
	}
	var art struct {
		ABI      json.RawMessage `json:"abi"`
		Bytecode string          `json:"bytecode"`
	}
	if err := json.Unmarshal(raw, &art); err != nil {
		t.Fatal(err)
	}
	parsed, err := abi.JSON(bytes.NewReader(art.ABI))
	if err != nil {
		t.Fatal(err)
	}
	ctorArgs, err := parsed.Pack("", relayer)
	if err != nil {
		t.Fatal(err)
	}
	st, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		t.Fatal(err)
	}
	e := &evmRegistry{t: t, abi: parsed, state: st, now: uint64(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Unix())}
	owner := common.HexToAddress("0x00000000000000000000000000000000000000A1")
	_, addr, _, err := e.evm(owner).Create(owner, append(common.FromHex(art.Bytecode), ctorArgs...), vm.NewGasBudget(evmGas, 0), uint256.NewInt(0))
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	st.Finalise(true)
	e.address = addr
	return e
}

// Register, resolve, revoke against the real DIDRegistry bytecode.
func TestDIDRegistryRealContract(t *testing.T) {
	relayer := common.HexToAddress("0x00000000000000000000000000000000000000B2")
	reg := deployRegistry(t, relayer)

	// The contract's own DID string must be the one DIDAccount sends.
	did := reg.didFor(superjAddr)
	if did != superjDID {
		t.Fatalf("contract didFor = %q, node canonical form = %q", did, superjDID)
	}

	oldReg := didRegistriesFn
	didRegistriesFn = func() map[string]string { return map[string]string{"superj": reg.address.Hex()} }
	t.Cleanup(func() { didRegistriesFn = oldReg })
	withAccounts(t, metamaskRow(), nil)
	s := &ServiceImpl{ChainIDValue: 7000700, scClient: client.NewInProcess(reg)}
	ctx := context.Background()

	// Not registered yet: the contract reverts DID__NotFound, so null.
	if rec, err := s.DIDAccount(ctx, superjDID); err != nil || rec != nil {
		t.Fatalf("before register: got %+v, %v", rec, err)
	}

	reg.send(relayer, "registerDID", did, superjAddr)
	created := time.Unix(int64(reg.now), 0).UTC()

	for _, in := range []string{superjDID, strings.ToLower(superjDID)} {
		rec, err := s.DIDAccount(ctx, in)
		if err != nil || rec == nil {
			t.Fatalf("after register (%s): got %+v, %v", in, rec, err)
		}
		if rec.DID != superjDID || rec.Address != superjAddr.Hex() || rec.AccountType != "did" ||
			!rec.Created.Equal(created) || !rec.Updated.Equal(created) || rec.Deactivated {
			t.Fatalf("after register (%s): got %+v", in, rec)
		}
	}

	// The metamask DID still comes from the account row.
	if rec, err := s.DIDAccount(ctx, metamaskDID); err != nil || rec == nil || rec.DID != metamaskDID || rec.Deactivated {
		t.Fatalf("metamask DID: got %+v, %v", rec, err)
	}

	reg.now += 3600
	reg.send(superjAddr, "revokeDID", did)
	rec, err := s.DIDAccount(ctx, superjDID)
	if err != nil || rec == nil || !rec.Deactivated || !rec.Created.Equal(created) ||
		!rec.Updated.Equal(time.Unix(int64(reg.now), 0).UTC()) {
		t.Fatalf("after revoke: got %+v, %v", rec, err)
	}

	// Another wallet with no registration: null, not an error.
	other := common.HexToAddress("0x00000000000000000000000000000000000000C3")
	if rec, err := s.DIDAccount(ctx, "did:jmdt:superj:"+other.Hex()); err != nil || rec != nil {
		t.Fatalf("unregistered: got %+v, %v", rec, err)
	}

	// A call against an address with no code returns empty data: an error, never null.
	didRegistriesFn = func() map[string]string {
		return map[string]string{"superj": "0x00000000000000000000000000000000000000D4"}
	}
	if rec, err := s.DIDAccount(ctx, superjDID); !errors.Is(err, errDIDRegistry) || rec != nil {
		t.Fatalf("no contract: got %+v, %v", rec, err)
	}
}
