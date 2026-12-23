package router

import (
	"context"
	"errors"
	"math/big"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	contractDB "gossipnode/DB_OPs/contractDB"
	"gossipnode/SmartContract/proto"
	"gossipnode/config/settings"

	"github.com/JupiterMetaLabs/ThebeDB/pkg/kv"
	"github.com/ethereum/go-ethereum/common"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// codeErrRepo fails every contract code read, as a broken local store does.
type codeErrRepo struct{ contractDB.StateRepository }

func (codeErrRepo) GetCode(context.Context, common.Address) ([]byte, error) {
	return nil, errors.New("badger: read failure")
}

// accounts is an account source: every account is empty, or every read fails.
type accounts struct{ err error }

func (a accounts) AccountState(common.Address) (*big.Int, uint64, error) {
	return new(big.Int), 0, a.err
}

const getCodeChild = "JMDN_TEST_GETCODE_CHILD"

// An address without code answers NotFound, logged at DEBUG. A failed read must
// not look like that: it answers another code, with its cause, at ERROR. The
// logger is one per process, so a child process makes the calls and the parent
// reads its output.
func TestGetContractCodeSeparatesMissingFromFailedRead(t *testing.T) {
	if os.Getenv(getCodeChild) != "" {
		getCodeCalls(t)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestGetContractCodeSeparatesMissingFromFailedRead$", "-test.v")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), getCodeChild+"=1", "JMDN_LOGGING_LEVEL=debug",
		// The host's own logging settings must not change what is read here.
		"JMDN_LOGGING_CONSOLE_ENABLED=true", "JMDN_LOGGING_CONSOLE_FORMAT=systemd",
		"JMDN_LOGGING_FILE_ENABLED=false", "JMDN_LOGGING_OTEL_ENABLED=false")
	raw, err := cmd.CombinedOutput()
	out := string(raw)
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	line := regexp.MustCompile(`(DEBUG|INFO|WARN|ERROR)\S*\t(No contract code|Failed to get contract code)`)
	for _, tc := range []struct{ begin, end, want string }{
		{"nocode", "coderead", "DEBUG"},
		{"coderead", "accountread", "ERROR"},
		{"accountread", "end", "ERROR"},
	} {
		_, rest, ok1 := strings.Cut(out, "mark:"+tc.begin+"\n")
		part, _, ok2 := strings.Cut(rest, "mark:"+tc.end+"\n")
		if !ok1 || !ok2 {
			t.Fatalf("marks %s..%s not found in:\n%s", tc.begin, tc.end, out)
		}
		m := line.FindAllStringSubmatch(part, -1)
		if len(m) != 1 || m[0][1] != tc.want {
			t.Errorf("%s: logged %v, want one line at %s", tc.begin, m, tc.want)
		}
	}
}

func getCodeCalls(t *testing.T) {
	if _, err := settings.Load(); err != nil {
		t.Fatal(err)
	}
	store, err := kv.NewStore(kv.Config{Backend: kv.BackendBadger, Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	repo := contractDB.NewKVStateRepository(store, nil)

	call := func(name string, src contractDB.AccountReader, repo contractDB.StateRepository) error {
		_, _ = os.Stderr.WriteString("\nmark:" + name + "\n")
		s := &Server{router: &Router{newState: func() (contractDB.StateDB, error) {
			return contractDB.NewContractDBWithAccountSource(src, repo), nil
		}}}
		_, err := s.GetContractCode(context.Background(),
			&proto.GetContractCodeRequest{ContractAddress: "0xcA11bde05977b3631167028862bE2a173976CA11"})
		return err
	}

	if err := call("nocode", accounts{}, repo); status.Code(err) != codes.NotFound {
		t.Errorf("address without code: got %v, want NotFound", err)
	}
	for _, tc := range []struct {
		name  string
		src   accounts
		repo  contractDB.StateRepository
		cause string
	}{
		{"coderead", accounts{}, codeErrRepo{repo}, "badger: read failure"},
		{"accountread", accounts{errors.New("connection refused")}, repo, "connection refused"},
	} {
		err := call(tc.name, tc.src, tc.repo)
		if err == nil || status.Code(err) == codes.NotFound || !strings.Contains(err.Error(), tc.cause) {
			t.Errorf("%s: got %v, want an error other than NotFound that carries %q", tc.name, err, tc.cause)
		}
	}
	_, _ = os.Stderr.WriteString("\nmark:end\n")
}
