package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// blockRange is the inclusive block range of native_balance_changes rows.
type blockRange struct{ From, To uint32 }

// pickStepEnd returns the largest block in [next, limit] where a recompute step
// can end without cutting through a row. ranges holds every range that
// overlaps [next, limit], sorted by From. Ranges can overlap: atomic-backfill
// adds one-block rows inside wider ones. A step ending inside a range would
// leave that row in place while both neighbouring steps count its blocks again.
//
// ok is false when no such block exists. A range that crosses the start of the
// step is an error; stepStart moves the start so there is none.
func pickStepEnd(ranges []blockRange, next, limit uint32) (end uint32, ok bool, err error) {
	var reach uint32
	for i, r := range ranges {
		if r.From < next {
			return 0, false, fmt.Errorf("row range %d-%d crosses the step start %d", r.From, r.To, next)
		}
		reach = max(reach, r.To)
		if reach > limit {
			break
		}
		if i == len(ranges)-1 || ranges[i+1].From > reach {
			end, ok = reach, true
		}
	}
	return end, ok, nil
}

// overlapClusters merges overlapping ranges, sorted by From, and returns the
// span of every group of two or more.
func overlapClusters(ranges []blockRange) []blockRange {
	var out []blockRange
	for i := 0; i < len(ranges); {
		span, j := ranges[i], i+1
		for j < len(ranges) && ranges[j].From <= span.To {
			span.To = max(span.To, ranges[j].To)
			j++
		}
		if j-i > 1 {
			out = append(out, span)
		}
		i = j
	}
	return out
}

