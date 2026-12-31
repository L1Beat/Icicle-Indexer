package main

import (
	"context"
	"icicle/cmd"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/joho/godotenv"
	"github.com/spf13/cobra"
)

func main() {
	_ = godotenv.Load()

	// Configure slog as the default logger
	// Use JSON in production (LOG_FORMAT=json), text otherwise
	if os.Getenv("LOG_FORMAT") == "json" {
		slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug})))
	} else {
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug})))
	}

	// Ignore SIGPIPE - common in network servers when clients disconnect
	signal.Ignore(syscall.SIGPIPE)

	// Create a cancellable root context for graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Catch fatal signals and cancel context for graceful shutdown
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	go func() {
		sig := <-sigChan
		slog.Info("Signal received, initiating graceful shutdown", "signal", sig)
		cancel()
	}()

	root := &cobra.Command{Use: "clickhouse-ingest"}

	wipeCmd := &cobra.Command{
		Use:   "wipe",
		Short: "Drop calculated tables (keeps raw_* and sync_watermark)",
		Run: func(command *cobra.Command, args []string) {
			all, _ := command.Flags().GetBool("all")
			chainID, _ := command.Flags().GetUint32("chain")
			pchain, _ := command.Flags().GetBool("pchain")
			cmd.RunWipe(all, chainID, pchain)
		},
	}
	wipeCmd.Flags().Bool("all", false, "Drop all tables including raw_* tables")
	wipeCmd.Flags().Uint32("chain", 0, "Wipe data for a specific chain ID only")
	wipeCmd.Flags().Bool("pchain", false, "Wipe P-chain calculated tables (validator history, fee stats, subnets)")

	ingestCmd := &cobra.Command{
		Use:   "ingest",
		Short: "Start the continuous ingestion process",
		Run: func(command *cobra.Command, args []string) {
			fast, _ := command.Flags().GetBool("fast")
			rpcCache, _ := command.Flags().GetBool("rpc-cache")
			cmd.RunIngest(ctx, fast, rpcCache)
		},
	}
	ingestCmd.Flags().Bool("fast", false, "Skip all indexers (incremental and metrics)")
	ingestCmd.Flags().Bool("rpc-cache", false, "Write fetched blocks to ./rpc_cache (speeds up a later resync; costs ~25 KB per block on disk)")

	apiCmd := &cobra.Command{
		Use:   "api",
		Short: "Start the HTTP API server",
		Run: func(command *cobra.Command, args []string) {
			opts := cmd.DefaultAPIOptions()
			opts.Port, _ = command.Flags().GetInt("port")
			opts.RateLimitPerMin, _ = command.Flags().GetInt("rate-limit")
			opts.RateLimitBurst, _ = command.Flags().GetInt("burst")
			trustedProxies, _ := command.Flags().GetString("trusted-proxies")
			opts.TrustedProxies = cmd.ParseCSVFlag(trustedProxies)
			opts.ExemptLoopback, _ = command.Flags().GetBool("exempt-loopback")
			opts.MetricsToken, _ = command.Flags().GetString("metrics-token")
			opts.WSMaxConnections, _ = command.Flags().GetInt("ws-max-connections")
			opts.WSMaxConnectionsPerIP, _ = command.Flags().GetInt("ws-max-connections-per-ip")
			opts.WSMaxConnectionsPerChain, _ = command.Flags().GetInt("ws-max-connections-per-chain")
			cmd.RunAPI(ctx, opts)
		},
	}
	apiCmd.Flags().Int("port", 8080, "Port to listen on")
	apiCmd.Flags().Int("rate-limit", 180, "Rate limit requests per minute per IP")
	apiCmd.Flags().Int("burst", 30, "Rate limit burst size")
	apiCmd.Flags().String("trusted-proxies", "", "Comma-separated trusted proxy IPs/CIDRs for X-Forwarded-For/X-Real-IP")
	apiCmd.Flags().Bool("exempt-loopback", true, "Skip rate limiting for same-box direct callers (loopback peer, no forwarding header)")
	apiCmd.Flags().String("metrics-token", os.Getenv("ICICLE_METRICS_TOKEN"), "Bearer token required to enable and access /metrics")
	apiCmd.Flags().Int("ws-max-connections", 1000, "Maximum concurrent WebSocket connections")
	apiCmd.Flags().Int("ws-max-connections-per-ip", 20, "Maximum concurrent WebSocket connections per client IP")
	apiCmd.Flags().Int("ws-max-connections-per-chain", 250, "Maximum concurrent WebSocket connections per chain")

	lendingCmd := &cobra.Command{
		Use:   "lending",
		Short: "Start the lending liquidation-risk engine (Aave v3 + Benqi)",
		Run: func(command *cobra.Command, args []string) {
			opts := cmd.DefaultLendingOptions()
			cid, _ := command.Flags().GetUint32("chain")
			opts.ChainID = cid
			if v, _ := command.Flags().GetString("archive-rpc"); v != "" {
				opts.ArchiveRPC = v
			}
			if v, _ := command.Flags().GetString("fallback-rpc"); v != "" {
				opts.FallbackRPC = v
			}
			opts.AaveProvider, _ = command.Flags().GetString("aave-provider")
			opts.BenqiComptroller, _ = command.Flags().GetString("benqi-comptroller")
			opts.DiscoveryBatch, _ = command.Flags().GetUint64("discovery-batch")
			opts.ParamsRefreshHours, _ = command.Flags().GetInt("params-refresh-hours")
			opts.MetricsPort, _ = command.Flags().GetInt("metrics-port")
			cmd.RunLending(ctx, opts)
		},
	}
	lendingCmd.Flags().Uint32("chain", 43114, "EVM chain ID to track")
	lendingCmd.Flags().String("archive-rpc", os.Getenv("ICICLE_ARCHIVE_RPC"), "Archive node RPC URL (required)")
	lendingCmd.Flags().String("fallback-rpc", os.Getenv("ICICLE_FALLBACK_RPC"), "Optional public RPC fallback")
	lendingCmd.Flags().String("aave-provider", "", "Aave v3 PoolAddressesProvider (default: canonical Avalanche)")
	lendingCmd.Flags().String("benqi-comptroller", "", "Benqi Comptroller (default: canonical Avalanche)")
	lendingCmd.Flags().Uint64("discovery-batch", 5000, "Blocks per discovery batch")
	lendingCmd.Flags().Int("params-refresh-hours", 6, "Hours between protocol parameter refreshes")
	lendingCmd.Flags().Int("metrics-port", 9092, "Port for the Prometheus /metrics endpoint (0 to disable)")

	kmeasureCmd := &cobra.Command{
		Use:   "kmeasure",
		Short: "Read-only Stage 1 K-measurement: profitable liquidations after costs",
		Run: func(command *cobra.Command, args []string) {
			opts := cmd.DefaultKMeasureOptions()
			cid, _ := command.Flags().GetUint32("chain")
			opts.ChainID = cid
			if v, _ := command.Flags().GetString("feed-url"); v != "" {
				opts.FeedBaseURL = v
			}
			if v, _ := command.Flags().GetString("archive-rpc"); v != "" {
				opts.ArchiveRPC = v
			}
			if v, _ := command.Flags().GetString("fallback-rpc"); v != "" {
				opts.FallbackRPC = v
			}
			opts.IntervalMinutes, _ = command.Flags().GetInt("interval-min")
			opts.GasUnits, _ = command.Flags().GetUint64("gas-units")
			opts.MinProfitUSD, _ = command.Flags().GetFloat64("min-profit-usd")
			opts.FlashFeeBps, _ = command.Flags().GetUint64("flash-fee-bps")
			opts.MinDebtBase, _ = command.Flags().GetString("min-debt-base")
			opts.Persist, _ = command.Flags().GetBool("persist")
			cmd.RunKMeasure(ctx, opts)
		},
	}
	kmeasureCmd.Flags().Uint32("chain", 43114, "EVM chain ID")
	kmeasureCmd.Flags().String("feed-url", "https://api.l1beat.io/api/v1/data/evm/43114/lending", "Lending feed base URL")
	kmeasureCmd.Flags().String("archive-rpc", os.Getenv("ICICLE_ARCHIVE_RPC"), "Archive node RPC URL (required)")
	kmeasureCmd.Flags().String("fallback-rpc", os.Getenv("ICICLE_FALLBACK_RPC"), "Optional public RPC fallback")
	kmeasureCmd.Flags().Int("interval-min", 0, "Repeat every N minutes (0 = one-shot)")
	kmeasureCmd.Flags().Uint64("gas-units", 700000, "Estimated full-bundle gas units")
	kmeasureCmd.Flags().Float64("min-profit-usd", 25, "Minimum net profit in USD to count as profitable")
	kmeasureCmd.Flags().Uint64("flash-fee-bps", 5, "Flash-loan fee in bps, fallback if on-chain read fails")
	kmeasureCmd.Flags().String("min-debt-base", "", "Optional feed-side dust pre-cut, 1e18 USD (default off)")
	kmeasureCmd.Flags().Bool("persist", true, "Persist each run summary to kmeasure_runs")

	stealtimeCmd := &cobra.Command{
		Use:   "stealtime",
		Short: "Offline backtest: how long profitable liquidations sat before being taken",
		Run: func(command *cobra.Command, args []string) {
			opts := cmd.DefaultStealtimeOptions()
			cid, _ := command.Flags().GetUint32("chain")
			opts.ChainID = cid
			if v, _ := command.Flags().GetString("archive-rpc"); v != "" {
				opts.ArchiveRPC = v
			}
			if v, _ := command.Flags().GetString("fallback-rpc"); v != "" {
				opts.FallbackRPC = v
			}
			opts.FromBlock, _ = command.Flags().GetUint64("from-block")
			opts.ToBlock, _ = command.Flags().GetUint64("to-block")
			opts.MaxLookbackBlocks, _ = command.Flags().GetUint64("max-lookback-blocks")
			opts.SampleStride, _ = command.Flags().GetUint64("sample-stride")
			opts.MinDebtUSD, _ = command.Flags().GetFloat64("min-debt-usd")
			opts.MinProfitUSD, _ = command.Flags().GetFloat64("min-profit-usd")
			opts.GasUnits, _ = command.Flags().GetUint64("gas-units")
			opts.TopN, _ = command.Flags().GetInt("top-n")
			opts.Persist, _ = command.Flags().GetBool("persist")
			opts.Debug, _ = command.Flags().GetBool("debug")
			cmd.RunStealtime(ctx, opts)
		},
	}
	stealtimeCmd.Flags().Uint32("chain", 43114, "EVM chain ID")
	stealtimeCmd.Flags().String("archive-rpc", os.Getenv("ICICLE_ARCHIVE_RPC"), "Archive node RPC URL (required)")
	stealtimeCmd.Flags().String("fallback-rpc", os.Getenv("ICICLE_FALLBACK_RPC"), "Optional public RPC fallback")
	stealtimeCmd.Flags().Uint64("from-block", 0, "Start block of the liquidation scan window")
	stealtimeCmd.Flags().Uint64("to-block", 0, "End block of the liquidation scan window")
	stealtimeCmd.Flags().Uint64("max-lookback-blocks", 43200, "Backward search cap; older crossings are right-censored")
	stealtimeCmd.Flags().Uint64("sample-stride", 600, "Coarse backward step before binary-searching the crossing block")
	stealtimeCmd.Flags().Float64("min-debt-usd", 50, "Skip liquidations whose repaid debt is below this USD value (dust pre-filter)")
	stealtimeCmd.Flags().Float64("min-profit-usd", 25, "Minimum net profit in USD to count an opportunity")
	stealtimeCmd.Flags().Uint64("gas-units", 700000, "Estimated full-bundle gas units")
	stealtimeCmd.Flags().Int("top-n", 10, "Top-N liquidators to report for incumbent concentration")
	stealtimeCmd.Flags().Bool("persist", true, "Persist per-liquidation rows to stealtime_results")
	stealtimeCmd.Flags().Bool("debug", false, "Log per-position legs and result for the first evaluated liquidations")

	replayCmd := &cobra.Command{
		Use:   "replay",
		Short: "Crash-day capture replay: V2-executable profitability on the days that carry the prize",
		Run: func(command *cobra.Command, args []string) {
			opts := cmd.DefaultReplayOptions()
			cid, _ := command.Flags().GetUint32("chain")
			opts.ChainID = cid
			if v, _ := command.Flags().GetString("archive-rpc"); v != "" {
				opts.ArchiveRPC = v
			}
			if v, _ := command.Flags().GetString("fallback-rpc"); v != "" {
				opts.FallbackRPC = v
			}
			opts.TopDays, _ = command.Flags().GetInt("top-days")
			opts.MinSizeUSD, _ = command.Flags().GetFloat64("min-size-usd")
			opts.GasUnits, _ = command.Flags().GetUint64("gas-units")
			opts.MinProfitUSD, _ = command.Flags().GetFloat64("min-profit-usd")
			opts.Label, _ = command.Flags().GetString("label")
			opts.ProbeVenues, _ = command.Flags().GetBool("probe-venues")
			opts.ProbeBlock, _ = command.Flags().GetUint64("probe-block")
			cmd.RunReplay(ctx, opts)
		},
	}
	replayCmd.Flags().Uint32("chain", 43114, "EVM chain ID")
	replayCmd.Flags().String("archive-rpc", os.Getenv("ICICLE_ARCHIVE_RPC"), "Archive node RPC URL (required)")
	replayCmd.Flags().String("fallback-rpc", os.Getenv("ICICLE_FALLBACK_RPC"), "Optional public RPC fallback")
	replayCmd.Flags().Int("top-days", 12, "Number of crash days to replay (by sized-liquidation count)")
	replayCmd.Flags().Float64("min-size-usd", 1000, "Sized-liquidation threshold by repaid debt")
	replayCmd.Flags().Uint64("gas-units", 700000, "Estimated full-bundle gas units")
	replayCmd.Flags().Float64("min-profit-usd", 5, "Minimum net profit in USD to count as profitable")
	replayCmd.Flags().String("label", "", "Tag for replay_results rows so runs do not overwrite each other (e.g. real_oct)")
	replayCmd.Flags().Bool("probe-venues", false, "Self-test: quote WAVAX/USDC against every venue at --probe-block and exit (verify addresses/encoding live)")
	replayCmd.Flags().Uint64("probe-block", 0, "Block for --probe-venues (0 = recent head)")

	fixturesCmd := &cobra.Command{
		Use:   "fixtures",
		Short: "Extract per-venue fork-test fixtures from replay_results (read-only)",
		Run: func(command *cobra.Command, args []string) {
			opts := cmd.DefaultFixturesOptions()
			cid, _ := command.Flags().GetUint32("chain")
			opts.ChainID = cid
			if v, _ := command.Flags().GetString("archive-rpc"); v != "" {
				opts.ArchiveRPC = v
			}
			if v, _ := command.Flags().GetString("fallback-rpc"); v != "" {
				opts.FallbackRPC = v
			}
			if v, _ := command.Flags().GetString("label"); v != "" {
				opts.Label = v
			}
			opts.Protocol, _ = command.Flags().GetString("protocol")
			opts.MinSteal, _ = command.Flags().GetUint64("min-steal")
			cmd.RunFixtures(ctx, opts)
		},
	}
	fixturesCmd.Flags().Uint32("chain", 43114, "EVM chain ID")
	fixturesCmd.Flags().String("archive-rpc", os.Getenv("ICICLE_ARCHIVE_RPC"), "Archive node RPC URL (required)")
	fixturesCmd.Flags().String("fallback-rpc", os.Getenv("ICICLE_FALLBACK_RPC"), "Optional public RPC fallback")
	fixturesCmd.Flags().String("label", "real_oct", "replay_results label to pick fixtures from")
	fixturesCmd.Flags().String("protocol", "", "Also emit a protocol-scoped fixture preferring a CL route (e.g. benqi)")
	fixturesCmd.Flags().Uint64("min-steal", 1, "Protocol fixture: minimum steal_time (blocks) so the case is fork-replayable")

	validatorBackfillCmd := &cobra.Command{
		Use:   "validator-backfill",
		Short: "Backfill historical validator counts via platform.getValidatorsAt (one-time, idempotent)",
		Run: func(command *cobra.Command, args []string) {
			var opts cmd.ValidatorBackfillOptions
			opts.From, _ = command.Flags().GetString("from")
			opts.To, _ = command.Flags().GetString("to")
			opts.Interval, _ = command.Flags().GetString("interval")
			opts.Concurrency, _ = command.Flags().GetInt("concurrency")
			cmd.RunValidatorBackfill(ctx, opts)
		},
	}
	validatorBackfillCmd.Flags().String("from", "", "Start date YYYY-MM-DD (default 2020-10-01)")
	validatorBackfillCmd.Flags().String("to", "", "End date YYYY-MM-DD (default today)")
	validatorBackfillCmd.Flags().String("interval", "month", "Sample interval: day, week, or month")
	validatorBackfillCmd.Flags().Int("concurrency", 2, "Parallel getValidatorsAt calls (keep low - deep history is expensive for the node)")

	pchainRefetchCmd := &cobra.Command{
		Use:   "pchain-refetch",
		Short: "Read P-Chain blocks from the node again and store their transactions again (idempotent)",
		Run: func(command *cobra.Command, args []string) {
			var opts cmd.PChainRefetchOptions
			opts.From, _ = command.Flags().GetUint64("from")
			opts.To, _ = command.Flags().GetUint64("to")
			opts.RPC, _ = command.Flags().GetString("rpc")
			opts.Step, _ = command.Flags().GetUint64("step")
			opts.Concurrency, _ = command.Flags().GetInt("concurrency")
			cmd.RunPChainRefetch(ctx, opts)
		},
	}
	pchainRefetchCmd.Flags().Uint64("from", 1, "First block")
	pchainRefetchCmd.Flags().Uint64("to", 0, "Last block")
	pchainRefetchCmd.Flags().String("rpc", "", "Node base URL (default: from config.yaml)")
	pchainRefetchCmd.Flags().Uint64("step", 5000, "Blocks per fetch and insert")
	pchainRefetchCmd.Flags().Int("concurrency", 8, "Parallel block requests (the node also serves the live indexer)")

	xchainBackfillCmd := &cobra.Command{
		Use:   "x-chain-backfill",
		Short: "Store X-Chain fees from before April 2023 (the indexer stores the later ones)",
		Run: func(command *cobra.Command, args []string) {
			peer, _ := command.Flags().GetString("peer")
			dryRun, _ := command.Flags().GetBool("dry-run")
			file, _ := command.Flags().GetString("file")
			cmd.RunXChainBackfill(ctx, peer, file, dryRun)
		},
	}
	xchainBackfillCmd.Flags().String("peer", "", "The node's staking address (default: port 9651 of the P-Chain entry's host in config.yaml)")
	xchainBackfillCmd.Flags().String("file", "x-chain-vertices.bin", "Where to save the vertices (about 5 GB), so the next run does not read them again. Delete it afterwards")
	xchainBackfillCmd.Flags().Bool("dry-run", false, "Read and check everything, store nothing")

	lendingRebackfillCmd := &cobra.Command{
		Use:   "lending-rebackfill",
		Short: "Re-read one protocol's past daily lending market snapshots and overwrite them (idempotent)",
		Run: func(command *cobra.Command, args []string) {
			protocol, _ := command.Flags().GetString("protocol")
			cmd.RunLendingRebackfill(ctx, protocol)
		},
	}
	lendingRebackfillCmd.Flags().String("protocol", "aave-v4", "Protocol id: aave-v3, aave-v4 or benqi")

	enrichBackfillCmd := &cobra.Command{
		Use:   "enrich-backfill",
		Short: "Resolve method signatures and label contracts for recent history (idempotent, runs alongside the indexer)",
		Run: func(command *cobra.Command, args []string) {
			var opts cmd.EnrichBackfillOptions
			opts.ChainID, _ = command.Flags().GetUint32("chain")
			opts.Days, _ = command.Flags().GetInt("days")
			opts.MaxContracts, _ = command.Flags().GetInt("max-contracts")
			opts.MaxSelectors, _ = command.Flags().GetInt("max-selectors")
			opts.RPCURL, _ = command.Flags().GetString("rpc")
			opts.SkipLabels, _ = command.Flags().GetBool("skip-labels")
			opts.SkipSigs, _ = command.Flags().GetBool("skip-signatures")
			cmd.RunEnrichBackfill(ctx, opts)
		},
	}
	enrichBackfillCmd.Flags().Uint32("chain", 43114, "EVM chain ID")
	enrichBackfillCmd.Flags().Int("days", 30, "Trailing window of history to cover")
	enrichBackfillCmd.Flags().Int("max-contracts", 5000, "Max contracts to look up on Routescan (most active first)")
	enrichBackfillCmd.Flags().Int("max-selectors", 20000, "Max distinct selectors to resolve via OpenChain")
	enrichBackfillCmd.Flags().String("rpc", cmd.DefaultChainRPC(43114), "Node RPC for eth_getCode / proxy slot reads (default: from config.yaml)")
	enrichBackfillCmd.Flags().Bool("skip-labels", false, "Only resolve signatures")
	enrichBackfillCmd.Flags().Bool("skip-signatures", false, "Only label contracts")

	addressBackfillCmd := &cobra.Command{
		Use:   "address-backfill",
		Short: "Copy history into the address_txs / address_traces lookup tables (one-time, resumable, runs alongside the indexer)",
		Run: func(command *cobra.Command, args []string) {
			var opts cmd.AddressBackfillOptions
			opts.Tables, _ = command.Flags().GetStringSlice("tables")
			opts.ChainID, _ = command.Flags().GetUint32("chain")
			opts.ChunkSize, _ = command.Flags().GetUint32("chunk")
			opts.MaxThreads, _ = command.Flags().GetInt("threads")
			cmd.RunAddressBackfill(ctx, opts)
		},
	}
	addressBackfillCmd.Flags().StringSlice("tables", []string{"txs", "traces"}, "Lookup tables to fill: txs, traces")
	addressBackfillCmd.Flags().Uint32("chain", 0, "EVM chain ID (0 = every indexed chain)")
	addressBackfillCmd.Flags().Uint32("chunk", 250000, "Blocks per INSERT ... SELECT")
	addressBackfillCmd.Flags().Int("threads", 8, "ClickHouse threads per chunk")

	revertBackfillCmd := &cobra.Command{
		Use:   "revert-backfill",
		Short: "Correct native balances for history traced before raw_traces.reverted existed (resumable: re-trace, then --recompute)",
		Run: func(command *cobra.Command, args []string) {
			var opts cmd.RevertBackfillOptions
			opts.ChainID, _ = command.Flags().GetUint32("chain")
			opts.From, _ = command.Flags().GetUint32("from")
			opts.To, _ = command.Flags().GetUint32("to")
			opts.RPC, _ = command.Flags().GetString("rpc")
			opts.TraceChunk, _ = command.Flags().GetUint32("chunk")
			opts.Concurrency, _ = command.Flags().GetInt("concurrency")
			opts.DebugBatch, _ = command.Flags().GetInt("debug-batch")
			opts.Recompute, _ = command.Flags().GetBool("recompute")
			opts.RecomputeChunk, _ = command.Flags().GetUint32("recompute-chunk")
			opts.SQLDir, _ = command.Flags().GetString("sql-dir")
			opts.NegativeSenders, _ = command.Flags().GetBool("negative-senders")
			opts.AllowUntraced, _ = command.Flags().GetBool("allow-untraced")
			opts.FetchWorkers, _ = command.Flags().GetInt("fetch-workers")
			opts.RepairOverlaps, _ = command.Flags().GetBool("repair-overlaps")
			cmd.RunRevertBackfill(ctx, opts)
		},
	}
	revertBackfillCmd.Flags().Uint32("chain", 43114, "EVM chain ID")
	revertBackfillCmd.Flags().Uint32("from", 0, "First block (inclusive)")
	revertBackfillCmd.Flags().Uint32("to", 0, "End block (exclusive): the block raw_traces.reverted started being written")
	revertBackfillCmd.Flags().String("rpc", cmd.DefaultChainRPC(43114), "Archive node RPC with debug_trace* (default: from config.yaml)")
	revertBackfillCmd.Flags().Uint32("chunk", 100, "Blocks re-traced per fetch")
	revertBackfillCmd.Flags().Int("concurrency", 2, "Parallel RPC requests (keep low, the node also serves the live indexer)")
	revertBackfillCmd.Flags().Int("debug-batch", 10, "Trace calls per HTTP request")
	revertBackfillCmd.Flags().Bool("recompute", false, "Phase 2: rebuild native_balance_changes for the range from the recorded reverts")
	revertBackfillCmd.Flags().Uint32("recompute-chunk", 20000, "Blocks per recompute step")
	revertBackfillCmd.Flags().String("sql-dir", "sql", "Directory holding evm_incremental/native_balances.sql")
	revertBackfillCmd.Flags().Bool("negative-senders", false, "Trace only blocks where a negative-balance address sent value from a nested frame, plus every block with a value-moving SELFDESTRUCT (list snapshotted on first run; --chunk counts listed blocks)")
	revertBackfillCmd.Flags().Int("fetch-workers", 0, "With --negative-senders: block runs fetched at once (0 = 4 x --concurrency; RPC requests stay capped at --concurrency)")
	revertBackfillCmd.Flags().Bool("allow-untraced", false, "With --recompute: run on a range whose trace phase never ran (e.g. to apply a native_balances.sql change)")
	revertBackfillCmd.Flags().Bool("repair-overlaps", false, "Rebuild only the spans of a recomputed range where rows overlap and count blocks twice (run while no --recompute is active)")

	atomicBackfillCmd := &cobra.Command{
		Use:   "atomic-backfill",
		Short: "Add C-Chain atomic imports/exports to native balances, and their fees to the burned total, for past blocks (resumable: decode from raw_blocks, then --apply)",
		Run: func(command *cobra.Command, args []string) {
			var opts cmd.AtomicBackfillOptions
			opts.From, _ = command.Flags().GetUint32("from")
			opts.To, _ = command.Flags().GetUint32("to")
			opts.DecodeStep, _ = command.Flags().GetUint32("decode-step")
			opts.Apply, _ = command.Flags().GetBool("apply")
			opts.ApplyStep, _ = command.Flags().GetUint32("apply-step")
			if verify, _ := command.Flags().GetBool("verify"); verify {
				var v cmd.AtomicVerifyOptions
				v.RPC, _ = command.Flags().GetString("rpc")
				v.Random, _ = command.Flags().GetInt("random")
				v.Top, _ = command.Flags().GetInt("top")
				v.Addresses, _ = command.Flags().GetStringSlice("address")
				cmd.RunAtomicVerify(ctx, v)
				return
			}
			cmd.RunAtomicBackfill(ctx, opts)
		},
	}
	atomicBackfillCmd.Flags().Uint32("from", 0, "First block (inclusive)")
	atomicBackfillCmd.Flags().Uint32("to", 0, "End block (exclusive), at most the native_balances watermark + 1; use the same value for both phases")
	atomicBackfillCmd.Flags().Uint32("decode-step", 1000000, "Blocks read from raw_blocks per step")
	atomicBackfillCmd.Flags().Bool("apply", false, "Phase 2: set atomic_in/atomic_out on native_balance_changes from raw_atomic_transfers")
	atomicBackfillCmd.Flags().Uint32("apply-step", 500000, "Blocks per apply step")
	atomicBackfillCmd.Flags().Bool("verify", false, "Compare native balances with eth_getBalance at the native_balances watermark block")
	atomicBackfillCmd.Flags().String("rpc", cmd.DefaultChainRPC(43114), "Archive node RPC for --verify (default: from config.yaml)")
	atomicBackfillCmd.Flags().Int("random", 20, "--verify: random wallets that received or sent atomic transfers")
	atomicBackfillCmd.Flags().Int("top", 10, "--verify: wallets with the most atomic transfers")
	atomicBackfillCmd.Flags().StringSlice("address", nil, "--verify: extra 0x addresses to check")

	balanceAuditCmd := &cobra.Command{
		Use:   "balance-audit",
		Short: "Compare native balances with an archive node and find the blocks behind each difference (resumable: audit, then --fix, then audit again)",
		Run: func(command *cobra.Command, args []string) {
			var opts cmd.BalanceAuditOptions
			opts.ChainID, _ = command.Flags().GetUint32("chain")
			opts.To, _ = command.Flags().GetUint32("to")
			opts.RPC, _ = command.Flags().GetString("rpc")
			opts.Concurrency, _ = command.Flags().GetInt("concurrency")
			opts.Workers, _ = command.Flags().GetInt("workers")
			opts.DebugBatch, _ = command.Flags().GetInt("debug-batch")
			opts.AllWallets, _ = command.Flags().GetBool("all-wallets")
			opts.Fix, _ = command.Flags().GetBool("fix")
			opts.SQLDir, _ = command.Flags().GetString("sql-dir")
			cmd.RunBalanceAudit(ctx, opts)
		},
	}
	balanceAuditCmd.Flags().Uint32("chain", 43114, "EVM chain ID")
	balanceAuditCmd.Flags().Uint32("to", 0, "Check balances just below this block, at most the native_balances watermark + 1; use the same value for every phase")
	balanceAuditCmd.Flags().String("rpc", cmd.DefaultChainRPC(43114), "Archive node RPC with debug_trace* (default: from config.yaml)")
	balanceAuditCmd.Flags().Int("concurrency", 8, "Parallel RPC requests")
	balanceAuditCmd.Flags().Int("workers", 8, "Wrong wallets narrowed down at once")
	balanceAuditCmd.Flags().Int("debug-batch", 1, "With --fix: trace calls per HTTP request")
	balanceAuditCmd.Flags().Bool("all-wallets", false, "Check every wallet, not only contracts that sent value (much slower, a separate audit: pass it with --fix too)")
	balanceAuditCmd.Flags().Bool("fix", false, "Phase 2: re-trace the blocks found and rebuild the balance ranges they are in")
	balanceAuditCmd.Flags().String("sql-dir", "sql", "Directory holding evm_incremental/native_balances.sql")

	gasPriceBackfillCmd := &cobra.Command{
		Use:   "gas-price-backfill",
		Short: "Record the charged gas price for txs stored with a too high one after Helicon (resumable: compare with receipts, then --metrics)",
		Run: func(command *cobra.Command, args []string) {
			var opts cmd.GasPriceBackfillOptions
			opts.ChainID, _ = command.Flags().GetUint32("chain")
			opts.From, _ = command.Flags().GetUint32("from")
			opts.To, _ = command.Flags().GetUint32("to")
			opts.RPC, _ = command.Flags().GetString("rpc")
			opts.Chunk, _ = command.Flags().GetUint32("chunk")
			opts.Concurrency, _ = command.Flags().GetInt("concurrency")
			opts.Metrics, _ = command.Flags().GetBool("metrics")
			opts.SQLDir, _ = command.Flags().GetString("sql-dir")
			cmd.RunGasPriceBackfill(ctx, opts)
		},
	}
	gasPriceBackfillCmd.Flags().Uint32("chain", 43114, "EVM chain ID")
	gasPriceBackfillCmd.Flags().Uint32("from", 0, "First block (inclusive), at or before the first Helicon block")
	gasPriceBackfillCmd.Flags().Uint32("to", 0, "End block (exclusive), any indexed block after the ingest fix was deployed; use the same range for both phases")
	gasPriceBackfillCmd.Flags().String("rpc", cmd.DefaultChainRPC(43114), "Node RPC (default: from config.yaml)")
	gasPriceBackfillCmd.Flags().Uint32("chunk", 5000, "Blocks per step")
	gasPriceBackfillCmd.Flags().Int("concurrency", 4, "Parallel RPC requests of 100 blocks each")
	gasPriceBackfillCmd.Flags().Bool("metrics", false, "Phase 2: rebuild the fee and gas price metrics from the period holding --from")
	gasPriceBackfillCmd.Flags().String("sql-dir", "sql", "Directory holding evm_metrics/")

	root.AddCommand(
		atomicBackfillCmd,
		balanceAuditCmd,
		gasPriceBackfillCmd,
		revertBackfillCmd,
		addressBackfillCmd,
		enrichBackfillCmd,
		ingestCmd,
		apiCmd,
		lendingCmd,
		kmeasureCmd,
		stealtimeCmd,
		replayCmd,
		fixturesCmd,
		validatorBackfillCmd,
		pchainRefetchCmd,
		xchainBackfillCmd,
		lendingRebackfillCmd,
		&cobra.Command{
			Use:   "cache",
			Short: "Fill RPC cache at max speed (no ClickHouse)",
			Run:   func(command *cobra.Command, args []string) { cmd.RunCache() },
		},
		&cobra.Command{
			Use:   "size",
			Short: "Show ClickHouse table sizes and disk usage",
			Run:   func(command *cobra.Command, args []string) { cmd.RunSize() },
		},
		&cobra.Command{
			Use:   "duplicates",
			Short: "Check for duplicate records in raw tables",
			Run:   func(command *cobra.Command, args []string) { cmd.RunDuplicates() },
		},
		wipeCmd,
	)

	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}
