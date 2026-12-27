package cmd

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"icicle/pkg/chwrapper"
	"icicle/pkg/evmrpc"
)

// BalanceAuditOptions configures balance-audit.
type BalanceAuditOptions struct {
	ChainID     uint32
	To          uint32 // audit balances as of the last row boundary below this block
	RPC         string // archive node
	Concurrency int    // parallel RPC requests
	Workers     int    // wrong wallets located at once
	DebugBatch  int    // --fix: trace calls per request
	AllWallets  bool   // also check wallets that pay gas
	Fix         bool
	SQLDir      string
}

// auditDigits is how many leading hex digits split the wallets into steps, each
// saved when done: 3 digits make 4096 steps. Tests use fewer.
var auditDigits = 3

// RunBalanceAudit runs one of two resumable phases.
//
// Phase 1 (default) compares the native balance of every contract that sent
// value with eth_getBalance and narrows each difference down to the blocks it
// comes from. Contracts are the wallets that never paid gas. Only they can send
// from a nested frame, and a transfer rolled back there is wrong for its sender
// too, so fixing the senders fixes the receivers. Results go to balance_audit,
// the blocks to revert_block_lists. Balances are not changed.
//
// Phase 2 (--fix) re-traces the listed blocks, records their rolled-back frames
// in raw_trace_reverts. It then finds the transfers the node's traces leave out
// (see correctUntraced), and rebuilds only the row ranges that hold either. It
// clears the audit's progress, so the next phase 1 run is a fresh check.
func RunBalanceAudit(ctx context.Context, opts BalanceAuditOptions) {
	if opts.To == 0 || opts.RPC == "" {
		log.Fatalf("balance-audit: --to and an archive node RPC are required")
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
	if last, err := readNativeBalancesWatermark(ctx, conn); err != nil {
		log.Fatalf("balance-audit: %v", err)
	} else if uint64(opts.To) > last+1 {
		log.Fatalf("balance-audit: --to %d is above the native_balances watermark %d", opts.To, last)
	}
	fetcher := newRevertFetcher(ctx, opts.revertOptions())
	defer fetcher.Close()

	if opts.Fix {
		if err := fixAuditedBalances(ctx, conn, opts, fetcher); err != nil {
			log.Fatalf("balance-audit fix: %v", err)
		}
		return
	}
	if err := auditBalances(ctx, conn, opts, fetcher.FetchBalances); err != nil {
		log.Fatalf("balance-audit: %v", err)
	}
}

func (o BalanceAuditOptions) revertOptions() RevertBackfillOptions {
	return RevertBackfillOptions{ChainID: o.ChainID, From: 0, To: o.To, RPC: o.RPC, TraceChunk: 1000,
		Concurrency: o.Concurrency, DebugBatch: o.DebugBatch, SQLDir: o.SQLDir}
}

// key names the state of one audit. The two wallet selections are separate
// audits, each with its own progress, results and blocks.
func (o BalanceAuditOptions) key(phase string) string {
	if o.AllWallets {
		phase += "-all"
	}
	return fmt.Sprintf("balance-%s:%d:%d", phase, o.ChainID, o.To)
}

type balanceFetch func([]evmrpc.BalanceQuery) ([]*big.Int, error)

// badSteps returns the 1-based steps at which err changes, where err[0] and
// err[n] are known and errAt looks up others in batches. It halves only spans
// whose ends differ, so errors that cancel out inside a span stay unseen: they
// do not affect the balance after it.
func badSteps(n int, first, last *big.Int, errAt func([]int) ([]*big.Int, error)) ([]int, error) {
	type span struct {
		lo, hi int
		a, b   *big.Int
	}
	var bad []int
	spans := []span{{0, n, first, last}}
	for len(spans) > 0 {
		var open []span
		var mids []int
		for _, s := range spans {
			if s.a.Cmp(s.b) == 0 || s.hi <= s.lo {
				continue
			}
			if s.hi-s.lo == 1 {
				bad = append(bad, s.hi)
				continue
			}
			open, mids = append(open, s), append(mids, (s.lo+s.hi)/2)
		}
		if len(mids) == 0 {
			break
		}
		errs, err := errAt(mids)
		if err != nil {
			return nil, err
		}
		spans = spans[:0]
		for i, s := range open {
			spans = append(spans, span{s.lo, mids[i], s.a, errs[i]}, span{mids[i], s.hi, errs[i], s.b})
		}
	}
	return bad, nil
}

// delta is the net change Icicle recorded over [From, To].
type delta struct {
	blockRange
	Net *big.Int
}

// mergeDeltas joins overlapping ranges, sorted by From: atomic-backfill adds
// one-block rows inside wider ones, and a balance is only defined between them.
func mergeDeltas(rows []delta) []delta {
	var out []delta
	for _, r := range rows {
		if n := len(out); n > 0 && r.From <= out[n-1].To {
			out[n-1].To = max(out[n-1].To, r.To)
			out[n-1].Net = new(big.Int).Add(out[n-1].Net, r.Net)
			continue
		}
		out = append(out, r)
	}
	return out
}

// badDeltas returns the indexes of the deltas that disagree with the chain,
// and the error (Icicle minus chain) before each and at the end of each.
// A change the chain made in a block Icicle has no delta for counts towards the
// next delta. start is Icicle's balance before the first delta, first and last the errors
// before the first and after the last one.
func badDeltas(address string, ds []delta, start, first, last *big.Int, fetch balanceFetch) (idx []int, before, after map[int]*big.Int, err error) {
	sums := make([]*big.Int, len(ds)+1)
	sums[0] = start
	for i, d := range ds {
		sums[i+1] = new(big.Int).Add(sums[i], d.Net)
	}
	errs := map[int]*big.Int{0: first, len(ds): last}
	steps, err := badSteps(len(ds), first, last, func(at []int) ([]*big.Int, error) {
		qs := make([]evmrpc.BalanceQuery, len(at))
		for i, s := range at {
			qs[i] = evmrpc.BalanceQuery{Address: address, Block: ds[s-1].To}
		}
		got, err := fetch(qs)
		if err != nil {
			return nil, err
		}
		for i, s := range at {
			got[i] = new(big.Int).Sub(sums[s], got[i])
			errs[s] = got[i]
		}
		return got, nil
	})
	if err != nil {
		return nil, nil, nil, err
	}
	before, after = map[int]*big.Int{}, map[int]*big.Int{}
	for _, s := range steps {
		idx = append(idx, s-1)
		before[s-1], after[s-1] = errs[s-1], errs[s]
	}
	return idx, before, after, nil
}

type wrongWallet struct {
	Wallet string // raw 20 bytes
	Diff   *big.Int
	Blocks []uint32 // where the difference comes from
}

func auditBalances(ctx context.Context, conn driver.Conn, opts BalanceAuditOptions, fetch balanceFetch) error {
	key, auditSlices := opts.key("audit"), uint32(1)<<(4*auditDigits)
	last, slice, found, err := loadBackfillState(ctx, conn, key)
	if err != nil {
		return err
	}
	if !found || last == 0 {
		// No row may cross the audited block.
		next, err := stepStart(ctx, conn, opts.ChainID, opts.To)
		if err != nil {
			return err
		}
		if next == 0 {
			return errors.New("no balances below --to")
		}
		last, slice = next-1, 0
		if err := conn.Exec(ctx, `DELETE FROM balance_audit WHERE audit = ?`, key); err != nil {
			return err
		}
		if err := conn.Exec(ctx, `DELETE FROM revert_block_lists WHERE list = ?`, key); err != nil {
			return err
		}
		if err := saveBackfillState(ctx, conn, key, last, 0); err != nil {
			return err
		}
	}
	slog.Info("balance-audit: comparing with the chain", "chain_id", opts.ChainID, "block", last, "all_wallets", opts.AllWallets, "step", slice, "of", auditSlices)
	start, first := time.Now(), slice
	var checked, wrong int
	for ; slice < auditSlices; slice++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, bad, err := auditSlice(ctx, conn, opts, last, slice, fetch)
		if err != nil {
			return fmt.Errorf("step %d: %w", slice, err)
		}
		if err := saveWrongWallets(ctx, conn, key, bad); err != nil {
			return err
		}
		if err := saveBackfillState(ctx, conn, key, last, slice+1); err != nil {
			return err
		}
		checked, wrong = checked+n, wrong+len(bad)
		if done := slice + 1 - first; done%32 == 0 || slice == auditSlices-1 {
			eta := time.Since(start) / time.Duration(done) * time.Duration(auditSlices-slice-1)
			slog.Info("balance-audit: checked", "wallets", checked, "wrong", wrong,
				"progress", fmt.Sprintf("%.1f%%", 100*float64(slice+1)/float64(auditSlices)), "eta", eta.Round(time.Minute))
		}
	}
	return reportAudit(ctx, conn, key, last)
}

