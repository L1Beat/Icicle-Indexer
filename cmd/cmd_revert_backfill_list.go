package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"icicle/pkg/evmrpc"
	"icicle/pkg/evmsyncer"
)

// negativeSenderBlocksSQL lists two kinds of blocks in [from, to):
//
//   - blocks where an address whose native balance is currently negative sent
//     value from a nested frame of a successful transaction. Only a nested
//     frame can be rolled back while its transaction succeeds, so these are the
//     blocks whose missing revert records can push a sender below zero.
//   - every block with a value-moving SELFDESTRUCT in a successful transaction.
//     native_balances.sql counts SELFDESTRUCT, and raw_traces cannot tell a
//     rolled-back one from a real one for history ingested before
//     raw_traces.reverted, so all of them are re-traced. This makes the
//     SELFDESTRUCT revert records complete for the range.
//
// Arguments: list, chain_id, chain_id, from, to, chain_id, from, to.
const negativeSenderBlocksSQL = `INSERT INTO revert_block_lists (list, block_number)
SELECT DISTINCT ? AS list, block_number
FROM (
    SELECT block_number
    FROM address_traces
    WHERE chain_id = ?
      AND address IN (SELECT wallet FROM native_balances WHERE chain_id = ? AND balance < 0)
      AND from = address
      AND block_number >= ? AND block_number < ?
      AND value > 0
      AND length(trace_address) > 0
      AND tx_success
      AND call_type IN ('CALL', 'CREATE', 'CREATE2')
    UNION ALL
    SELECT block_number
    FROM address_traces
    WHERE chain_id = ?
      AND block_number >= ? AND block_number < ?
      AND call_type = 'SELFDESTRUCT'
      AND value > 0
      AND tx_success
)
SETTINGS max_threads = 8, max_bytes_before_external_group_by = 4000000000, max_memory_usage = 16000000000`

// snapshotBlockList builds the block list for opts once and returns its name
// and size. Rebuilding it on every start would follow balances as the repair
// changes them, so a resumed run could skip or repeat blocks.
func snapshotBlockList(ctx context.Context, conn driver.Conn, opts RevertBackfillOptions) (string, uint64, error) {
	list := revertStateKey("list", opts)
	_, done, found, err := loadBackfillState(ctx, conn, list)
	if err != nil {
		return "", 0, err
	}
	if !found || done != 1 {
		slog.Info("revert-backfill: snapshotting negative-sender blocks", "list", list)
		start := time.Now()
		// A snapshot interrupted before its state was saved may be partial.
		if err := conn.Exec(ctx, `DELETE FROM revert_block_lists WHERE list = ?`, list); err != nil {
			return "", 0, fmt.Errorf("clear list: %w", err)
		}
		if err := conn.Exec(ctx, negativeSenderBlocksSQL, list, opts.ChainID, opts.ChainID, opts.From, opts.To,
			opts.ChainID, opts.From, opts.To); err != nil {
			return "", 0, fmt.Errorf("build list: %w", err)
		}
		if err := saveBackfillState(ctx, conn, list, 0, 1); err != nil {
			return "", 0, err
		}
		slog.Info("revert-backfill: block list saved", "took", time.Since(start).Round(time.Second))
	}
	var n uint64
	if err := conn.QueryRow(ctx, `SELECT uniqExact(block_number) FROM revert_block_lists WHERE list = ?`, list).Scan(&n); err != nil {
		return "", 0, err
	}
	return list, n, nil
}

// blockRuns groups sorted block numbers into runs of consecutive blocks, so
// each run is one FetchBlockRange call.
func blockRuns(blocks []uint32) [][2]uint32 {
	var runs [][2]uint32
	for _, b := range blocks {
		if n := len(runs); n > 0 && runs[n-1][1]+1 == b {
			runs[n-1][1] = b
			continue
		}
		runs = append(runs, [2]uint32{b, b})
	}
	return runs
}

// fetchWorkers returns how many runs traceListedReverts fetches at once.
func fetchWorkers(opts RevertBackfillOptions) int {
	if opts.FetchWorkers > 0 {
		return opts.FetchWorkers
	}
	return 4 * max(opts.Concurrency, 1)
}

