package cmd

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"icicle/pkg/chwrapper"
	"icicle/pkg/evmrpc"
	"icicle/pkg/evmsyncer"
)

// RevertBackfillOptions configures the one-time correction of native balances
// for history ingested before raw_traces.reverted existed.
type RevertBackfillOptions struct {
	ChainID        uint32
	From, To       uint32 // block range [From, To)
	RPC            string
	TraceChunk     uint32 // blocks re-traced per fetch and insert
	Concurrency    int    // parallel RPC requests, kept low for the shared node
	DebugBatch     int    // trace calls per HTTP request
	Recompute      bool   // phase 2: rebuild native_balance_changes from the recorded reverts
	RecomputeChunk uint32 // blocks per recompute step
	SQLDir         string // where sql/evm_incremental/native_balances.sql lives
	// NegativeSenders re-traces only the blocks in [From, To) where an address
	// whose native balance is negative sent value from a nested frame, instead
	// of every block. TraceChunk then counts listed blocks.
	NegativeSenders bool
	// AllowUntraced lets --recompute run on a range whose trace phase never ran:
	// blocks indexed with raw_traces.reverted, or a pass that only applies a
	// change to native_balances.sql.
	AllowUntraced bool
	// FetchWorkers is how many runs of listed blocks are fetched at once in
	// --negative-senders mode. 0 means 4 x Concurrency. A run waits on block,
	// receipt and trace calls in turn, so more runs than RPC slots keep the
	// slots busy. The fetcher still caps RPC requests at Concurrency.
	FetchWorkers int
	// RepairOverlaps rebuilds only the spans where row ranges overlap instead
	// of the whole range.
	RepairOverlaps bool
}

// RunRevertBackfill runs one of two resumable phases.
//
// Phase 1 (default) re-traces [From, To) from the archive node and records every
// value-moving frame that was rolled back in raw_trace_reverts.
//
// Phase 2 (--recompute, only after phase 1 finished) rebuilds
// native_balance_changes for the same range with the indexer's own SQL plus an
// anti-join on raw_trace_reverts and the prices in raw_tx_gas_prices. It walks
// the range in steps aligned to the existing rows' block ranges, so no row
// crosses a step end, and, per step, deletes the old rows and inserts the
// corrected ones, so a step is briefly missing rather than double counted.
//
// --repair-overlaps rebuilds only the spans where rows of different ranges
// overlap, left by recomputes that ended a step inside a row.
//
// Both phases save progress after each chunk and run alongside the live indexer,
// which only writes blocks above To.
func RunRevertBackfill(ctx context.Context, opts RevertBackfillOptions) {
	if opts.To <= opts.From {
		log.Fatalf("revert-backfill: --to (%d) must be above --from (%d)", opts.To, opts.From)
	}
	if os.Getenv("CH_READ_TIMEOUT_SEC") == "" {
		os.Setenv("CH_READ_TIMEOUT_SEC", "3600")
	}
	conn, err := chwrapper.Connect()
	if err != nil {
		log.Fatalf("Failed to connect to ClickHouse: %v", err)
	}
	defer conn.Close()
	if err := chwrapper.CreateTables(conn); err != nil {
		log.Fatalf("Failed to create tables: %v", err)
	}

	if opts.Recompute || opts.RepairOverlaps {
		if err := recomputeNativeBalances(ctx, conn, opts); err != nil {
			log.Fatalf("revert-backfill recompute: %v", err)
		}
		return
	}
	if opts.RPC == "" {
		log.Fatalf("revert-backfill: no RPC (set --rpc or add the chain to config.yaml)")
	}
	trace := traceReverts
	if opts.NegativeSenders {
		trace = traceListedReverts
	}
	if err := trace(ctx, conn, opts); err != nil {
		log.Fatalf("revert-backfill trace: %v", err)
	}
}

func revertStateKey(phase string, opts RevertBackfillOptions) string {
	return fmt.Sprintf("revert-%s:%d:%d-%d", phase, opts.ChainID, opts.From, opts.To)
}

