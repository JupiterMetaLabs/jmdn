package router

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	contractDB "gossipnode/DB_OPs/contractDB"
	"gossipnode/SmartContract/internal/contract_registry"
	"gossipnode/SmartContract/pkg/types"
	"gossipnode/config/settings"

	"github.com/JupiterMetaLabs/ThebeDB/pkg/kv"
	"github.com/ethereum/go-ethereum/common"
)

// failingRegistry fails every metadata read, as a broken registry store does.
type failingRegistry struct{ contract_registry.RegistryDB }

func (failingRegistry) GetContract(context.Context, common.Address) (*types.ContractMetadata, error) {
	return nil, errors.New("ThebeRegistryDB.GetContract: connection refused")
}

const abiRegistryChild = "JMDN_TEST_ABI_REGISTRY_CHILD"

// A contract with code but no registry metadata is a normal answer: code and
// empty metadata, no WARN. A failed registry read still answers the code and
// logs one WARN. The logger is one per process, so a child makes the calls.
func TestGetContractCodeRegistryMissIsNotAWarning(t *testing.T) {
	if os.Getenv(abiRegistryChild) != "" {
		abiRegistryCalls(t)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestGetContractCodeRegistryMissIsNotAWarning$", "-test.v")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), abiRegistryChild+"=1", "JMDN_LOGGING_LEVEL=debug",
		"JMDN_LOGGING_CONSOLE_ENABLED=true", "JMDN_LOGGING_CONSOLE_FORMAT=systemd",
		"JMDN_LOGGING_FILE_ENABLED=false", "JMDN_LOGGING_OTEL_ENABLED=false")
	raw, err := cmd.CombinedOutput()
	out := string(raw)
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	warn := regexp.MustCompile(`WARN\S*\t.*\[ABI FLOW\]`)
	for _, tc := range []struct {
		begin, end string
		wantWarn   int
	}{
		{"miss", "fail", 0},
		{"fail", "end", 1},
	} {
		_, rest, ok1 := strings.Cut(out, "mark:"+tc.begin+"\n")
		part, _, ok2 := strings.Cut(rest, "mark:"+tc.end+"\n")
		if !ok1 || !ok2 {
			t.Fatalf("marks %s..%s not found in:\n%s", tc.begin, tc.end, out)
		}
		if n := len(warn.FindAllString(part, -1)); n != tc.wantWarn {
			t.Errorf("%s: %d [ABI FLOW] WARN lines, want %d:\n%s", tc.begin, n, tc.wantWarn, part)
		}
	}
}

func abiRegistryCalls(t *testing.T) {
	if _, err := settings.Load(); err != nil {
		t.Fatal(err)
	}
	store, err := kv.NewStore(kv.Config{Backend: kv.BackendBadger, Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	newDB := func() *contractDB.ContractDB {
		return contractDB.NewContractDB(nil, contractDB.NewKVStateRepository(store, nil))
	}
	addr := common.HexToAddress("0xF8f3F00fE505C284bE5c03E43eeeA0d090e5b502")
	w := newDB()
	w.CreateAccount(addr)
	w.SetCode(addr, common.Hex2Bytes("6060604052"), 0)
	if _, err := w.CommitToDB(false); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		mark string
		reg  contract_registry.RegistryDB
	}{
		{"miss", contract_registry.NewInMemoryRegistryDB()},
		{"fail", failingRegistry{}},
	} {
		_, _ = os.Stderr.WriteString("\nmark:" + tc.mark + "\n")
		r := &Router{contract_registry: tc.reg, newState: func() (contractDB.StateDB, error) { return newDB(), nil }}
		code, _, meta, err := r.GetContractCode(context.Background(), addr.Hex())
		if err != nil || code != "0x6060604052" || meta == nil || meta.Abi != "" {
			t.Fatalf("%s: want code with empty metadata, got code=%s meta=%v err=%v", tc.mark, code, meta, err)
		}
	}
	_, _ = os.Stderr.WriteString("\nmark:end\n")
}