// fetchRuns fetches every run with up to workers runs in flight. The fetcher
// bounds the RPC requests across all of them. Blocks come back in run order.
func fetchRuns(fetcher *evmrpc.Fetcher, runs [][2]uint32, workers int) ([]*evmrpc.NormalizedBlock, error) {
	if workers < 1 {
		workers = 1
	}
	results := make([][]*evmrpc.NormalizedBlock, len(runs))
	errs := make([]error, len(runs))
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i, r := range runs {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, r [2]uint32) {
			defer wg.Done()
			defer func() { <-sem }()
			blocks, err := fetcher.FetchBlockRange(int64(r[0]), int64(r[1]))
			if err == nil && len(blocks) != int(r[1]-r[0]+1) {
				err = fmt.Errorf("got %d blocks, want %d", len(blocks), r[1]-r[0]+1)
			}
			if err != nil {
				errs[i] = fmt.Errorf("fetch %d-%d: %w", r[0], r[1], err)
				return
			}
			results[i] = blocks
		}(i, r)
	}
	wg.Wait()
	var out []*evmrpc.NormalizedBlock
	for i, r := range runs {
		if errs[i] != nil {
			return nil, errs[i]
		}
		for j, b := range results[i] {
			if b == nil {
				return nil, fmt.Errorf("missing block %d", r[0]+uint32(j))
			}
			out = append(out, b)
		}
	}
	return out, nil
}

// traceListedReverts is the --negative-senders trace phase: it re-traces only
// the snapshotted blocks, in ascending order, and records their reverted value
// frames like traceReverts. It shares traceReverts' state key and marks the
// whole [From, To) traced when done, so --recompute accepts the range.
func traceListedReverts(ctx context.Context, conn driver.Conn, opts RevertBackfillOptions) error {
	key := revertStateKey("trace", opts)
	if _, next, _, err := loadBackfillState(ctx, conn, key); err != nil {
		return err
	} else if next >= opts.To {
		slog.Info("revert-backfill: trace phase already complete", "from", opts.From, "to", opts.To)
		return nil
	}
	list, _, err := snapshotBlockList(ctx, conn, opts)
	if err != nil {
		return err
	}
	fetcher := newRevertFetcher(ctx, opts)
	defer fetcher.Close()
	return traceBlockList(ctx, conn, opts, key, list, fetcher)
}

// traceBlockList re-traces the blocks of a revert_block_lists list inside
// [From, To), keeping its progress under key.
func traceBlockList(ctx context.Context, conn driver.Conn, opts RevertBackfillOptions, key, list string, fetcher *evmrpc.Fetcher) error {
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
	var remaining uint64
	if err := conn.QueryRow(ctx, `SELECT uniqExact(block_number) FROM revert_block_lists WHERE list = ? AND block_number >= ?`,
		list, next).Scan(&remaining); err != nil {
		return err
	}

	slog.Info("revert-backfill: tracing listed blocks", "chain_id", opts.ChainID, "from", next, "to", opts.To,
		"remaining", remaining)
	start := time.Now()
	var traced uint64
	var total int
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		rows, err := conn.Query(ctx, `SELECT DISTINCT block_number FROM revert_block_lists
			WHERE list = ? AND block_number >= ? AND block_number < ? ORDER BY block_number LIMIT ?`,
			list, next, opts.To, opts.TraceChunk)
		if err != nil {
			return err
		}
		var blocks []uint32
		for rows.Next() {
			var b uint32
			if err := rows.Scan(&b); err != nil {
				rows.Close()
				return err
			}
			blocks = append(blocks, b)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(blocks) == 0 {
			break
		}

		fetched, err := fetchRuns(fetcher, blockRuns(blocks), fetchWorkers(opts))
		if err != nil {
			return err
		}
		var frames []evmsyncer.RevertFrame
		for _, b := range fetched {
			f, err := evmsyncer.RevertedValueFrames(b)
			if err != nil {
				return err
			}
			frames = append(frames, f...)
		}
		// The chunk is fully traced: finish recording it even if a stop
		// arrives now, so it is not traced again on resume.
		end := blocks[len(blocks)-1] + 1
		writeCtx := context.WithoutCancel(ctx)
		if err := insertReverts(writeCtx, conn, opts.ChainID, frames); err != nil {
			return fmt.Errorf("insert %d-%d: %w", blocks[0], end-1, err)
		}
		if err := saveBackfillState(writeCtx, conn, key, opts.To, end); err != nil {
			return err
		}
		traced += uint64(len(blocks))
		total += len(frames)
		done := float64(traced) / float64(max(remaining, 1))
		eta := time.Duration(float64(time.Since(start)) * (1 - done) / done)
		slog.Info("revert-backfill: traced", "blocks", fmt.Sprintf("%d-%d", blocks[0], end-1), "listed_blocks", len(blocks),
			"reverted_value_frames", len(frames), "total", total, "progress", fmt.Sprintf("%.2f%%", 100*done), "eta", eta.Round(time.Minute))
		next = end
	}
	// Every listed block is traced: mark the whole range so --recompute runs.
	if err := saveBackfillState(context.WithoutCancel(ctx), conn, key, opts.To, opts.To); err != nil {
		return err
	}
	slog.Info("revert-backfill: trace phase complete", "listed_blocks", traced, "frames", total, "took", time.Since(start).Round(time.Second))
	return nil
}