func reportAudit(ctx context.Context, conn driver.Conn, key string, block uint32) error {
	var wallets, unlocated, blocks uint64
	var avax float64
	if err := conn.QueryRow(ctx, `SELECT count(), countIf(blocks = 0), sum(abs(toFloat64(diff))) / 1e18 FROM (SELECT * FROM balance_audit FINAL) WHERE audit = ?`,
		key).Scan(&wallets, &unlocated, &avax); err != nil {
		return err
	}
	if err := conn.QueryRow(ctx, `SELECT uniqExact(block_number) FROM revert_block_lists WHERE list = ?`, key).Scan(&blocks); err != nil {
		return err
	}
	slog.Info("balance-audit: audit complete", "block", block, "wrong_wallets", wallets, "wrong_avax", fmt.Sprintf("%.4f", avax),
		"blocks_to_recheck", blocks, "wallets_without_blocks", unlocated)
	return nil
}

// auditSlice checks the wallets whose address starts with slice in hex.
func auditSlice(ctx context.Context, conn driver.Conn, opts BalanceAuditOptions, last, slice uint32, fetch balanceFetch) (int, []wrongWallet, error) {
	prefix := fmt.Sprintf("%0*x", auditDigits, slice)
	lo, hi := prefix+strings.Repeat("0", 40-auditDigits), prefix+strings.Repeat("f", 40-auditDigits)
	contracts := `HAVING sum(withdrawals) > 0 AND sum(gas_spent) = 0`
	if opts.AllWallets {
		contracts = ""
	}
	rows, err := conn.Query(ctx, `SELECT wallet,
			toInt256(sum(deposits)) + toInt256(sum(atomic_in)) - toInt256(sum(withdrawals)) - toInt256(sum(atomic_out)) - toInt256(sum(gas_spent))
		FROM native_balance_changes FINAL
		WHERE chain_id = ? AND wallet >= unhex(?) AND wallet <= unhex(?) AND to_block <= ?
		GROUP BY wallet `+contracts+` ORDER BY wallet SETTINGS max_execution_time = 600`, opts.ChainID, lo, hi, last)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	var wallets []string
	var balances []*big.Int
	var queries []evmrpc.BalanceQuery
	for rows.Next() {
		var w string
		var b big.Int
		if err := rows.Scan(&w, &b); err != nil {
			return 0, nil, err
		}
		wallets, balances = append(wallets, w), append(balances, &b)
		queries = append(queries, evmrpc.BalanceQuery{Address: "0x" + hex.EncodeToString([]byte(w)), Block: last})
	}
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}
	chain, err := fetch(queries)
	if err != nil {
		return 0, nil, err
	}
	var bad []wrongWallet
	for i, w := range wallets {
		if d := new(big.Int).Sub(balances[i], chain[i]); d.Sign() != 0 {
			bad = append(bad, wrongWallet{Wallet: w, Diff: d})
		}
	}
	errs := make([]error, len(bad))
	sem := make(chan struct{}, max(opts.Workers, 1))
	var wg sync.WaitGroup
	for i := range bad {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if bad[i].Blocks, errs[i] = locateBlocks(ctx, conn, opts.ChainID, last, bad[i], fetch); errs[i] != nil {
				errs[i] = fmt.Errorf("locate 0x%x: %w", bad[i].Wallet, errs[i])
			}
		}()
	}
	wg.Wait()
	return len(wallets), bad, errors.Join(errs...)
}

