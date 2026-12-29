package rpc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"gossipnode/gETH/Facade/Service"
	"gossipnode/gETH/Facade/Service/Types"
)

// didService answers DIDAccount from a fixed record; any other call panics
// (nil embedded interface), so the handler is shown to make no other call.
type didService struct {
	Service.Service
	rec   *Types.DIDRecord
	err   error
	calls int
	asked string
}

func (s *didService) DIDAccount(_ context.Context, did string) (*Types.DIDRecord, error) {
	s.calls++
	s.asked = did
	return s.rec, s.err
}

func callGetDID(t *testing.T, svc Service.Service, params ...any) Response {
	t.Helper()
	resp, _ := NewHandlers(svc).Handle(context.Background(), Request{Jsonrpc: "2.0", Method: "jmdt_getDID", Params: params, ID: 1})
	if resp.Error == nil && resp.Result == nil {
		t.Fatalf("no result and no error: %+v", resp)
	}
	return resp
}

const testDID = "did:jmdt:metamask:0x930Bb547D78d08114732977e80763B2E145f0E39"

func TestGetDID_Found(t *testing.T) {
	svc := &didService{rec: &Types.DIDRecord{
		DID:         testDID,
		Address:     "0x930Bb547D78d08114732977e80763B2E145f0E39",
		AccountType: "did",
		Created:     time.Date(2026, 12, 10, 8, 30, 0, 0, time.UTC),
		Updated:     time.Date(2026, 12, 16, 9, 0, 5, 0, time.UTC),
	}}
	asked := strings.ToLower(testDID)
	resp := callGetDID(t, svc, asked)
	if resp.Error != nil {
		t.Fatalf("unexpected error %+v", resp.Error)
	}
	want := `{"did":"` + testDID + `","address":"0x930Bb547D78d08114732977e80763B2E145f0E39","accountType":"did","created":"2026-12-10T08:30:00Z","updated":"2026-12-16T09:00:05Z"}`
	if string(*resp.Result) != want {
		t.Fatalf("result %s\nwant   %s", string(*resp.Result), want)
	}
	if svc.calls != 1 || svc.asked != asked {
		t.Fatalf("service called %d times with %q, want once with %q", svc.calls, svc.asked, asked)
	}
}

// Times the node did not store are left out, not sent as the zero time.
func TestGetDID_NoTimes(t *testing.T) {
	svc := &didService{rec: &Types.DIDRecord{DID: "did:jmdn:0xabc", Address: "0x0000000000000000000000000000000000000ABC", AccountType: "did"}}
	resp := callGetDID(t, svc, "did:jmdn:0xabc")
	want := `{"did":"did:jmdn:0xabc","address":"0x0000000000000000000000000000000000000ABC","accountType":"did"}`
	if resp.Error != nil || string(*resp.Result) != want {
		t.Fatalf("got %+v / %s, want %s", resp.Error, string(*resp.Result), want)
	}
}

func TestGetDID_NotFoundIsNull(t *testing.T) {
	svc := &didService{}
	resp := callGetDID(t, svc, testDID)
	if resp.Error != nil || string(*resp.Result) != "null" {
		t.Fatalf("want result null, got %+v", resp)
	}
}

// A read failure is an error, never null: null would tell a resolver that
// the DID does not exist.
func TestGetDID_ReadErrorIsNotNull(t *testing.T) {
	svc := &didService{err: errors.New("pq: connection refused")}
	resp := callGetDID(t, svc, testDID)
	if resp.Error == nil || resp.Error.Code != -32000 {
		t.Fatalf("want -32000, got %+v", resp)
	}
}

func TestGetDID_BadParams(t *testing.T) {
	cases := []struct {
		name   string
		params []any
	}{
		{"none", nil},
		{"number", []any{42}},
		{"empty", []any{""}},
		{"address", []any{"0x930Bb547D78d08114732977e80763B2E145f0E39"}},
		{"no did prefix", []any{"jmdt:metamask:0x930Bb547D78d08114732977e80763B2E145f0E39"}},
		{"space", []any{"did:jmdt:meta mask:0x1"}},
		{"newline", []any{"did:jmdt:metamask:0x1\n"}},
		{"non-ascii", []any{"did:jmdt:métamask:0x1"}},
		{"too long", []any{"did:" + strings.Repeat("a", maxDIDParamLen)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			svc := &didService{}
			resp := callGetDID(t, svc, c.params...)
			if resp.Error == nil || resp.Error.Code != -32602 {
				t.Fatalf("want -32602, got %+v", resp)
			}
			if svc.calls != 0 {
				t.Fatalf("service called for bad params")
			}
		})
	}
}

func TestGetDID_MaxLengthAccepted(t *testing.T) {
	did := "did:" + strings.Repeat("a", maxDIDParamLen-len("did:"))
	svc := &didService{}
	resp := callGetDID(t, svc, did)
	if resp.Error != nil || svc.calls != 1 {
		t.Fatalf("want a lookup for a %d-byte DID, got %+v", len(did), resp)
	}
}

// A revoked DID carries "deactivated": true; an active one leaves the field
// out (TestGetDID_Found shows the bytes are unchanged).
func TestGetDID_Deactivated(t *testing.T) {
	svc := &didService{rec: &Types.DIDRecord{
		DID:         "did:jmdt:superj:0x06516aE1375B691e3c45aE62658627CF3aada181",
		Address:     "0x06516aE1375B691e3c45aE62658627CF3aada181",
		AccountType: "did",
		Created:     time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC),
		Deactivated: true,
	}}
	resp := callGetDID(t, svc, "did:jmdt:superj:0x06516aE1375B691e3c45aE62658627CF3aada181")
	want := `{"did":"did:jmdt:superj:0x06516aE1375B691e3c45aE62658627CF3aada181","address":"0x06516aE1375B691e3c45aE62658627CF3aada181","accountType":"did","created":"2026-07-01T10:00:00Z","deactivated":true}`
	if resp.Error != nil || string(*resp.Result) != want {
		t.Fatalf("got %+v / %s, want %s", resp.Error, string(*resp.Result), want)
	}
}
