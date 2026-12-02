package rpc

import (
	"encoding/json"
	"fmt"
	"testing"

	"gossipnode/gETH/Facade/Service"

	"github.com/ethereum/go-ethereum/common"
)

// A revert is answered like go-ethereum: code 3, the reason in the message,
// the revert data in "data".
func TestFinishRevertError(t *testing.T) {
	data := common.FromHex("08c379a0" +
		"0000000000000000000000000000000000000000000000000000000000000020" +
		"0000000000000000000000000000000000000000000000000000000000000002" +
		"6e6f000000000000000000000000000000000000000000000000000000000000")
	resp, _ := finish(Request{ID: 1}, nil, fmt.Errorf("wrapped: %w", Service.NewRevertError(data)))
	raw, _ := json.Marshal(resp)
	var got struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Data    string `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Error.Code != 3 || got.Error.Message != "execution reverted: no" || got.Error.Data != "0x"+common.Bytes2Hex(data) {
		t.Fatalf("revert response: %s", raw)
	}
	// Other errors are unchanged.
	resp, _ = finish(Request{ID: 1}, nil, fmt.Errorf("boom"))
	if resp.Error.Code != -32000 || resp.Error.Data != nil {
		t.Fatalf("plain error: %+v", resp.Error)
	}
}