// locateBlocks narrows a wrong balance down to row ranges, then to blocks.
func locateBlocks(ctx context.Context, conn driver.Conn, chainID, last uint32, w wrongWallet, fetch balanceFetch) ([]uint32, error) {
	address := "0x" + hex.EncodeToString([]byte(w.Wallet))
	ranges, err := loadDeltas(ctx, conn, `SELECT from_block, to_block,
			toInt256(deposits) + toInt256(atomic_in) - toInt256(withdrawals) - toInt256(atomic_out) - toInt256(gas_spent)
		FROM native_balance_changes FINAL WHERE chain_id = ? AND wallet = unhex(?) AND to_block <= ? ORDER BY from_block, to_block`,
		chainID, address[2:], last)
	if err != nil {
		return nil, err
	}
	ranges = mergeDeltas(ranges)
	idx, before, after, err := badDeltas(address, ranges, new(big.Int), new(big.Int), w.Diff, fetch)
	if err != nil {
		return nil, err
	}
	var blocks []uint32
	next, balance := 0, new(big.Int)
	for _, i := range idx {
		for ; next < i; next++ {
			balance.Add(balance, ranges[next].Net)
		}
		r := ranges[i]
		perBlock, err := loadDeltas(ctx, conn, `SELECT block_number, block_number, net FROM (`+
			blockDeltasSQL("block_number >= @from AND block_number <= @to", true)+`) ORDER BY block_number SETTINGS max_execution_time = 600`,
			clickhouse.Named("chain", chainID), clickhouse.Named("addresses", []string{address[2:]}),
			clickhouse.Named("from", r.From), clickhouse.Named("to", r.To))
		if err != nil {
			return nil, err
		}
		sum := new(big.Int)
		for _, d := range perBlock {
			sum.Add(sum, d.Net)
		}
		if sum.Cmp(r.Net) != 0 {
			// The blocks do not add up to the row, so halving could name the wrong
			// one. The row may predate a recorded rollback, which perBlock leaves
			// out, so list every block where the wallet moved value.
			all, err := loadDeltas(ctx, conn, valueBlocksSQL, chainID, r.From, r.To, address[2:], address[2:])
			if err != nil {
				return nil, err
			}
			slog.Warn("balance-audit: traces do not add up to the balance row, listing all its blocks", "wallet", address,
				"blocks", fmt.Sprintf("%d-%d", r.From, r.To), "listed", len(all))
			for _, d := range all {
				blocks = append(blocks, d.To)
			}
			continue
		}
		bad, _, _, err := badDeltas(address, perBlock, new(big.Int).Set(balance), before[i], after[i], fetch)
		if err != nil {
			return nil, err
		}
		for _, b := range bad {
			blocks = append(blocks, perBlock[b].To)
		}
	}
	return blocks, nil
}

