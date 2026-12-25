package evmrpc

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
)

// BalanceQuery asks for an address's balance after a block.
type BalanceQuery struct {
	Address string // 0x-prefixed
	Block   uint32
}

// FetchBalances returns eth_getBalance for every query, in order.
func (f *Fetcher) FetchBalances(queries []BalanceQuery) ([]*big.Int, error) {
	requests := make([]jsonRpcRequest, len(queries))
	for i, q := range queries {
		requests[i] = jsonRpcRequest{Jsonrpc: "2.0", Method: "eth_getBalance",
			Params: []interface{}{q.Address, fmt.Sprintf("0x%x", q.Block)}, ID: i}
	}
	out := make([]*big.Int, len(queries))
	batches := chunksOf(requests, f.batchSize)
	errs := make([]error, len(batches))
	var wg sync.WaitGroup
	for n, batch := range batches {
		wg.Add(1)
		f.rpcLimit <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-f.rpcLimit }()
			responses, err := f.batchRpcCallSplit(batch)
			if err != nil {
				errs[n] = err
				return
			}
			for _, r := range responses {
				if out[r.ID], err = parseBalance(r.Result); err != nil {
					errs[n] = fmt.Errorf("balance of %s at %d: %w", queries[r.ID].Address, queries[r.ID].Block, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	return out, errors.Join(errs...)
}

func parseBalance(raw json.RawMessage) (*big.Int, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	v, ok := new(big.Int).SetString(strings.TrimPrefix(s, "0x"), 16)
	if !ok || !strings.HasPrefix(s, "0x") {
		return nil, fmt.Errorf("bad balance %q", s)
	}
	return v, nil
}
