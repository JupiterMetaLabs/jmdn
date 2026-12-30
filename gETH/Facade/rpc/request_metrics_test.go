package rpc

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"

	"gossipnode/metrics"
)

// dispatcherMethods returns the string cases of the switch on req.Method in
// Handlers.handle, read from handlers.go.
func dispatcherMethods(t *testing.T) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "handlers.go", nil, 0)
	if err != nil {
		t.Fatalf("parse handlers.go: %v", err)
	}
	var methods []string
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "handle" || fn.Recv == nil {
			continue
		}
		for _, st := range fn.Body.List {
			sw, ok := st.(*ast.SwitchStmt)
			if !ok {
				continue
			}
			sel, ok := sw.Tag.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Method" {
				continue
			}
			for _, c := range sw.Body.List {
				for _, e := range c.(*ast.CaseClause).List {
					lit, ok := e.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						t.Fatalf("non-literal case %T in the method switch: extend knownRPCMethods by hand and this test", e)
					}
					s, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatalf("unquote %s: %v", lit.Value, err)
					}
					methods = append(methods, s)
				}
			}
		}
	}
	if len(methods) == 0 {
		t.Fatal("no method switch found in Handlers.handle")
	}
	sort.Strings(methods)
	return methods
}

// The metric's method set is exactly the dispatcher's, so no handled method
// lands in "other" and no unhandled name gets its own series.
func TestKnownRPCMethods_MatchDispatcher(t *testing.T) {
	got := make([]string, 0, len(knownRPCMethods))
	for m := range knownRPCMethods {
		got = append(got, m)
	}
	sort.Strings(got)
	want := dispatcherMethods(t)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("knownRPCMethods = %v\ndispatcher cases = %v", got, want)
	}
}

func TestRPCMethodLabel_BoundsUnknown(t *testing.T) {
	for _, m := range []string{"eth_call", "jmdt_getDID", "debug_traceTransaction"} {
		if got := rpcMethodLabel(m); got != m {
			t.Errorf("rpcMethodLabel(%q) = %q, want itself", m, got)
		}
	}
	for _, m := range []string{"", "eth_subscribe", "ETH_CALL", "txpool_content", strings.Repeat("x", 10_000)} {
		if got := rpcMethodLabel(m); got != metrics.OtherLabel {
			t.Errorf("rpcMethodLabel(%.20q) = %q, want %q", m, got, metrics.OtherLabel)
		}
	}
}

func TestRPCOutcome_Mapping(t *testing.T) {
	cases := []struct {
		code int
		want string
	}{
		{3, metrics.RPCOutcomeReverted},
		{-32700, metrics.RPCOutcomeClientError},
		{-32600, metrics.RPCOutcomeClientError},
		{-32601, metrics.RPCOutcomeClientError},
		{-32602, metrics.RPCOutcomeClientError},
		{errMethodNotAvailable, metrics.RPCOutcomeClientError},
		{-32005, metrics.RPCOutcomeClientError},
		{-32603, metrics.RPCOutcomeServerError},
		{-32000, metrics.RPCOutcomeError},
		{-1, metrics.RPCOutcomeError},
	}
	if got := rpcOutcome(Response{}); got != metrics.RPCOutcomeOK {
		t.Errorf("rpcOutcome(no error) = %q, want ok", got)
	}
	for _, c := range cases {
		if got := rpcOutcome(Response{Error: &Error{Code: c.code}}); got != c.want {
			t.Errorf("rpcOutcome(code %d) = %q, want %q", c.code, got, c.want)
		}
	}
}

func histogramCount(t *testing.T, method string) uint64 {
	t.Helper()
	var m dto.Metric
	if err := metrics.RPCRequestDuration.WithLabelValues(method).(prometheus.Metric).Write(&m); err != nil {
		t.Fatalf("write histogram: %v", err)
	}
	return m.GetHistogram().GetSampleCount()
}