// blockDeltasSQL is the net change per address and block, from the same sources
// native_balances.sql sums, read through the address-ordered tables. inBlocks
// is the condition on block_number.
func blockDeltasSQL(inBlocks string, corrections bool) string {
	const wallets = `(SELECT toFixedString(unhex(arrayJoin(@addresses)), 20))`
	q := `SELECT address, block_number, sum(net) AS net FROM (
	SELECT address, block_number, if(to = address, toInt256(value), toInt256(0)) - if(from = address, toInt256(value), toInt256(0)) AS net
	FROM (SELECT * FROM address_traces FINAL
		WHERE chain_id = @chain AND address IN ` + wallets + ` AND ` + inBlocks + `)
	WHERE value > 0 AND tx_success AND call_type IN ('CALL', 'CREATE', 'CREATE2', 'SELFDESTRUCT')
		AND (tx_hash, trace_address) NOT IN (
			SELECT tx_hash, trace_address FROM raw_trace_reverts
			WHERE chain_id = @chain AND ` + inBlocks + `
			UNION ALL
			SELECT tx_hash, trace_address FROM raw_traces
			WHERE chain_id = @chain AND ` + inBlocks + ` AND reverted AND value > 0)
	UNION ALL
	SELECT t.address AS address, t.block_number AS block_number,
		-toInt256(toUInt256(t.gas_used) * toUInt256(if(c.charged > 0, c.charged, t.gas_price))) AS net
	FROM (SELECT * FROM address_txs FINAL
		WHERE chain_id = @chain AND address IN ` + wallets + ` AND from = address AND ` + inBlocks + `) AS t
	LEFT ANY JOIN (SELECT hash, gas_price AS charged FROM raw_tx_gas_prices
		WHERE chain_id = @chain AND ` + inBlocks + `) AS c ON t.hash = c.hash
	UNION ALL
	SELECT address, block_number, if(kind = 'import', 1, -1) * toInt256(amount) * 1000000000 AS net
	FROM (SELECT * FROM raw_atomic_transfers FINAL
		WHERE chain_id = @chain AND address IN ` + wallets + ` AND ` + inBlocks + `)`
	if corrections {
		q += `
	UNION ALL
	SELECT address, block_number, amount AS net
	FROM (SELECT * FROM raw_balance_corrections FINAL
		WHERE chain_id = @chain AND address IN ` + wallets + ` AND ` + inBlocks + `)`
	}
	return q + `
) GROUP BY address, block_number`
}

