package evmrpc

import (
	"encoding/json"
	"testing"
)

func TestParseChargedGasPrices(t *testing.T) {
	res := func(s string) []jsonRpcResponse { return []jsonRpcResponse{{ID: 0, Result: json.RawMessage(s)}} }
	got, err := parseChargedGasPrices(res(`[{"transactionHash":"0xAB","effectiveGasPrice":"0x526ffcc9c","gasUsed":"0x1"}]`), []uint32{5})
	if err != nil || got["0xab"] != 22129134748 {
		t.Fatalf("got %v, %v", got, err)
	}
	for _, bad := range []string{`[{"transactionHash":"0xab"}]`, `{"x":1}`} {
		if _, err := parseChargedGasPrices(res(bad), []uint32{5}); err == nil {
			t.Errorf("%s: want an error", bad)
		}
	}
}
