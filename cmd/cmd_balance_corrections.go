package cmd

import (
	"context"
	"encoding/hex"
	"fmt"
	"log/slog"
	"maps"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"icicle/pkg/chwrapper"
	"icicle/pkg/evmrpc"
	"icicle/pkg/evmsyncer"
)

const (
	// nativeAssetCall was a C-Chain precompile that called another contract.
	// raw_traces has nothing of what ran inside it. It was switched off for good
	// on 2022-09-07, just below nativeAssetCallEnd.
	nativeAssetCall    = "0x0100000000000000000000000000000000000002"
	nativeAssetCallEnd = 19_700_000

	zeroAddress = "0x0000000000000000000000000000000000000000"
	// feeAddress collects the burned fees, which native balances do not track.
	feeAddress = "0x0100000000000000000000000000000000000000"
)

// correctionBlocksSQL lists the blocks where AVAX may move without a trace: a
// nativeAssetCall, or a contract that self-destructs to itself, which burns its
// balance (since Etna only if it was created in the same transaction).
const correctionBlocksSQL = `SELECT DISTINCT block_number FROM (
	SELECT block_number FROM address_txs
	WHERE chain_id = @chain AND address = unhex(@precompile) AND block_number <= @last
	UNION ALL
	SELECT block_number FROM raw_traces
	WHERE chain_id = @chain AND to = unhex(@precompile) AND block_number <= least(@last, @precompile_end)
	UNION ALL
	SELECT block_number FROM address_traces
	WHERE chain_id = @chain AND call_type = 'SELFDESTRUCT' AND from = to AND value > 0 AND block_number <= @last
) WHERE block_number >= @from ORDER BY block_number SETTINGS max_execution_time = 3600`

// correctUntraced fills raw_balance_corrections: for every address touched in
// one of those blocks, the chain's balance change minus the change Icicle's raw
// data explains. It also records the blocks' rolled-back frames, so an ordinary
// rollback is not mistaken for an untraced transfer.
func correctUntraced(ctx context.Context, conn driver.Conn, opts BalanceAuditOptions, last uint32, fetcher *evmrpc.Fetcher) error {
	key := opts.key("untraced")
	_, next, _, err := loadBackfillState(ctx, conn, key)
	if err != nil {
		return err
	}
	slog.Info("balance-audit: looking for blocks with untraced transfers", "from", next, "to", last)
	blocks, err := loadBlocks(ctx, conn, correctionBlocksSQL,
		clickhouse.Named("chain", opts.ChainID), clickhouse.Named("precompile", nativeAssetCall[2:]),
		clickhouse.Named("precompile_end", uint32(nativeAssetCallEnd)),
		clickhouse.Named("from", next), clickhouse.Named("last", last))
	if err != nil {
		return err
	}
	const chunk = 100
	start, total := time.Now(), 0
	for done := 0; done < len(blocks); {
		if err := ctx.Err(); err != nil {
			return err
		}
		part := blocks[done:min(done+chunk, len(blocks))]
		n, err := correctBlocks(ctx, conn, opts, part, fetcher)
		if err != nil {
			return fmt.Errorf("correct %d-%d: %w", part[0], part[len(part)-1], err)
		}
		if err := saveBackfillState(ctx, conn, key, last, part[len(part)-1]+1); err != nil {
			return err
		}
		done, total = done+len(part), total+n
		eta := time.Duration(float64(time.Since(start)) * float64(len(blocks)-done) / float64(done))
		slog.Info("balance-audit: corrected untraced transfers", "blocks", done, "of", len(blocks), "corrections", total, "eta", eta.Round(time.Minute))
	}
	return nil
}

// touched holds the addresses to check in one block.
type touched struct {
	addresses map[string]bool // 0x-prefixed, lower case
	burned    map[string]bool // those that self-destructed to themselves
	hidden    bool            // the node's trace leaves out what a nativeAssetCall ran
}

