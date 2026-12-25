package evmrpc

import (
	"encoding/json"
	"testing"
)

func TestParseBalance(t *testing.T) {
	for in, want := range map[string]string{`"0x0"`: "0", `"0xde0b6b3a7640000"`: "1000000000000000000", `"0xd3c21bcecceda1000000"`: "1000000000000000000000000"} {
		if got, err := parseBalance(json.RawMessage(in)); err != nil || got.String() != want {
			t.Errorf("%s: got %v, %v", in, got, err)
		}
	}
	for _, bad := range []string{`"0x"`, `"12"`, `null`, `{}`} {
		if got, err := parseBalance(json.RawMessage(bad)); err == nil {
			t.Errorf("%s: got %v, want an error", bad, got)
		}
	}
}
