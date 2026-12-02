package rpc

import (
	"context"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

type accessEntry struct {
	method, client string
	code           int
}

// captureAccess replaces the access-line writer for one test.
func captureAccess(t *testing.T) func() []accessEntry {
	t.Helper()
	var (
		mu  sync.Mutex
		got []accessEntry
	)
	prev := accessLog
	t.Cleanup(func() { accessLog = prev })
	accessLog = func(ctx context.Context, method string, resp Response, _ time.Duration) {
		code := 0
		if resp.Error != nil {
			code = resp.Error.Code
		}
		mu.Lock()
		got = append(got, accessEntry{method, clientIPFrom(ctx), code})
		mu.Unlock()
	}
	return func() []accessEntry {
		mu.Lock()
		defer mu.Unlock()
		return append([]accessEntry(nil), got...)
	}
}

// headService answers eth_blockNumber and records the caller IP it saw.
type headService struct {
	finalityService
	mu     sync.Mutex
	client []string
}

func (s *headService) BlockNumber(ctx context.Context) (*big.Int, error) {
	s.mu.Lock()
	s.client = append(s.client, clientIPFrom(ctx))
	s.mu.Unlock()
	return big.NewInt(10), nil
}

// One access line per JSON-RPC call (each batch element too), carrying the
// method, the caller IP and the error code; the caller IP reaches the handler.
func TestAccessLine_PerCallWithClientIP(t *testing.T) {
	gin.SetMode(gin.TestMode)
	entries := captureAccess(t)
	svc := &headService{}
	s := &HTTPServer{h: NewHandlers(svc)} // no gatekeeper: the socket address

	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}`,
		`[{"jsonrpc":"2.0","id":2,"method":"eth_blockNumber","params":[]},
		  {"jsonrpc":"2.0","id":3,"method":"eth_getTransactionCount","params":[]}]`,
	} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		c.Request.RemoteAddr = "198.51.100.7:40000"
		s.handleJSONRPC(c)
	}

	got := entries()
	if len(got) != 3 {
		t.Fatalf("access lines = %d (%+v), want 3", len(got), got)
	}
	codes := map[string]int{}
	for _, e := range got {
		if e.client != "198.51.100.7" {
			t.Errorf("access line client = %q, want 198.51.100.7", e.client)
		}
		codes[e.method] = e.code
	}
	if codes["eth_blockNumber"] != 0 || codes["eth_getTransactionCount"] != -32602 {
		t.Errorf("codes = %v, want eth_blockNumber 0 and eth_getTransactionCount -32602", codes)
	}
	for _, ip := range svc.client {
		if ip != "198.51.100.7" {
			t.Errorf("handler saw client %q, want 198.51.100.7", ip)
		}
	}
}

// The real writer never panics without a recorded client and bounds the
// client-supplied method name.
func TestLogRPCAccess_LongMethodAndNoClient(t *testing.T) {
	logRPCAccess(context.Background(), strings.Repeat("m", 10_000), Response{Error: &Error{Code: -32601}}, time.Millisecond)
}
