package cmd

import (
	"context"
	"log"
	"net"
	"net/url"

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
func RunXChainBackfill(ctx context.Context, peer, file string, dryRun bool) {
	if peer == "" {
		configs, err := LoadConfig("config.yaml")
		if err != nil {
			log.Fatalf("Failed to load config: %v", err)
		}
		u, err := url.Parse(primaryNodeURL(configs))
		if err != nil || u.Hostname() == "" {
			log.Fatal("No P-Chain (vm: p) entry with a node URL found in config.yaml")
		}
		peer = net.JoinHostPort(u.Hostname(), "9651")
	}
	conn, err := chwrapper.Connect()
	if err != nil {
		log.Fatalf("Failed to connect to ClickHouse: %v", err)
	}
	defer conn.Close()
	if err := chwrapper.CreateTables(conn); err != nil {
		log.Fatalf("Failed to create tables: %v", err)
	}
	if err := xchain.Backfill(ctx, conn, peer, file, dryRun); err != nil {
		log.Fatalf("x-chain-backfill: %v", err)
	}
}