func correctBlocks(ctx context.Context, conn driver.Conn, opts BalanceAuditOptions, blocks []uint32, fetcher *evmrpc.Fetcher) (int, error) {
	fetched, err := fetchRuns(fetcher, blockRuns(blocks), fetchWorkers(opts.revertOptions()))
	if err != nil {
		return 0, err
	}
	var reverts []evmsyncer.RevertFrame
	perBlock := make([]touched, len(blocks))
	all := map[string]bool{}
	for i, b := range fetched {
		f, err := evmsyncer.RevertedValueFrames(b)
		if err != nil {
			return 0, err
		}
		reverts = append(reverts, f...)
		if perBlock[i], err = touchedAddresses(b); err != nil {
			return 0, fmt.Errorf("block %d: %w", blocks[i], err)
		}
		if perBlock[i].hidden {
			slog.Warn("balance-audit: the trace leaves out what a nativeAssetCall ran, an address may be missing", "block", blocks[i])
		}
		maps.Copy(all, perBlock[i].addresses)
	}
	if err := insertReverts(ctx, conn, opts.ChainID, reverts); err != nil {
		return 0, err
	}

	addresses := slices.Sorted(maps.Keys(all))
	hexes := make([]string, len(addresses))
	for i, a := range addresses {
		hexes[i] = a[2:]
	}
	type at struct {
		address string
		block   uint32
	}
	explained := map[at]*big.Int{}
	if len(hexes) > 0 {
		rows, err := conn.Query(ctx, `SELECT concat('0x', lower(hex(address))), block_number, net FROM (`+
			blockDeltasSQL("block_number IN @blocks", false)+`) SETTINGS max_execution_time = 600`,
			clickhouse.Named("chain", opts.ChainID), clickhouse.Named("addresses", hexes), clickhouse.Named("blocks", blocks))
		if err != nil {
			return 0, err
		}
		defer rows.Close()
		for rows.Next() {
			var k at
			net := new(big.Int)
			if err := rows.Scan(&k.address, &k.block, net); err != nil {
				return 0, err
			}
			explained[k] = net
		}
		if err := rows.Err(); err != nil {
			return 0, err
		}
	}

	var keys []at
	var queries []evmrpc.BalanceQuery
	for i, b := range blocks {
		if b == 0 {
			continue
		}
		for _, a := range slices.Sorted(maps.Keys(perBlock[i].addresses)) {
			keys = append(keys, at{a, b})
			queries = append(queries, evmrpc.BalanceQuery{Address: a, Block: b - 1}, evmrpc.BalanceQuery{Address: a, Block: b})
		}
	}
	balances, err := fetcher.FetchBalances(queries)
	if err != nil {
		return 0, err
	}

	if err := conn.Exec(ctx, `DELETE FROM raw_balance_corrections WHERE chain_id = @chain AND block_number IN @blocks`,
		clickhouse.Named("chain", opts.ChainID), clickhouse.Named("blocks", blocks)); err != nil {
		return 0, err
	}
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO raw_balance_corrections (chain_id, block_number, address, amount)`)
	if err != nil {
		return 0, err
	}
	defer func() { _ = batch.Abort() }()
	n, sums := 0, map[uint32]*big.Int{}
	for i, k := range keys {
		amount := new(big.Int).Sub(balances[2*i+1], balances[2*i])
		if net := explained[k]; net != nil {
			amount.Sub(amount, net)
		}
		if amount.Sign() == 0 {
			continue
		}
		raw, err := hex.DecodeString(k.address[2:])
		if err != nil {
			return 0, err
		}
		if err := batch.Append(opts.ChainID, k.block, string(raw), amount); err != nil {
			return 0, err
		}
		n++
		if i, _ := slices.BinarySearch(blocks, k.block); !perBlock[i].burned[k.address] {
			if sums[k.block] == nil {
				sums[k.block] = new(big.Int)
			}
			sums[k.block].Add(sums[k.block], amount)
		}
	}
	// A transfer takes from one address what it gives another, so a sum other
	// than zero means an address was missed.
	for _, b := range blocks {
		if s := sums[b]; s != nil && s.Sign() != 0 {
			slog.Warn("balance-audit: corrections do not add up to zero, an address may be missing", "block", b, "wei", s.String())
		}
	}
	if n == 0 {
		return 0, nil
	}
	return n, chwrapper.RetryableBatchSend(batch)
}

// touchedAddresses returns the addresses whose balance may have changed in the
// block without a stored trace. For a nativeAssetCall those are all addresses in
// the fresh trace, which unlike raw_traces shows what ran inside the call. In
// case a node leaves that out, the call's input and the logs are read as well.
func touchedAddresses(nb *evmrpc.NormalizedBlock) (touched, error) {
	out := touched{addresses: map[string]bool{}, burned: map[string]bool{}}
	for i, tx := range nb.Block.Transactions {
		if i >= len(nb.Traces) || nb.Traces[i].Result == nil {
			return out, fmt.Errorf("tx %s has no trace", tx.Hash)
		}
		var inputs []string
		frames := map[string]bool{}
		var walk func(f *evmrpc.CallTrace, reverted bool)
		walk = func(f *evmrpc.CallTrace, reverted bool) {
			reverted = reverted || f.Error != ""
			from, to := strings.ToLower(f.From), strings.ToLower(f.To)
			frames[from], frames[to] = true, true
			if to == nativeAssetCall {
				inputs = append(inputs, f.Input)
				// A call that succeeded always ran at least the call it makes.
				out.hidden = out.hidden || f.Error == "" && len(f.Calls) == 0
			}
			if v := strings.TrimLeft(strings.TrimPrefix(f.Value, "0x"), "0"); !reverted && v != "" && from == to && strings.EqualFold(f.Type, "SELFDESTRUCT") {
				out.addresses[from], out.burned[from] = true, true
			}
			for j := range f.Calls {
				walk(&f.Calls[j], reverted)
			}
		}
		walk(nb.Traces[i].Result, false)
		if len(inputs) == 0 {
			continue
		}
		delete(frames, "") // a failed CREATE has no address
		maps.Copy(out.addresses, frames)
		out.addresses[strings.ToLower(tx.From)] = true
		for _, in := range inputs {
			// address (20 bytes), asset id (32), asset amount (32), then the call's
			// 4-byte selector and its arguments.
			in = strings.ToLower(strings.TrimPrefix(in, "0x"))
			if len(in) >= 40 {
				out.addresses["0x"+in[:40]] = true
			}
			if args := 2 * (20 + 32 + 32 + 4); len(in) > args {
				addAddressWords(out.addresses, in[args:])
			}
		}
		if i >= len(nb.Receipts) {
			return out, fmt.Errorf("tx %s has no receipt", tx.Hash)
		}
		for _, l := range nb.Receipts[i].Logs {
			out.addresses[strings.ToLower(l.Address)] = true
			for _, t := range l.Topics {
				addAddressWords(out.addresses, strings.TrimPrefix(t, "0x"))
			}
			addAddressWords(out.addresses, strings.TrimPrefix(l.Data, "0x"))
		}
	}
	delete(out.addresses, zeroAddress)
	delete(out.addresses, feeAddress)
	return out, nil
}

// addAddressWords adds every 32-byte word that looks like a padded address: 12
// zero bytes, then 20 that are not a small number.
func addAddressWords(out map[string]bool, data string) {
	data = strings.ToLower(data)
	for ; len(data) >= 64; data = data[64:] {
		if w := data[:64]; strings.Trim(w[:24], "0") == "" && strings.Trim(w[24:32], "0") != "" {
			out["0x"+w[24:]] = true
		}
	}
}

func loadBlocks(ctx context.Context, conn driver.Conn, query string, args ...any) ([]uint32, error) {
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []uint32
	for rows.Next() {
		var b uint32
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}
