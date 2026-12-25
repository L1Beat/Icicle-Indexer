package evmrpc

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
)

// FetchChargedGasPrices returns each transaction's effectiveGasPrice by hash
// (0x-prefixed, lower case) for the given blocks, using eth_getBlockReceipts.
func (f *Fetcher) FetchChargedGasPrices(blocks []uint32) (map[string]uint64, error) {
	requests := make([]jsonRpcRequest, len(blocks))
	for i, n := range blocks {
		requests[i] = jsonRpcRequest{Jsonrpc: "2.0", Method: "eth_getBlockReceipts",
			Params: []interface{}{fmt.Sprintf("0x%x", n)}, ID: i}
	}
	prices := make(map[string]uint64)
	var mu sync.Mutex
	var wg sync.WaitGroup
	var errs []error
	for _, batch := range chunksOf(requests, f.batchSize) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.rpcLimit <- struct{}{}
			responses, err := f.batchRpcCallSplit(batch)
			<-f.rpcLimit
			var got map[string]uint64
			if err == nil {
				got, err = parseChargedGasPrices(responses, blocks)
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			for h, p := range got {
				prices[h] = p
			}
		}()
	}
	wg.Wait()
	return prices, errors.Join(errs...)
}

// batchRpcCallSplit halves a batch and tries again when the node refuses it with
// "response too large": it caps the size of a whole batch response, so a run of
// full blocks can exceed it.
func (f *Fetcher) batchRpcCallSplit(requests []jsonRpcRequest) ([]jsonRpcResponse, error) {
	responses, err := f.batchRpcCall(requests)
	if err == nil || len(requests) == 1 || !strings.Contains(err.Error(), "response too large") {
		return responses, err
	}
	half := len(requests) / 2
	left, err := f.batchRpcCallSplit(requests[:half])
	if err != nil {
		return nil, err
	}
	right, err := f.batchRpcCallSplit(requests[half:])
	if err != nil {
		return nil, err
	}
	return append(left, right...), nil
}

func parseChargedGasPrices(responses []jsonRpcResponse, blocks []uint32) (map[string]uint64, error) {
	out := make(map[string]uint64)
	for _, r := range responses {
		var receipts []struct {
			TransactionHash   string `json:"transactionHash"`
			EffectiveGasPrice string `json:"effectiveGasPrice"`
		}
		if err := json.Unmarshal(r.Result, &receipts); err != nil {
			return nil, fmt.Errorf("receipts of block %d: %w", blocks[r.ID], err)
		}
		for _, rc := range receipts {
			p, err := strconv.ParseUint(strings.TrimPrefix(rc.EffectiveGasPrice, "0x"), 16, 64)
			if err != nil {
				return nil, fmt.Errorf("block %d tx %s: effectiveGasPrice %q: %w", blocks[r.ID], rc.TransactionHash, rc.EffectiveGasPrice, err)
			}
			out[strings.ToLower(rc.TransactionHash)] = p
		}
	}
	return out, nil
}
