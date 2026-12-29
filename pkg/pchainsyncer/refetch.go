package pchainsyncer

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"icicle/pkg/chwrapper"
	"icicle/pkg/pchainrpc"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// RefetchBlocks reads blocks from..to (both included) from the node and stores
// their transactions again. Safe to repeat: p_chain_txs keeps one row per
// transaction. After a failure, continue from the block in the error.
func RefetchBlocks(ctx context.Context, conn clickhouse.Conn, fetcher *pchainrpc.Fetcher, pchainID uint32, from, to, step uint64) error {
	start, logged := time.Now(), time.Now()
	txs := 0
	for next := from; next <= to; {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("stopped at block %d: %w", next, err)
		}
		end := min(next+step-1, to)
		blocks, err := fetcher.FetchBlockRangeJSON(int64(next), int64(end))
		if err != nil {
			return fmt.Errorf("stopped at block %d: %w", next, err)
		}
		wctx, cancel := chwrapper.WriteContext(ctx)
		err = InsertPChainTxs(wctx, conn, pchainID, blocks)
		cancel()
		if err != nil {
			return fmt.Errorf("stopped at block %d: %w", next, err)
		}
		for _, b := range blocks {
			txs += len(b.Transactions)
		}
		next = end + 1
		if time.Since(logged) > 15*time.Second && next <= to {
			logged = time.Now()
			eta := time.Duration(float64(time.Since(start)) / float64(next-from) * float64(to-next+1))
			slog.Info("pchain-refetch: stored", "next_block", next, "to", to, "txs", txs, "eta", eta.Round(time.Minute))
		}
	}
	slog.Info("pchain-refetch: complete", "from", from, "to", to, "txs", txs, "took", time.Since(start).Round(time.Second))
	return nil
}
