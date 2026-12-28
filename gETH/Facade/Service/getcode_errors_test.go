package Service

import (
	"context"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gossipnode/SmartContract/pkg/client"
	"gossipnode/SmartContract/proto"
	"gossipnode/config/settings"
	"gossipnode/gETH/Facade/Service/Types"
)

// codeServer answers GetContractCode with a fixed gRPC status, after wait.
type codeServer struct {
	proto.UnimplementedSmartContractServiceServer
	code codes.Code
	wait time.Duration
}

func (f codeServer) GetContractCode(context.Context, *proto.GetContractCodeRequest) (*proto.GetContractCodeResponse, error) {
	time.Sleep(f.wait)
	return nil, status.Error(f.code, "test failure")
}

// Only NotFound means "no code". Any other failed read must be an error from
// eth_getCode and eth_estimateGas, never "0x" or a plain-transfer estimate.
func TestGetCodeOnlyNotFoundIsNoCode(t *testing.T) {
	const addr = "0x2222222222222222222222222222222222222222"
	ctx := context.Background()
	for _, c := range []codes.Code{codes.NotFound, codes.Internal, codes.Unknown, codes.DeadlineExceeded} {
		s := &ServiceImpl{ChainIDValue: 7000700, scClient: client.NewInProcess(codeServer{code: c})}
		code, err := s.GetCode(ctx, addr, nil)
		if c == codes.NotFound {
			if err != nil || code != "0x" {
				t.Fatalf("NotFound: GetCode = %q, %v; want \"0x\", nil", code, err)
			}
			continue
		}
		if err == nil {
			t.Fatalf("%v: GetCode = %q, nil; want an error", c, code)
		}
		if est, err := s.EstimateGas(ctx, Types.CallMsg{From: addr, To: addr, Data: []byte{0xa9, 0x05}}); err == nil {
			t.Fatalf("%v: EstimateGas = %d, nil; want an error", c, est)
		}
	}
}

const getCodeLogChild = "JMDN_TEST_FACADE_GETCODE_CHILD"

// getCodeLogCases are the failed reads of TestGetCodeFailureLogLevels. want is
// the level of the facade's one line, "" for none at WARN or above.
var getCodeLogCases = []struct {
	name    string
	srv     codeServer
	limit   time.Duration // this node's own limit
	request func() (context.Context, context.CancelFunc)
	want    string
	err     error
}{
	{"notfound", codeServer{code: codes.NotFound}, time.Minute, noLimit, "", nil},
	// The contract service logs these at ERROR itself, so the facade must not
	// (SmartContract/internal/router/getcode_errors_test.go).
	{"internal", codeServer{code: codes.Internal}, time.Minute, noLimit, "WARN", errContractCodeRead},
	{"service-timeout", codeServer{code: codes.DeadlineExceeded}, time.Minute, noLimit, "WARN", errContractCodeRead},
	{"caller-cancel", codeServer{wait: 200 * time.Millisecond}, time.Minute, cancelSoon, "", errCodeRequestEnded},
	{"caller-deadline", codeServer{wait: 200 * time.Millisecond}, time.Minute, shortDeadline, "", errCodeRequestEnded},
	{"node-limit", codeServer{wait: 200 * time.Millisecond}, 20 * time.Millisecond, noLimit, "ERROR", errContractCodeRead},
}

func noLimit() (context.Context, context.CancelFunc) {
	return context.WithCancel(context.Background())
}

func cancelSoon() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	return ctx, cancel
}

func shortDeadline() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 20*time.Millisecond)
}

// A failed code read is one ERROR line in all: the contract service's, or the
// facade's when this node's own limit ran out. A caller that cancels or runs
// out of its own time writes none. The logger is one per process, so a child
// process makes the calls and the parent reads its output.
func TestGetCodeFailureLogLevels(t *testing.T) {
	if os.Getenv(getCodeLogChild) != "" {
		getCodeLogCalls(t)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestGetCodeFailureLogLevels$", "-test.v")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), getCodeLogChild+"=1", "JMDN_LOGGING_LEVEL=warn",
		// The host's own logging settings must not change what is read here.
		"JMDN_LOGGING_CONSOLE_ENABLED=true", "JMDN_LOGGING_CONSOLE_FORMAT=systemd",
		"JMDN_LOGGING_FILE_ENABLED=false", "JMDN_LOGGING_OTEL_ENABLED=false")
	raw, err := cmd.CombinedOutput()
	out := string(raw)
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	line := regexp.MustCompile(`(WARN|ERROR|CRITICAL|FATAL)\S*\t`)
	for _, tc := range getCodeLogCases {
		for _, method := range []string{"getcode", "estimategas"} {
			mark := "mark:" + tc.name + "/" + method + "\n"
			_, rest, ok1 := strings.Cut(out, mark)
			part, _, ok2 := strings.Cut(rest, "mark:")
			if !ok1 || !ok2 {
				t.Fatalf("mark %q not found in:\n%s", mark, out)
			}
			var got []string
			for _, m := range line.FindAllStringSubmatch(part, -1) {
				got = append(got, m[1])
			}
			if strings.Join(got, ",") != tc.want {
				t.Errorf("%s/%s: logged %v, want %q; output:\n%s", tc.name, method, got, tc.want, part)
			}
		}
	}
}

func getCodeLogCalls(t *testing.T) {
	if _, err := settings.Load(); err != nil {
		t.Fatal(err)
	}
	const addr = "0x2222222222222222222222222222222222222222"
	for _, tc := range getCodeLogCases {
		contractReadTimeout = tc.limit
		s := &ServiceImpl{ChainIDValue: 7000700, scClient: client.NewInProcess(tc.srv)}

		_, _ = os.Stderr.WriteString("\nmark:" + tc.name + "/getcode\n")
		ctx, cancel := tc.request()
		if _, err := s.GetCode(ctx, addr, nil); err != tc.err {
			t.Errorf("%s: GetCode error = %v, want %v", tc.name, err, tc.err)
		}
		cancel()

		_, _ = os.Stderr.WriteString("\nmark:" + tc.name + "/estimategas\n")
		if tc.err == nil {
			continue // a plain transfer; its estimate reads the account store
		}
		ctx, cancel = tc.request()
		if est, err := s.EstimateGas(ctx, Types.CallMsg{From: addr, To: addr, Data: []byte{0xa9, 0x05}}); err != tc.err {
			t.Errorf("%s: EstimateGas = %d, %v, want error %v", tc.name, est, err, tc.err)
		}
		cancel()
	}
	_, _ = os.Stderr.WriteString("\nmark:end\n")
}
