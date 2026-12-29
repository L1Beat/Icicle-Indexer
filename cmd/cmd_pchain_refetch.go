package cmd

import (
	"context"
	"log"

	"icicle/pkg/chwrapper"
	"icicle/pkg/pchainrpc"
	"icicle/pkg/pchainsyncer"
)

// PChainRefetchOptions configures RunPChainRefetch.
type PChainRefetchOptions struct {
	From, To    uint64 // block range, both included
	RPC         string // node base URL, empty for the one in config.yaml
	Step        uint64 // blocks per fetch and insert
	Concurrency int    // parallel block requests
}

// RunPChainRefetch reads P-Chain blocks from the node again and stores their
// transactions again. The live syncer is not affected, and neither is its
// watermark.
func RunPChainRefetch(ctx context.Context, opts PChainRefetchOptions) {
	if opts.From == 0 || opts.To < opts.From || opts.Step == 0 {
		log.Fatal("pchain-refetch: --from must be at least 1, --to at least --from, and --step above 0")
	}
	configs, err := LoadConfig("config.yaml")
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}
	var pcfg *ChainConfig
	for i := range configs {
		if configs[i].VM == "p" {
			pcfg = &configs[i]
			break
		}
	}
	if pcfg == nil {
		log.Fatal("No P-Chain (vm: p) entry found in config.yaml")
	}
	if opts.RPC == "" {
		opts.RPC = pcfg.RpcURL
	}
	conn, err := chwrapper.Connect()
	if err != nil {
		log.Fatalf("Failed to connect to ClickHouse: %v", err)
	}
	defer conn.Close()

	fetcher := pchainrpc.NewFetcher(pchainrpc.FetcherOptions{RpcURL: opts.RPC, MaxConcurrency: opts.Concurrency})
	defer fetcher.Close()
	if err := pchainsyncer.RefetchBlocks(ctx, conn, fetcher, pcfg.ChainID, opts.From, opts.To, opts.Step); err != nil {
		log.Fatalf("pchain-refetch: %v", err)
	}
}