// valueBlocksSQL lists the blocks with a value-moving frame of one wallet,
// rolled back or not, straight from raw_traces.
const valueBlocksSQL = `SELECT DISTINCT block_number, block_number, toInt256(0) FROM raw_traces
	WHERE chain_id = ? AND block_number >= ? AND block_number <= ? AND (from = unhex(?) OR to = unhex(?))
		AND value > 0 AND tx_success AND call_type IN ('CALL', 'CREATE', 'CREATE2', 'SELFDESTRUCT')
	ORDER BY block_number SETTINGS max_execution_time = 600`

func loadDeltas(ctx context.Context, conn driver.Conn, query string, args ...any) ([]delta, error) {
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []delta
	for rows.Next() {
		d := delta{Net: new(big.Int)}
		if err := rows.Scan(&d.From, &d.To, d.Net); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func saveWrongWallets(ctx context.Context, conn driver.Conn, key string, bad []wrongWallet) error {
	if len(bad) == 0 {
		return nil
	}
	list, err := conn.PrepareBatch(ctx, `INSERT INTO revert_block_lists (list, block_number)`)
	if err != nil {
		return err
	}
	defer func() { _ = list.Abort() }()
	var blocks int
	for _, w := range bad {
		for _, b := range w.Blocks {
			if err := list.Append(key, b); err != nil {
				return err
			}
			blocks++
		}
	}
	if blocks > 0 {
		if err := chwrapper.RetryableBatchSend(list); err != nil {
			return err
		}
	}
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO balance_audit (audit, wallet, diff, blocks)`)
	if err != nil {
		return err
	}
	defer func() { _ = batch.Abort() }()
	for _, w := range bad {
		if err := batch.Append(key, w.Wallet, w.Diff, uint32(len(w.Blocks))); err != nil {
			return err
		}
	}
	return chwrapper.RetryableBatchSend(batch)
}

func fixAuditedBalances(ctx context.Context, conn driver.Conn, opts BalanceAuditOptions, fetcher *evmrpc.Fetcher) error {
	list, auditSlices := opts.key("audit"), uint32(1)<<(4*auditDigits)
	last, slice, found, err := loadBackfillState(ctx, conn, list)
	if err != nil {
		return err
	}
	if !found || last == 0 || slice < auditSlices {
		return fmt.Errorf("the audit for --to %d is not complete (step %d of %d), run it without --fix first", opts.To, slice, auditSlices)
	}
	if err := traceBlockList(ctx, conn, opts.revertOptions(), opts.key("trace"), list, fetcher); err != nil {
		return err
	}
	if err := correctUntraced(ctx, conn, opts, last, fetcher); err != nil {
		return err
	}
	fileSQL, err := os.ReadFile(filepath.Join(opts.SQLDir, "evm_incremental", "native_balances.sql"))
	if err != nil {
		return err
	}
	insertSQL, err := recomputeInsertSQL(string(fileSQL))
	if err != nil {
		return err
	}
	if err := rebuildListedRanges(ctx, conn, opts, list, last, insertSQL); err != nil {
		return err
	}
	// Audit last: until it is cleared, a stopped run repeats finished phases.
	for _, phase := range []string{"trace", "untraced", "rebuild", "audit"} {
		if err := saveBackfillState(ctx, conn, opts.key(phase), 0, 0); err != nil {
			return err
		}
	}
	slog.Info("balance-audit: fix complete, run the audit again to check it")
	return nil
}

// rebuildListedRanges rebuilds the row ranges that hold a listed block with a
// recorded rollback, and those that hold a balance correction. State works like in recomputeNativeBalances: next is the
// first block not yet rebuilt, cutoff the end of a rebuild that may have
// deleted its rows already, or 0.
func rebuildListedRanges(ctx context.Context, conn driver.Conn, opts BalanceAuditOptions, list string, last uint32, insertSQL string) error {
	key := opts.key("rebuild")
	pending, next, _, err := loadBackfillState(ctx, conn, key)
	if err != nil {
		return err
	}
	rebuild := func(r blockRange) error {
		if err := saveBackfillState(ctx, conn, key, r.To, r.From); err != nil {
			return err
		}
		if err := rebuildBalanceRange(ctx, conn, insertSQL, opts.ChainID, r.From, r.To); err != nil {
			return err
		}
		return saveBackfillState(ctx, conn, key, 0, r.To+1)
	}
	if pending > 0 {
		if err := rebuild(blockRange{next, pending}); err != nil {
			return err
		}
		next = pending + 1
	}
	blocks, err := loadBlocks(ctx, conn, `SELECT DISTINCT block_number FROM (
			SELECT block_number FROM raw_trace_reverts WHERE chain_id = @chain
				AND block_number IN (SELECT block_number FROM revert_block_lists WHERE list = @list)
			UNION ALL
			SELECT block_number FROM raw_balance_corrections WHERE chain_id = @chain
		) WHERE block_number >= @from AND block_number <= @last ORDER BY block_number`,
		clickhouse.Named("chain", opts.ChainID), clickhouse.Named("list", list),
		clickhouse.Named("from", next), clickhouse.Named("last", last))
	if err != nil {
		return err
	}
	ranges, err := loadBlockRanges(ctx, conn, opts.ChainID, next, last, false)
	if err != nil {
		return err
	}
	todo := rangesWithBlocks(ranges, blocks)
	slog.Info("balance-audit: rebuilding balance ranges", "ranges", len(todo), "blocks_to_apply", len(blocks))
	start := time.Now()
	for i, r := range todo {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := rebuild(r); err != nil {
			return err
		}
		eta := time.Since(start) / time.Duration(i+1) * time.Duration(len(todo)-i-1)
		slog.Info("balance-audit: rebuilt", "blocks", fmt.Sprintf("%d-%d", r.From, r.To), "done", i+1, "of", len(todo), "eta", eta.Round(time.Minute))
	}
	return nil
}

// rangesWithBlocks merges overlapping ranges and returns those that hold one of
// the blocks. Both inputs are sorted.
func rangesWithBlocks(ranges []blockRange, blocks []uint32) []blockRange {
	var merged, out []blockRange
	for _, r := range ranges {
		if n := len(merged); n > 0 && r.From <= merged[n-1].To {
			merged[n-1].To = max(merged[n-1].To, r.To)
			continue
		}
		merged = append(merged, r)
	}
	i := 0
	for _, r := range merged {
		for i < len(blocks) && blocks[i] < r.From {
			i++
		}
		if i < len(blocks) && blocks[i] <= r.To {
			out = append(out, r)
		}
	}
	return out
}
