package cmd

import (
	"context"
	"encoding/hex"
	"fmt"
	"log"
	"log/slog"
	"os"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"icicle/pkg/chwrapper"
	"icicle/pkg/evmindexer"
	"icicle/pkg/evmrpc"
)

// GasPriceBackfillOptions configures the correction of gas prices stored before
// raw_txs.gas_price came from the receipt.
type GasPriceBackfillOptions struct {
	ChainID     uint32
	From, To    uint32 // block range [From, To)
	RPC         string
	Chunk       uint32 // blocks per step
	Concurrency int    // parallel RPC requests, each a batch of 100 blocks
	Metrics     bool   // phase 2: rebuild the fee and gas price metrics
	SQLDir      string
}

// gasPriceMetrics are the evm_metrics files that read raw_txs.gas_price.
var gasPriceMetrics = []string{"fees_burned_total", "fees_burned_base", "fees_paid", "avg_gas_price", "max_gas_price"}

// RunGasPriceBackfill runs one of two phases, both safe next to the live indexer.
//
// Phase 1 (default, resumable) compares the stored price of every type-2+
// transaction in [From, To) with its receipt and records the charged price in
// raw_tx_gas_prices where they differ. raw_txs itself is left alone: an UPDATE
// would rewrite its full-copy hash projection.
//
// Phase 2 (--metrics, after phase 1) recomputes the fee and gas price metrics
// for every period from the one holding From up to each metric's watermark.
//
// Native balances pick the prices up from revert-backfill --recompute.
func RunGasPriceBackfill(ctx context.Context, opts GasPriceBackfillOptions) {
	if opts.To <= opts.From {
		log.Fatalf("gas-price-backfill: --to (%d) must be above --from (%d)", opts.To, opts.From)
	}
	// The metric rebuild reads months of raw_txs in one query.
	for _, k := range []string{"CH_READ_TIMEOUT_SEC", "CH_QUERY_TIMEOUT_SEC"} {
		if os.Getenv(k) == "" {
			os.Setenv(k, "3600")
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
	if opts.Metrics {
		if err := rebuildGasPriceMetrics(ctx, conn, opts); err != nil {
			log.Fatalf("gas-price-backfill metrics: %v", err)
		}
		return
	}
	if opts.RPC == "" {
		log.Fatalf("gas-price-backfill: no RPC (set --rpc or add the chain to config.yaml)")
	}
	fetcher := evmrpc.NewFetcher(evmrpc.FetcherOptions{
		RpcURL: opts.RPC, ChainID: opts.ChainID, ChainName: "gas-price-backfill",
		MaxConcurrency: opts.Concurrency, MaxRetries: 20, RetryDelay: 500 * time.Millisecond,
		BatchSize: 100, DebugBatchSize: 1, Ctx: ctx,
	})
	defer fetcher.Close()
	if err := collectGasPrices(ctx, conn, opts, fetcher.FetchChargedGasPrices); err != nil {
		log.Fatalf("gas-price-backfill: %v", err)
	}
}

func gasPriceStateKey(opts GasPriceBackfillOptions) string {
	return fmt.Sprintf("gas-price:%d:%d-%d", opts.ChainID, opts.From, opts.To)
}

type storedPrice struct {
	Block     uint32
	Hash      string // raw 32 bytes, as ClickHouse returns FixedString
	BlockTime time.Time
	Price     uint64
}

type priceFix struct {
	storedPrice
	Charged uint64
}

// diffGasPrices returns the stored rows whose price is not the charged one. A
// transaction without a receipt is an error: skipping it would leave a wrong
// price behind with nothing to show for it.
func diffGasPrices(stored []storedPrice, charged map[string]uint64) ([]priceFix, error) {
	var out []priceFix
	for _, s := range stored {
		h := "0x" + hex.EncodeToString([]byte(s.Hash))
		c, ok := charged[h]
		if !ok {
			return nil, fmt.Errorf("block %d: no receipt for %s", s.Block, h)
		}
		if c != s.Price {
			out = append(out, priceFix{s, c})
		}
	}
	return out, nil
}

func collectGasPrices(ctx context.Context, conn driver.Conn, opts GasPriceBackfillOptions, fetch func([]uint32) (map[string]uint64, error)) error {
	key := gasPriceStateKey(opts)
	_, next, found, err := loadBackfillState(ctx, conn, key)
	if err != nil {
		return err
	}
	if !found {
		next = opts.From
	}
	start, startNext := time.Now(), next
	var checked, fixed int
	for next < opts.To {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := uint32(min(uint64(next)+uint64(max(opts.Chunk, 1)), uint64(opts.To)))
		stored, blocks, err := loadStoredPrices(ctx, conn, opts.ChainID, next, end)
		if err != nil {
			return fmt.Errorf("read %d-%d: %w", next, end-1, err)
		}
		charged, err := fetch(blocks)
		if err != nil {
			return fmt.Errorf("fetch %d-%d: %w", next, end-1, err)
		}
		fixes, err := diffGasPrices(stored, charged)
		if err != nil {
			return err
		}
		if err := insertPriceFixes(ctx, conn, opts.ChainID, fixes); err != nil {
			return fmt.Errorf("insert %d-%d: %w", next, end-1, err)
		}
		if err := saveBackfillState(ctx, conn, key, opts.To, end); err != nil {
			return err
		}
		checked, fixed = checked+len(stored), fixed+len(fixes)
		done := float64(end-startNext) / float64(opts.To-startNext)
		eta := time.Duration(float64(time.Since(start)) * (1 - done) / done)
		slog.Info("gas-price-backfill: checked", "blocks", fmt.Sprintf("%d-%d", next, end-1), "txs", checked, "corrected", fixed,
			"progress", fmt.Sprintf("%.2f%%", 100*done), "eta", eta.Round(time.Minute))
		next = end
	}
	slog.Info("gas-price-backfill: prices complete", "txs", checked, "corrected", fixed, "took", time.Since(start).Round(time.Second))
	return nil
}

// loadStoredPrices reads the type-2+ transactions of [from, to) and their
// blocks. Older types pay their own gasPrice whatever the base fee is.
func loadStoredPrices(ctx context.Context, conn driver.Conn, chainID, from, to uint32) ([]storedPrice, []uint32, error) {
	rows, err := conn.Query(ctx, `SELECT block_number, hash, block_time, gas_price FROM raw_txs
		WHERE chain_id = ? AND block_number >= ? AND block_number < ? AND type >= 2
		ORDER BY block_number`, chainID, from, to)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var out []storedPrice
	var blocks []uint32
	for rows.Next() {
		var s storedPrice
		if err := rows.Scan(&s.Block, &s.Hash, &s.BlockTime, &s.Price); err != nil {
			return nil, nil, err
		}
		if len(blocks) == 0 || blocks[len(blocks)-1] != s.Block {
			blocks = append(blocks, s.Block)
		}
		out = append(out, s)
	}
	return out, blocks, rows.Err()
}

func insertPriceFixes(ctx context.Context, conn driver.Conn, chainID uint32, fixes []priceFix) error {
	if len(fixes) == 0 {
		return nil
	}
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO raw_tx_gas_prices (chain_id, block_number, hash, block_time, gas_price, stored_gas_price)`)
	if err != nil {
		return err
	}
	defer func() { _ = batch.Abort() }()
	for _, f := range fixes {
		if err := batch.Append(chainID, f.Block, f.Hash, f.BlockTime, f.Charged, f.Price); err != nil {
			return err
		}
	}
	return chwrapper.RetryableBatchSend(batch)
}

func rebuildGasPriceMetrics(ctx context.Context, conn driver.Conn, opts GasPriceBackfillOptions) error {
	_, next, found, err := loadBackfillState(ctx, conn, gasPriceStateKey(opts))
	if err != nil {
		return err
	}
	if !found || next < opts.To {
		return fmt.Errorf("prices for %d-%d are not complete (at %d), run it without --metrics first", opts.From, opts.To, next)
	}
	var since time.Time
	if err := conn.QueryRow(ctx, `SELECT min(block_time) FROM raw_blocks WHERE chain_id = ? AND block_number >= ? AND block_number < ?`,
		opts.ChainID, opts.From, opts.To).Scan(&since); err != nil {
		return err
	}
	for _, m := range gasPriceMetrics {
		if err := evmindexer.RebuildGranularMetric(conn, opts.SQLDir, opts.ChainID, m, since); err != nil {
			return err
		}
	}
	slog.Info("gas-price-backfill: metrics complete", "since", since)
	return nil
}
