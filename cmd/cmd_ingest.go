package cmd

import (
	"context"
	"icicle/pkg/cache"
	"icicle/pkg/chwrapper"
	"icicle/pkg/registrysyncer"
	"icicle/pkg/xchain"
	"log"
	"log/slog"
	"sync"
	"time"
)

// ingestShutdownGrace bounds how long we wait for syncers to stop gracefully
// before exiting anyway. Kept below systemd's default TimeoutStopSec (90s) so a
// wedged ClickHouse pool can't make `systemctl restart` hang for the full
// timeout: we exit cleanly and the restart is fast (writes are idempotent and
// resume from the watermark).
const ingestShutdownGrace = 30 * time.Second

func RunIngest(ctx context.Context, fast bool, rpcCache bool) {
	if fast {
		slog.Info("Starting ingest in FAST mode (indexers disabled)")
	} else {
		slog.Info("Starting ingest")
	}

	// Load configuration from YAML
	configs, err := LoadConfig("config.yaml")
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	if len(configs) == 0 {
		log.Fatal("No chain configurations found in config.yaml")
	}

	// Connect to ClickHouse
	conn, err := chwrapper.Connect()
	if err != nil {
		log.Fatalf("Failed to connect to ClickHouse: %v", err)
	}
	defer conn.Close()

	err = chwrapper.CreateTables(conn)
	if err != nil {
		log.Fatalf("Failed to create tables: %v", err)
	}

	// Contract reads for owners and risk go to our own C-Chain node when it is
	// configured, not the rate-limited public RPC.
	for _, c := range configs {
		if c.VM == "evm" && c.ChainID == 43114 {
			registrysyncer.SetCChainRPC(c.RpcURL)
		}
	}

	// Sync L1 Registry and validator manager owners at startup (in background)
	go func() {
		if err := registrysyncer.SyncRegistry(ctx, conn); err != nil {
			slog.Error("Failed to sync L1 registry", "error", err)
		}
		if err := registrysyncer.SyncValidatorManagerOwners(ctx, conn); err != nil {
			slog.Error("Failed to sync validator manager owners", "error", err)
		}
		if err := registrysyncer.SyncChainRisk(ctx, conn); err != nil {
			slog.Error("Failed to sync chain risk", "error", err)
		}
	}()

	var wg sync.WaitGroup
	var syncers []Syncer

	// Start a syncer for each chain
	for _, cfg := range configs {
		// The on-disk RPC cache is a full second copy of every fetched block
		// (2.5 TB after indexing C-Chain from genesis). It only pays off for a
		// resync, so it is opt-in via --rpc-cache; the fetchers run without it.
		var cacheInstance *cache.Cache
		if rpcCache {
			c, err := cache.New("./rpc_cache", cfg.ChainID)
			if err != nil {
				log.Fatalf("Failed to create cache for chain %d: %v", cfg.ChainID, err)
			}
			defer c.Close()
			cacheInstance = c
		}

		// Create syncer based on VM type
		syncer, err := CreateSyncer(cfg, conn, cacheInstance, fast)
		if err != nil {
			log.Fatalf("Failed to create syncer for chain %d (%s): %v", cfg.ChainID, cfg.VM, err)
		}
		syncers = append(syncers, syncer)

		wg.Add(1)
		go func(s Syncer, chainID uint32, chainName string) {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("PANIC RECOVERED", "chain_id", chainID, "error", r)
				}
				slog.Info("Syncer goroutine exiting", "chain_id", chainID)
				wg.Done()
			}()
			if err := s.Start(); err != nil {
				slog.Error("Failed to start syncer", "chain_id", chainID, "chain_name", chainName, "error", err)
			}
			s.Wait()
			slog.Info("Wait() returned - syncer stopped", "chain_id", chainID)
		}(syncer, cfg.ChainID, cfg.Name)

		slog.Info("Started syncer", "chain_id", cfg.ChainID, "chain_name", cfg.Name, "vm", cfg.VM)
	}

	// X-Chain fees, from the node that serves the P-Chain.
	if url := primaryNodeURL(configs); url != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			xchain.Sync(ctx, conn, xchain.NewClient(url))
		}()
	}

	// Wait for shutdown signal
	<-ctx.Done()
	slog.Info("Shutdown signal received - stopping all syncers")

	// Stop all syncers gracefully, but under an overall deadline. A wedged
	// ClickHouse pool can make a syncer's final flush block, and without a cap
	// the whole stop sequence hangs until systemd SIGKILLs us. Bounding it lets
	// the process exit promptly instead (see ingestShutdownGrace).
	stopped := make(chan struct{})
	go func() {
		for _, s := range syncers {
			s.Stop()
		}
		wg.Wait()
		close(stopped)
	}()

	select {
	case <-stopped:
		slog.Info("All syncers stopped - RunIngest() returning")
	case <-time.After(ingestShutdownGrace):
		slog.Warn("Shutdown timed out waiting for syncers, exiting anyway", "grace", ingestShutdownGrace)
	}
}
