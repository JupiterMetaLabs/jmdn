package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"testing"
)

// blockParamService records what the head-only and nonce methods were asked.
type blockParamService struct {
	finalityService
	nonceBlock   *string
	storageCalls int
	codeCalls    int
	tipErr       error
}

func (s *blockParamService) BlockNumber(ctx context.Context) (*big.Int, error) {
	if s.tipErr != nil {
		return nil, s.tipErr
	}
	return s.finalityService.BlockNumber(ctx)
}

func (s *blockParamService) GetTransactionCount(_ context.Context, _ string, block string) (*big.Int, error) {
	s.nonceBlock = &block
	return big.NewInt(3), nil
}

func (s *blockParamService) GetStorageAt(context.Context, string, string, string) (string, error) {
	s.storageCalls++
	return "0x00", nil
}

func (s *blockParamService) GetCode(context.Context, string, *big.Int) (string, error) {
	s.codeCalls++
	return "0x", nil
}

const bpAddr = "0x00000000000000000000000000000000000000a1"

// eth_getTransactionCount: finality tags resolve to the finalized height; an
// EIP-1898 {blockNumber} object works like the string; null is "omitted";
// {blockHash} and non-string values are invalid params, never "latest".
func TestGetTransactionCount_BlockParamShapes(t *testing.T) {
	ok := []struct {
		name  string
		param any
		want  string
	}{
		{"finalized", "finalized", "0x8"},
		{"safe", "safe", "0x8"},
		{"latest", "latest", "latest"},
		{"hex", "0x5", "0x5"},
		{"eip1898 number", map[string]any{"blockNumber": "0x5"}, "0x5"},
		{"null", nil, ""},
	}
	for _, c := range ok {
		svc := &blockParamService{finalityService: finalityService{head: 10, finalized: 8}}
		resp, _ := NewHandlers(svc).Handle(context.Background(), Request{Method: "eth_getTransactionCount", Params: []any{bpAddr, c.param}, ID: 1})
		if resp.Error != nil || svc.nonceBlock == nil || *svc.nonceBlock != c.want {
			t.Errorf("%s: asked %v (err %+v), want %q", c.name, svc.nonceBlock, resp.Error, c.want)
		}
	}
	bad := []struct {
		name  string
		param any
	}{
		{"eip1898 hash", map[string]any{"blockHash": "0x" + strings.Repeat("ab", 32)}},
		{"object without number", map[string]any{"requireCanonical": true}},
		{"json number", float64(5)},
		{"bool", true},
	}
	for _, c := range bad {
		svc := &blockParamService{finalityService: finalityService{head: 10, finalized: 8}}
		resp, _ := NewHandlers(svc).Handle(context.Background(), Request{Method: "eth_getTransactionCount", Params: []any{bpAddr, c.param}, ID: 1})
		if resp.Error == nil || resp.Error.Code != -32602 || svc.nonceBlock != nil {
			t.Errorf("%s: want -32602 without a backend call, got %+v (asked %v)", c.name, resp, svc.nonceBlock)
		}
	}
	// No finalized block yet: an error, not the head.
	svc := &blockParamService{finalityService: finalityService{head: 10, finalizedErr: errors.New("no finalized block")}}
	resp, _ := NewHandlers(svc).Handle(context.Background(), Request{Method: "eth_getTransactionCount", Params: []any{bpAddr, "finalized"}, ID: 1})
	if resp.Error == nil || svc.nonceBlock != nil {
		t.Fatalf("no finalized block: want an error without a backend call, got %+v", resp)
	}
}

// eth_getStorageAt and eth_getCode answer the head only: latest / pending /
// omitted / the tip's number reach the backend; a past block, a block above
// the tip, a malformed number or an unreadable tip do not.
func TestHeadOnlyMethods_BlockParameter(t *testing.T) {
	type call struct {
		method string
		params []any
	}
	storage := func(b any) call { return call{"eth_getStorageAt", []any{bpAddr, "0x0", b}} }
	code := func(b any) call { return call{"eth_getCode", []any{bpAddr, b}} }

	for _, mk := range []func(any) call{storage, code} {
		for _, b := range []any{"latest", "pending", "", "0xa", "0x0a"} {
			c := mk(b)
			svc := &blockParamService{finalityService: finalityService{head: 10}}
			resp, _ := NewHandlers(svc).Handle(context.Background(), Request{Method: c.method, Params: c.params, ID: 1})
			if resp.Error != nil || svc.storageCalls+svc.codeCalls != 1 {
				t.Errorf("%s %q: want served, got %+v", c.method, b, resp.Error)
			}
		}
		for _, tc := range []struct {
			block    any
			code     int
			contains string
		}{
			{"0x9", -32000, "not available"},
			{"earliest", -32000, "not available"},
			{"0xb", -32000, "not found"},
			{"0x-1", -32602, "invalid block number"},
			{"9", -32602, "invalid block number"},
		} {
			c := mk(tc.block)
			svc := &blockParamService{finalityService: finalityService{head: 10}}
			resp, _ := NewHandlers(svc).Handle(context.Background(), Request{Method: c.method, Params: c.params, ID: 1})
			if resp.Error == nil || resp.Error.Code != tc.code || !strings.Contains(resp.Error.Message, tc.contains) || svc.storageCalls+svc.codeCalls != 0 {
				t.Errorf("%s %q: want %d containing %q without a backend call, got %+v", c.method, tc.block, tc.code, tc.contains, resp.Error)
			}
		}
		c := mk("0x5")
		svc := &blockParamService{finalityService: finalityService{head: 10}, tipErr: errors.New("tip unavailable")}
		resp, _ := NewHandlers(svc).Handle(context.Background(), Request{Method: c.method, Params: c.params, ID: 1})
		if resp.Error == nil || svc.storageCalls+svc.codeCalls != 0 {
			t.Errorf("%s unreadable tip: want an error, got %+v", c.method, resp)
		}
	}
	// The served value is the backend's.
	svc := &blockParamService{finalityService: finalityService{head: 10}}
	resp, _ := NewHandlers(svc).Handle(context.Background(), Request{Method: "eth_getStorageAt", Params: storage("latest").params, ID: 1})
	var got string
	if resp.Result == nil || json.Unmarshal(*resp.Result, &got) != nil || got != "0x00" {
		t.Fatalf("storage result: %+v", resp)
	}
}