// Each batch member is one call in the counter and one observation in the
// histogram, recorded under its bounded method label and its outcome.
func TestObserveRPC_SingleAndBatchCountedPerCall(t *testing.T) {
	gin.SetMode(gin.TestMode)
	captureAccess(t) // keep the access line out of the test output
	s := &HTTPServer{h: NewHandlers(&headService{})}

	okBefore := testutil.ToFloat64(metrics.RPCRequestsCounter.WithLabelValues("eth_blockNumber", metrics.RPCOutcomeOK))
	badBefore := testutil.ToFloat64(metrics.RPCRequestsCounter.WithLabelValues("eth_getTransactionCount", metrics.RPCOutcomeClientError))
	otherBefore := testutil.ToFloat64(metrics.RPCRequestsCounter.WithLabelValues(metrics.OtherLabel, metrics.RPCOutcomeClientError))
	histBefore := histogramCount(t, "eth_blockNumber")

	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}`,
		`[{"jsonrpc":"2.0","id":2,"method":"eth_blockNumber","params":[]},
		  {"jsonrpc":"2.0","id":3,"method":"eth_getTransactionCount","params":[]},
		  {"jsonrpc":"2.0","id":4,"method":"no_such_method_123","params":[]}]`,
	} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		s.handleJSONRPC(c)
	}

	if d := testutil.ToFloat64(metrics.RPCRequestsCounter.WithLabelValues("eth_blockNumber", metrics.RPCOutcomeOK)) - okBefore; d != 2 {
		t.Errorf("eth_blockNumber ok delta = %v, want 2", d)
	}
	if d := testutil.ToFloat64(metrics.RPCRequestsCounter.WithLabelValues("eth_getTransactionCount", metrics.RPCOutcomeClientError)) - badBefore; d != 1 {
		t.Errorf("eth_getTransactionCount client_error delta = %v, want 1", d)
	}
	if d := testutil.ToFloat64(metrics.RPCRequestsCounter.WithLabelValues(metrics.OtherLabel, metrics.RPCOutcomeClientError)) - otherBefore; d != 1 {
		t.Errorf("other client_error delta = %v, want 1", d)
	}
	if d := histogramCount(t, "eth_blockNumber") - histBefore; d != 2 {
		t.Errorf("eth_blockNumber duration observations delta = %d, want 2", d)
	}
}

// The unknown method never gets a series of its own.
func TestObserveRPC_NoSeriesForUnknownMethod(t *testing.T) {
	observeRPC("garbage_method_xyz", Response{Error: &Error{Code: -32601}}, time.Millisecond)
	ch := make(chan prometheus.Metric, 1024)
	metrics.RPCRequestsCounter.Collect(ch)
	close(ch)
	for m := range ch {
		var d dto.Metric
		if err := m.Write(&d); err != nil {
			t.Fatal(err)
		}
		for _, lp := range d.GetLabel() {
			if lp.GetName() == "method" && lp.GetValue() == "garbage_method_xyz" {
				t.Fatal("unknown method got its own series")
			}
		}
	}
}

// A handler panic is counted as server_error and still reaches the caller's
// recovery, which answers -32603 as before.
func TestObserveRPC_PanicCountedAsServerError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	before := testutil.ToFloat64(metrics.RPCRequestsCounter.WithLabelValues("eth_sendRawTransaction", metrics.RPCOutcomeServerError))

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/",
		strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"eth_sendRawTransaction","params":["0x01"]}`))
	s := &HTTPServer{h: NewHandlers(panicService{})}
	s.handleJSONRPC(c)

	if !strings.Contains(rec.Body.String(), "-32603") {
		t.Fatalf("answer = %s, want a -32603 internal error", rec.Body.String())
	}
	if d := testutil.ToFloat64(metrics.RPCRequestsCounter.WithLabelValues("eth_sendRawTransaction", metrics.RPCOutcomeServerError)) - before; d != 1 {
		t.Errorf("eth_sendRawTransaction server_error delta = %v, want 1", d)
	}
}
