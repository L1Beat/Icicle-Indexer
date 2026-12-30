package cmd

import (
	"context"
	"log"

	"icicle/pkg/chwrapper"
	"icicle/pkg/xchain"
)

// primaryNodeURL is the base URL of the node in the P-Chain entry, which serves
// the X-Chain too. Empty without such an entry.
func primaryNodeURL(configs []ChainConfig) string {
	for _, c := range configs {
		if c.VM == "p" && c.ChainID == 0 {
			return c.RpcURL
		}
	}
	return ""
}

// RunXChainBackfill stores the X-Chain fees from before April 2023. The indexer
// stores the later ones.
func RunXChainBackfill(ctx context.Context, nodeURL, stateFile string) {
	if nodeURL == "" {
		configs, err := LoadConfig("config.yaml")
		if err != nil {
			log.Fatalf("Failed to load config: %v", err)
		}
		if nodeURL = primaryNodeURL(configs); nodeURL == "" {
			log.Fatal("No P-Chain (vm: p) entry found in config.yaml")
		}
	}
	conn, err := chwrapper.Connect()
	if err != nil {
		log.Fatalf("Failed to connect to ClickHouse: %v", err)
	}
	defer conn.Close()
	if err := chwrapper.CreateTables(conn); err != nil {
		log.Fatalf("Failed to create tables: %v", err)
	}
	if err := xchain.Backfill(ctx, conn, xchain.NewClient(nodeURL), stateFile); err != nil {
		log.Fatalf("x-chain-backfill: %v (run it again to continue)", err)
	}
}