func traceReverts(ctx context.Context, conn driver.Conn, opts RevertBackfillOptions) error {
	key := revertStateKey("trace", opts)
	_, next, found, err := loadBackfillState(ctx, conn, key)
	if err != nil {
		return err
	}
	if !found || next < opts.From {
		next = opts.From
	}
	if next >= opts.To {
		slog.Info("revert-backfill: trace phase already complete", "from", opts.From, "to", opts.To)
		return nil
	}

	fetcher := newRevertFetcher(ctx, opts)
	defer fetcher.Close()

	slog.Info("revert-backfill: tracing", "chain_id", opts.ChainID, "from", next, "to", opts.To)
	start, startNext := time.Now(), next
	var total int
	for next < opts.To {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := next + opts.TraceChunk
		if end > opts.To || end < next {
			end = opts.To
		}
		blocks, err := fetcher.FetchBlockRange(int64(next), int64(end)-1)
		if err != nil {
			return fmt.Errorf("fetch %d-%d: %w", next, end-1, err)
		}
		var frames []evmsyncer.RevertFrame
		for _, b := range blocks {
			if b == nil {
				return fmt.Errorf("missing block in %d-%d", next, end-1)
			}
			f, err := evmsyncer.RevertedValueFrames(b)
			if err != nil {
				return err
			}
			frames = append(frames, f...)
		}
		// The chunk is fully traced: finish recording it even if a stop
		// arrives now, so it is not traced again on resume.
		writeCtx := context.WithoutCancel(ctx)
		if err := insertReverts(writeCtx, conn, opts.ChainID, frames); err != nil {
			return fmt.Errorf("insert %d-%d: %w", next, end-1, err)
		}
		if err := saveBackfillState(writeCtx, conn, key, opts.To, end); err != nil {
			return err
		}
		total += len(frames)
		done := float64(end-startNext) / float64(opts.To-startNext)
		eta := time.Duration(float64(time.Since(start)) * (1 - done) / done)
		slog.Info("revert-backfill: traced", "blocks", fmt.Sprintf("%d-%d", next, end-1), "reverted_value_frames", len(frames),
			"total", total, "progress", fmt.Sprintf("%.2f%%", 100*done), "eta", eta.Round(time.Minute))
		next = end
	}
	slog.Info("revert-backfill: trace phase complete", "frames", total, "took", time.Since(start).Round(time.Second))
	return nil
}

func newRevertFetcher(ctx context.Context, opts RevertBackfillOptions) *evmrpc.Fetcher {
	return evmrpc.NewFetcher(evmrpc.FetcherOptions{
		RpcURL:         opts.RPC,
		ChainID:        opts.ChainID,
		ChainName:      "revert-backfill",
		MaxConcurrency: opts.Concurrency,
		MaxRetries:     20,
		RetryDelay:     500 * time.Millisecond,
		BatchSize:      100,
		DebugBatchSize: opts.DebugBatch,
		Ctx:            ctx, // a stop interrupts in-flight traces and retry waits
	})
}

