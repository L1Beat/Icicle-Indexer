package xchain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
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
	Height uint64
	Time   time.Time
	Tx     *Tx
}

func insertFees(ctx context.Context, conn driver.Conn, rows []feeRow) error {
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO x_chain_tx_fees (block_number, block_time, tx_id, tx_type, fee)`)
	if err != nil {
		return err
	}
	defer func() { _ = batch.Abort() }()
	n := 0
	for _, r := range rows {
		fee, err := r.Tx.Fee()
		if err != nil {
			return err
		}
		if fee == 0 {
			continue
		}
		if err := batch.Append(r.Height, r.Time, r.Tx.ID, r.Tx.Type(), fee); err != nil {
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
				rows = append(rows, feeRow{b.Height, time.Unix(b.Time, 0).UTC(), tx})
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

// backfillState is what Backfill saves between pages.
type backfillState struct {
	Token    string `json:"token"` // next page
	Vertices int    `json:"vertices"`
	Txs      int    `json:"txs"`
	Done     bool   `json:"done"`
}

const pagesPerInsert = 50

// Backfill stores the fees from before the X-Chain had blocks. It resumes from
// stateFile. A transaction can be in several vertices. Vertices come newest
// first and the table keeps the last row it was given for a transaction, so the
// earliest vertex sets the time.
func Backfill(ctx context.Context, conn driver.Conn, c *Client, stateFile string) error {
	var st backfillState
	if b, err := os.ReadFile(stateFile); err == nil {
		if err := json.Unmarshal(b, &st); err != nil {
			return fmt.Errorf("%s: %w", stateFile, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if st.Txs > 0 {
		// The file outlives a wiped table. Progress without rows is worthless.
		var stored uint64
		if err := conn.QueryRow(ctx, `SELECT count() FROM x_chain_tx_fees WHERE block_number = 0`).Scan(&stored); err != nil {
			return err
		}
		if stored == 0 {
			slog.Warn("x-chain-backfill: the table has none of the saved progress, starting over", "state", stateFile)
			st = backfillState{}
			// Saved before any new row, or the next run would trust the old file.
			if err := saveState(stateFile, st); err != nil {
				return err
			}
		}
	}
	if st.Done {
		slog.Info("x-chain-backfill: already complete", "vertices", st.Vertices, "txs", st.Txs)
		return nil
	}
	slog.Info("x-chain-backfill: starting", "vertices_done", st.Vertices)
	for !st.Done {
		var rows []feeRow
		for range pagesPerInsert {
			page, err := c.vertices(ctx, st.Token)
			if err != nil {
				return err
			}
			first := len(rows)
			for _, v := range page.Vertices {
				for _, id := range v.Txs {
					rows = append(rows, feeRow{Time: time.Unix(v.Time, 0).UTC(), Tx: &Tx{ID: id}})
				}
			}
			g, gctx := errgroup.WithContext(ctx)
			g.SetLimit(concurrency)
			for i := first; i < len(rows); i++ {
				g.Go(func() (err error) {
					rows[i].Tx, err = c.Tx(gctx, rows[i].Tx.ID)
					return err
				})
			}
			if err := g.Wait(); err != nil {
				return err
			}
			st.Vertices += len(page.Vertices)
			st.Token = page.Next
			if page.Next == "" {
				st.Done = true
				break
			}
		}
		st.Txs += len(rows)
		if err := insertFees(ctx, conn, rows); err != nil {
			return err
		}
		if err := saveState(stateFile, st); err != nil {
			return err
		}
		at := ""
		if len(rows) > 0 {
			at = rows[len(rows)-1].Time.Format(time.DateOnly)
		}
		slog.Info("x-chain-backfill: stored", "vertices", st.Vertices, "txs", st.Txs, "back_to", at)
	}
	slog.Info("x-chain-backfill: complete", "vertices", st.Vertices, "txs", st.Txs)
	return nil
}

func saveState(file string, st backfillState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := os.WriteFile(file+".tmp", b, 0o644); err != nil {
		return err
	}
	return os.Rename(file+".tmp", file)
}
