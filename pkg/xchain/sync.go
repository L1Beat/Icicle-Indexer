package xchain

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"golang.org/x/sync/errgroup"

	"icicle/pkg/chwrapper"
)

const (
	concurrency = 16  // parallel requests to our node
	syncBatch   = 500 // blocks per insert
	pollEvery   = 30 * time.Second
)

type feeRow struct {
	Height    uint64
	Time      time.Time
	Estimated bool // Time is not from the chain
	ID, Type  string
	Fee       uint64
}

func insertFees(ctx context.Context, conn driver.Conn, rows []feeRow) error {
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO x_chain_tx_fees (block_number, block_time, tx_id, tx_type, fee, time_estimated)`)
	if err != nil {
		return err
	}
	defer func() { _ = batch.Abort() }()
	n := 0
	for _, r := range rows {
		if r.Fee == 0 {
			continue
		}
		if err := batch.Append(r.Height, r.Time, r.ID, r.Type, r.Fee, r.Estimated); err != nil {
			return err
		}
		n++
	}
	if n == 0 {
		return nil
	}
	return chwrapper.RetryableBatchSend(batch)
}

// Sync stores the fees of every X-Chain block and keeps following the chain
// until ctx ends. The highest stored block is its watermark: batches are written
// in order, each in one insert.
func Sync(ctx context.Context, conn driver.Conn, c *Client) {
	for {
		if err := syncToTip(ctx, conn, c); err != nil && ctx.Err() == nil {
			slog.Error("X-Chain fee sync failed, will retry", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollEvery):
		}
	}
}

func syncToTip(ctx context.Context, conn driver.Conn, c *Client) error {
	var last uint64
	if err := conn.QueryRow(ctx, `SELECT max(block_number) FROM x_chain_tx_fees`).Scan(&last); err != nil {
		return err
	}
	tip, err := c.Height(ctx)
	if err != nil {
		return err
	}
	for from := last + 1; from <= tip; from += syncBatch {
		to := min(from+syncBatch-1, tip)
		blocks := make([]*Block, to-from+1)
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(concurrency)
		for i := range blocks {
			g.Go(func() (err error) {
				blocks[i], err = c.Block(gctx, from+uint64(i))
				return err
			})
		}
		if err := g.Wait(); err != nil {
			return err
		}
		var rows []feeRow
		for _, b := range blocks {
			for _, tx := range b.Txs {
				fee, err := tx.Fee()
				if err != nil {
					return err
				}
				rows = append(rows, feeRow{Height: b.Height, Time: time.Unix(b.Time, 0).UTC(), ID: tx.ID, Type: tx.Type(), Fee: fee})
			}
		}
		if err := insertFees(ctx, conn, rows); err != nil {
			return fmt.Errorf("blocks %d-%d: %w", from, to, err)
		}
		if to%(syncBatch*20) == 0 || (to == tip && to-last > syncBatch) {
			slog.Info("X-Chain fees synced", "block", to, "tip", tip)
		}
	}
	return nil
}