func insertReverts(ctx context.Context, conn driver.Conn, chainID uint32, frames []evmsyncer.RevertFrame) error {
	if len(frames) == 0 {
		return nil
	}
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO raw_trace_reverts (chain_id, block_number, tx_hash, trace_address, from, to, value)`)
	if err != nil {
		return err
	}
	defer func() { _ = batch.Abort() }()
	for _, f := range frames {
		if err := batch.Append(chainID, f.BlockNumber, f.TxHash, f.TraceAddress, f.From, f.To, f.Value); err != nil {
			return err
		}
	}
	return chwrapper.RetryableBatchSend(batch)
}

// countPriceFixes returns how many gas price corrections cover [From, To).
func countPriceFixes(ctx context.Context, conn driver.Conn, opts RevertBackfillOptions) (uint32, error) {
	var n uint32
	err := conn.QueryRow(ctx, `SELECT toUInt32(uniqExact(hash)) FROM raw_tx_gas_prices
		WHERE chain_id = ? AND block_number >= ? AND block_number < ?`, opts.ChainID, opts.From, opts.To).Scan(&n)
	return n, err
}

// revertAntiJoin is appended after every "AND NOT reverted" in the indexer's
// native_balances INSERT so recorded reverted frames are left out as well.
const revertAntiJoin = `
      AND (tx_hash, trace_address) NOT IN (
        SELECT tx_hash, trace_address FROM raw_trace_reverts
        WHERE chain_id = @chain_id AND block_number >= @from_block AND block_number <= @to_block)`

// chargedTxs replaces "FROM raw_txs" in the same INSERT so the gas cost uses the
// prices corrected by gas-price-backfill.
const chargedTxs = `FROM (
        SELECT t.chain_id AS chain_id, t.block_number AS block_number, t.from AS from, t.gas_used AS gas_used,
            if(c.charged > 0, c.charged, t.gas_price) AS gas_price
        FROM raw_txs AS t
        LEFT ANY JOIN (
            SELECT hash, gas_price AS charged FROM raw_tx_gas_prices
            WHERE chain_id = @chain_id AND block_number >= @from_block AND block_number <= @to_block
        ) AS c ON t.hash = c.hash
        WHERE t.chain_id = @chain_id AND t.block_number >= @from_block AND t.block_number <= @to_block
    ) AS txs`

// balanceCorrections is a further branch for the same INSERT: AVAX that moved
// without a trace, found by balance-audit --fix.
const balanceCorrections = `

    UNION ALL

    SELECT
        address as wallet,
        if(amount > 0, toUInt256(amount), toUInt256(0)) as deposit_amount,
        if(amount < 0, toUInt256(-amount), toUInt256(0)) as withdrawal_amount,
        toUInt256(0) as gas_amount,
        toUInt256(0) as atomic_in_amount,
        toUInt256(0) as atomic_out_amount
    FROM raw_balance_corrections FINAL
    WHERE chain_id = @chain_id AND block_number >= @from_block AND block_number <= @to_block
) transfers`

// recomputeInsertSQL returns the indexer's native_balance_changes INSERT with
// the anti-join added to both trace branches, the corrected gas prices and the
// balance corrections, so the correction cannot drift from the live job's logic.
func recomputeInsertSQL(fileSQL string) (string, error) {
	var lines []string
	for _, l := range strings.Split(fileSQL, "\n") {
		if i := strings.Index(l, "--"); i >= 0 {
			l = l[:i]
		}
		lines = append(lines, l)
	}
	clean := strings.Join(lines, "\n")
	i := strings.Index(clean, "INSERT INTO native_balance_changes")
	if i < 0 {
		return "", fmt.Errorf("native_balances.sql has no INSERT INTO native_balance_changes")
	}
	stmt := clean[i:]
	if j := strings.Index(stmt, ";"); j >= 0 {
		stmt = stmt[:j]
	}
	if n := strings.Count(stmt, "AND NOT reverted"); n != 2 {
		return "", fmt.Errorf("expected 2 trace branches with AND NOT reverted, found %d", n)
	}
	if n := strings.Count(stmt, "FROM raw_txs"); n != 1 {
		return "", fmt.Errorf("expected 1 gas branch reading raw_txs, found %d", n)
	}
	if n := strings.Count(stmt, "\n) transfers"); n != 1 {
		return "", fmt.Errorf("expected 1 closing \") transfers\", found %d", n)
	}
	stmt = strings.Replace(stmt, "FROM raw_txs", chargedTxs, 1)
	stmt = strings.Replace(stmt, "\n) transfers", balanceCorrections, 1)
	return strings.ReplaceAll(stmt, "AND NOT reverted", "AND NOT reverted"+revertAntiJoin), nil
}

func recomputeNativeBalances(ctx context.Context, conn driver.Conn, opts RevertBackfillOptions) error {
	if !opts.AllowUntraced {
		_, traced, found, err := loadBackfillState(ctx, conn, revertStateKey("trace", opts))
		if err != nil {
			return err
		}
		if !found || traced < opts.To {
			return fmt.Errorf("trace phase for %d-%d is not complete (at %d), run it first or pass --allow-untraced", opts.From, opts.To, traced)
		}
	}
	fileSQL, err := os.ReadFile(filepath.Join(opts.SQLDir, "evm_incremental", "native_balances.sql"))
	if err != nil {
		return err
	}
	insertSQL, err := recomputeInsertSQL(string(fileSQL))
	if err != nil {
		return err
	}

	if opts.RepairOverlaps {
		return repairOverlaps(ctx, conn, opts, insertSQL)
	}

	// State: next is the first block not yet recomputed; pending (stored in the
	// cutoff field) is the end of a step whose rows may already be deleted, or 0.
	// Saving pending before the delete keeps a crashed step re-runnable: its end
	// cannot be re-derived from rows that are gone.
	key := revertStateKey("recompute", opts)
	pending, next, found, err := loadBackfillState(ctx, conn, key)
	if err != nil {
		return err
	}
	// Between steps the state holds pending 0 and next >= 1, so pending >= next
	// means a step was interrupted, including one that ends at block 0.
	resume := found && next >= opts.From && pending >= next && pending < opts.To
	// Progress made with other gas price corrections does not count: those blocks
	// still hold the old gas cost.
	pricesKey := revertStateKey("recompute-prices", opts)
	prices, err := countPriceFixes(ctx, conn, opts)
	if err != nil {
		return err
	}
	_, usedPrices, _, err := loadBackfillState(ctx, conn, pricesKey)
	if err != nil {
		return err
	}
	restart := found && usedPrices != prices
	if restart && resume {
		// Its rows may be gone already, so finish it before starting over.
		stepEnd, err := resumedStepEnd(ctx, conn, opts.ChainID, next, pending)
		if err != nil {
			return err
		}
		if stepEnd >= opts.To {
			return fmt.Errorf("interrupted step %d-%d overlaps rows up to %d, past --to %d", next, pending, stepEnd, opts.To)
		}
		if err := saveBackfillState(ctx, conn, key, stepEnd, next); err != nil {
			return err
		}
		if err := rebuildBalanceRange(ctx, conn, insertSQL, opts.ChainID, next, stepEnd); err != nil {
			return err
		}
		resume = false
	}
	if !found || next < opts.From || restart {
		if next, err = firstStepBlock(ctx, conn, opts.ChainID, opts.From); err != nil {
			return err
		}
	}
	if restart {
		slog.Info("revert-backfill: gas price corrections changed, starting over", "corrections", prices, "before", usedPrices)
		if err := saveBackfillState(ctx, conn, key, 0, next); err != nil {
			return err
		}
	}
	if err := saveBackfillState(ctx, conn, pricesKey, 0, prices); err != nil {
		return err
	}

	slog.Info("revert-backfill: recomputing native_balance_changes", "chain_id", opts.ChainID, "from", next, "to", opts.To)
	start := time.Now()
	for next < opts.To {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Rows left by an older version may cross the step start: take them in.
		stepFrom, err := stepStart(ctx, conn, opts.ChainID, next)
		if err != nil {
			return err
		}
		if stepFrom < opts.From {
			return fmt.Errorf("rows from %d cross step start %d and reach below --from %d", stepFrom, next, opts.From)
		}
		next = stepFrom
		var stepEnd uint32
		if resume {
			// Resume an interrupted step, widened if its saved end cuts a row.
			if stepEnd, err = resumedStepEnd(ctx, conn, opts.ChainID, next, pending); err != nil {
				return err
			}
			if stepEnd >= opts.To {
				return fmt.Errorf("interrupted step %d-%d overlaps rows up to %d, past --to %d", next, pending, stepEnd, opts.To)
			}
			if err := saveBackfillState(ctx, conn, key, stepEnd, next); err != nil {
				return err
			}
		} else {
			var ok bool
			if stepEnd, ok, err = nextStepEnd(ctx, conn, opts.ChainID, next, opts.To, opts.RecomputeChunk); err != nil {
				return err
			}
			if !ok {
				break // nothing left inside the range
			}
			if err := saveBackfillState(ctx, conn, key, stepEnd, next); err != nil {
				return err
			}
		}
		resume = false
		if err := rebuildBalanceRange(ctx, conn, insertSQL, opts.ChainID, next, stepEnd); err != nil {
			return err
		}
		if err := saveBackfillState(ctx, conn, key, 0, stepEnd+1); err != nil {
			return err
		}
		slog.Info("revert-backfill: recomputed", "blocks", fmt.Sprintf("%d-%d", next, stepEnd),
			"progress", fmt.Sprintf("%.2f%%", 100*float64(stepEnd+1-opts.From)/float64(opts.To-opts.From)))
		next = stepEnd + 1
	}
	slog.Info("revert-backfill: recompute complete", "took", time.Since(start).Round(time.Second))
	return nil
}