// loadBlockRanges returns the distinct row ranges that overlap [from, to],
// sorted. skipAtomicOnly leaves out the rows atomic-backfill adds inside wider
// ranges: one block, no trace or gas amounts, and no wider row of the same
// wallet over that block. They double count nothing.
func loadBlockRanges(ctx context.Context, conn driver.Conn, chainID, from, to uint32, skipAtomicOnly bool) ([]blockRange, error) {
	q := `SELECT DISTINCT from_block, to_block FROM native_balance_changes
		WHERE chain_id = ? AND to_block >= ? AND from_block <= ?`
	args := []any{chainID, from, to}
	if skipAtomicOnly {
		const atomicOnly = `SELECT wallet, from_block AS block FROM native_balance_changes
			WHERE chain_id = ? AND to_block >= ? AND from_block <= ?
			  AND to_block = from_block AND deposits = 0 AND withdrawals = 0 AND gas_spent = 0`
		q += ` AND (to_block > from_block OR deposits > 0 OR withdrawals > 0 OR gas_spent > 0)
			UNION DISTINCT
			SELECT DISTINCT a.block AS from_block, a.block AS to_block
			FROM (SELECT wallet, from_block, to_block FROM native_balance_changes
				WHERE chain_id = ? AND to_block >= ? AND from_block <= ? AND to_block > from_block
				  AND wallet IN (SELECT wallet FROM (` + atomicOnly + `))) w
			INNER JOIN (` + atomicOnly + `) a ON w.wallet = a.wallet
			WHERE w.from_block <= a.block AND w.to_block >= a.block`
		args = append(args, chainID, from, to, chainID, from, to, chainID, from, to)
	}
	rows, err := conn.Query(ctx, `SELECT from_block, to_block FROM (`+q+`) ORDER BY from_block, to_block`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []blockRange
	for rows.Next() {
		var r blockRange
		if err := rows.Scan(&r.From, &r.To); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// firstStepBlock returns the first block at or after from that no row range
// crosses into, so the recompute never splits a row at its start.
func firstStepBlock(ctx context.Context, conn driver.Conn, chainID, from uint32) (uint32, error) {
	for {
		var end uint32
		var has uint8
		if err := conn.QueryRow(ctx, `SELECT max(to_block), toUInt8(count() > 0) FROM native_balance_changes
			WHERE chain_id = ? AND from_block < ? AND to_block >= ?`, chainID, from, from).Scan(&end, &has); err != nil {
			return 0, err
		}
		if has == 0 {
			return from, nil
		}
		from = end + 1
	}
}

// stepStart moves next back until no row range crosses it, so a step that
// follows a badly cut one also replaces the row it was cut from.
func stepStart(ctx context.Context, conn driver.Conn, chainID, next uint32) (uint32, error) {
	for {
		var from uint32
		var has uint8
		if err := conn.QueryRow(ctx, `SELECT min(from_block), toUInt8(count() > 0) FROM native_balance_changes
			WHERE chain_id = ? AND from_block < ? AND to_block >= ?`, chainID, next, next).Scan(&from, &has); err != nil {
			return 0, err
		}
		if has == 0 {
			return next, nil
		}
		next = from
	}
}

// nextStepEnd picks the end of the step starting at next, about chunk blocks
// long. It widens the step when the whole window is one uncuttable span or
// holds no rows. ok is false when nothing is left to recompute below to.
func nextStepEnd(ctx context.Context, conn driver.Conn, chainID, next, to, chunk uint32) (end uint32, ok bool, err error) {
	for size := uint64(max(chunk, 1)); ; size *= 2 {
		limit := uint32(min(uint64(next)+size, uint64(to)-1))
		ranges, err := loadBlockRanges(ctx, conn, chainID, next, limit, false)
		if err != nil {
			return 0, false, err
		}
		end, ok, err := pickStepEnd(ranges, next, limit)
		if err != nil || ok {
			return end, ok, err
		}
		if limit == to-1 {
			if len(ranges) > 0 {
				slog.Warn("revert-backfill: rows crossing --to left unchanged", "from", ranges[0].From, "to", to)
			}
			return 0, false, nil
		}
	}
}

// resumedStepEnd returns the end for an interrupted step saved as [next, end].
// Versions that picked ends inside a row may have saved it, so the end moves out
// until no remaining row crosses it.
func resumedStepEnd(ctx context.Context, conn driver.Conn, chainID, next, end uint32) (uint32, error) {
	for {
		ranges, err := loadBlockRanges(ctx, conn, chainID, next, end, false)
		if err != nil {
			return 0, err
		}
		reach := end
		for _, r := range ranges {
			reach = max(reach, r.To)
		}
		if reach == end {
			return end, nil
		}
		end = reach
	}
}

// rebuildBalanceRange replaces every row inside [from, to] with rows computed
// from raw data. No row may cross either end.
func rebuildBalanceRange(ctx context.Context, conn driver.Conn, insertSQL string, chainID, from, to uint32) error {
	if err := conn.Exec(ctx, `DELETE FROM native_balance_changes WHERE chain_id = ? AND from_block >= ? AND to_block <= ?`,
		chainID, from, to); err != nil {
		return fmt.Errorf("delete %d-%d: %w", from, to, err)
	}
	if err := conn.Exec(ctx, insertSQL,
		clickhouse.Named("chain_id", chainID),
		clickhouse.Named("from_block", from),
		clickhouse.Named("to_block", to)); err != nil {
		return fmt.Errorf("insert %d-%d (rows deleted, re-run to retry): %w", from, to, err)
	}
	return nil
}

// repairOverlaps rebuilds only the spans of [From, To) where row ranges
// overlap, which an earlier recompute left behind and which count their blocks
// twice. The one-block rows atomic-backfill adds do not mark a span.
//
// The span being rebuilt is saved before its rows are deleted, because a
// stopped run could not find it again. Run it while no recompute is active.
func repairOverlaps(ctx context.Context, conn driver.Conn, opts RevertBackfillOptions, insertSQL string) error {
	key := revertStateKey("repair", opts)
	rebuild := func(c blockRange) error {
		if err := saveBackfillState(ctx, conn, key, c.To, c.From); err != nil {
			return err
		}
		if err := rebuildBalanceRange(ctx, conn, insertSQL, opts.ChainID, c.From, c.To); err != nil {
			return err
		}
		return saveBackfillState(ctx, conn, key, 0, 0)
	}

	start := time.Now()
	pendingTo, pendingFrom, _, err := loadBackfillState(ctx, conn, key)
	if err != nil {
		return err
	}
	if pendingTo > 0 {
		slog.Info("revert-backfill: finishing interrupted repair", "blocks", fmt.Sprintf("%d-%d", pendingFrom, pendingTo))
		if err := rebuild(blockRange{pendingFrom, pendingTo}); err != nil {
			return err
		}
	}

	ranges, err := loadBlockRanges(ctx, conn, opts.ChainID, opts.From, opts.To-1, true)
	if err != nil {
		return err
	}
	clusters := overlapClusters(ranges)
	for _, c := range clusters {
		if c.From < opts.From || c.To >= opts.To {
			return fmt.Errorf("overlapping rows %d-%d reach outside %d-%d, widen --from/--to", c.From, c.To, opts.From, opts.To)
		}
	}
	slog.Info("revert-backfill: repairing overlapping rows", "chain_id", opts.ChainID, "spans", len(clusters))
	for i, c := range clusters {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := rebuild(c); err != nil {
			return err
		}
		slog.Info("revert-backfill: repaired", "blocks", fmt.Sprintf("%d-%d", c.From, c.To), "done", i+1, "of", len(clusters))
	}
	slog.Info("revert-backfill: repair complete", "spans", len(clusters), "took", time.Since(start).Round(time.Second))
	return nil
}
