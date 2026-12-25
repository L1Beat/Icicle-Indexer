package evmrpc

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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

// A node that caps batch responses answers the calls past the cap with an error.
func TestFetchChargedGasPricesSplitsLargeBatches(t *testing.T) {
	var limit, calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var reqs []jsonRpcRequest
		if err := json.NewDecoder(r.Body).Decode(&reqs); err != nil {
			t.Error(err)
		}
		var out []string
		for i, q := range reqs {
			if int64(i) >= limit.Load() {
				out = append(out, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"error":{"code":-32003,"message":"response too large"}}`, q.ID))
				continue
			}
			out = append(out, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":[{"transactionHash":"%s","effectiveGasPrice":"%s"}]}`, q.ID, q.Params[0], q.Params[0]))
		}
		fmt.Fprintf(w, "[%s]", strings.Join(out, ","))
	}))
	defer srv.Close()
	f := NewFetcher(FetcherOptions{RpcURL: srv.URL, MaxConcurrency: 2, BatchSize: 100, DebugBatchSize: 1, RetryDelay: time.Millisecond})
	defer f.Close()
	blocks := make([]uint32, 150)
	for i := range blocks {
		blocks[i] = uint32(1000 + i)
	}

	limit.Store(30)
	got, err := f.FetchChargedGasPrices(blocks)
	if err != nil || len(got) != len(blocks) {
		t.Fatalf("got %d prices, %v", len(got), err)
	}
	for _, n := range blocks {
		if got[fmt.Sprintf("0x%x", n)] != uint64(n) {
			t.Fatalf("block %d: got %d", n, got[fmt.Sprintf("0x%x", n)])
		}
	}

	// A single block the node refuses is an error, not a missing price.
	limit.Store(0)
	calls.Store(0)
	if _, err := f.FetchChargedGasPrices(blocks[:4]); err == nil || !strings.Contains(err.Error(), "response too large") {
		t.Fatalf("want the node's error, got %v", err)
	}
	if calls.Load() != 3 { // 4 blocks, 2, 1
		t.Errorf("%d calls, want 3", calls.Load())
	}
}
