package cmd

import (
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"icicle/pkg/chwrapper"
)

func TestDiffGasPrices(t *testing.T) {
	h := func(b string) (raw, hexed string) {
		s := strings.Repeat(b, 32)
		r, _ := hex.DecodeString(s)
		return string(r), "0x" + s
	}
	aRaw, aHex := h("aa")
	bRaw, bHex := h("bb")
	stored := []storedPrice{{Block: 1, Hash: aRaw, Price: 10}, {Block: 1, Hash: bRaw, Price: 10}}
	got, err := diffGasPrices(stored, map[string]uint64{aHex: 10, bHex: 7})
	if err != nil || len(got) != 1 || got[0].Hash != bRaw || got[0].Charged != 7 || got[0].Price != 10 {
		t.Fatalf("got %+v, %v", got, err)
	}
	if _, err := diffGasPrices(stored, map[string]uint64{aHex: 10}); err == nil {
		t.Fatal("a transaction without a receipt must be an error")
	}
}

// TestGasPriceBackfillAgainstClickHouse runs both phases and the balance
// recompute on a throwaway server, like TestRecomputeAgainstClickHouse.
func TestGasPriceBackfillAgainstClickHouse(t *testing.T) {
	addr := os.Getenv("ICICLE_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("ICICLE_TEST_CLICKHOUSE not set")
	}
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	admin, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}})
	must(err)
	defer admin.Close()
	const db = "icicle_gas_price_test"
	must(admin.Exec(ctx, "DROP DATABASE IF EXISTS "+db))
	must(admin.Exec(ctx, "CREATE DATABASE "+db))
	defer func() { _ = admin.Exec(ctx, "DROP DATABASE "+db) }()
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Database: db}})
	must(err)
	defer conn.Close()
	must(chwrapper.CreateTables(conn))
	tables, err := os.ReadFile("../pkg/evmindexer/indexer_tables.sql")
	must(err)
	must(chwrapper.ExecuteSql(conn, string(tables)))
	must(chwrapper.CreateIndexerWatermarks(ctx, conn))
	b, err := os.ReadFile("../sql/evm_incremental/native_balances.sql")
	must(err)
	must(chwrapper.ExecuteSql(conn, string(b[:strings.Index(string(b), "INSERT INTO native_balance_changes")])))
	insertSQL, err := recomputeInsertSQL(string(b))
	must(err)

	// Blocks 1..100, 30 minutes apart, one tx each: 1000 gas at a stored 20 gwei
	// with a header base fee of 19 gwei. Even blocks were charged 15 gwei. Block
	// 7 is a legacy tx, which is never looked up.
	const gwei = 1_000_000_000
	must(conn.Exec(ctx, `INSERT INTO raw_blocks (chain_id, block_number, block_time)
		SELECT 43114, number + 1, toDateTime64('2026-12-01 00:00:00', 3, 'UTC') + toIntervalMinute(30 * number) FROM numbers(100)`))
	must(conn.Exec(ctx, `INSERT INTO raw_txs (chain_id, hash, block_number, block_time, from, gas_used, gas_price, base_fee_per_gas, type, success)
		SELECT 43114, unhex(leftPad(hex(number + 1), 64, '0')), number + 1,
			toDateTime64('2026-12-01 00:00:00', 3, 'UTC') + toIntervalMinute(30 * number),
			unhex(repeat('aa', 20)), 1000, 20000000000, 19000000000, if(number + 1 = 7, 0, 2), true FROM numbers(100)`))

	balance := func(step string, want int64) {
		t.Helper()
		var bal big.Int
		must(conn.QueryRow(ctx, `SELECT balance FROM native_balances WHERE wallet = unhex(repeat('aa', 20))`).Scan(&bal))
		if bal.Int64() != want*gwei {
			t.Errorf("%s: balance = %s, want %d gwei", step, bal.String(), want)
		}
	}
	const uncorrected, corrected = -1000 * 100 * 20, -1000 * (50*20 + 50*15)
	recompute := RevertBackfillOptions{ChainID: 43114, From: 1, To: 101, Recompute: true, RecomputeChunk: 20, AllowUntraced: true, SQLDir: "../sql"}
	for from := uint32(1); from < 100; from += 20 {
		must(conn.Exec(ctx, insertSQL, clickhouse.Named("chain_id", uint32(43114)),
			clickhouse.Named("from_block", from), clickhouse.Named("to_block", from+19)))
	}
	must(recomputeNativeBalances(ctx, conn, recompute))
	balance("recompute before the corrections", uncorrected)

	calls, failAt := 0, 3
	fetch := func(blocks []uint32) (map[string]uint64, error) {
		if calls++; calls == failAt {
			return nil, errors.New("node down")
		}
		out := map[string]uint64{}
		for _, n := range blocks {
			if n == 7 {
				t.Error("legacy tx looked up")
			}
			var h [32]byte
			h[31] = byte(n)
			out["0x"+hex.EncodeToString(h[:])] = 20*gwei - uint64((n+1)%2)*5*gwei
		}
		return out, nil
	}
	opts := GasPriceBackfillOptions{ChainID: 43114, From: 1, To: 101, Chunk: 10, SQLDir: "../sql"}
	if err := collectGasPrices(ctx, conn, opts, fetch); err == nil {
		t.Fatal("want the fetch error")
	}
	if err := rebuildGasPriceMetrics(ctx, conn, opts); err == nil {
		t.Fatal("metrics must refuse an unfinished price range")
	}
	must(collectGasPrices(ctx, conn, opts, fetch))
	if calls != 3+8 { // 2 steps, 1 failure, then the remaining 8
		t.Errorf("fetched %d times, want 11: the run must resume", calls)
	}
	var n, lo, hi uint64
	must(conn.QueryRow(ctx, `SELECT count(), min(gas_price), max(stored_gas_price) FROM raw_tx_gas_prices FINAL`).Scan(&n, &lo, &hi))
	if n != 50 || lo != 15*gwei || hi != 20*gwei {
		t.Errorf("corrections: %d rows, %d, %d", n, lo, hi)
	}

	// The same range is already recomputed: the corrections must reach it anyway.
	must(recomputeNativeBalances(ctx, conn, recompute))
	balance("recompute after the corrections", corrected)

	// Also when the earlier run was stopped inside step 41-60, rows deleted.
	must(saveBackfillState(ctx, conn, revertStateKey("recompute-prices", recompute), 0, 0))
	must(saveBackfillState(ctx, conn, revertStateKey("recompute", recompute), 60, 41))
	must(conn.Exec(ctx, `DELETE FROM native_balance_changes WHERE from_block = 41`))
	must(recomputeNativeBalances(ctx, conn, recompute))
	balance("recompute over an interrupted one", corrected)

	// With the same corrections a finished range is left alone.
	must(conn.Exec(ctx, `DELETE FROM native_balance_changes WHERE from_block = 41`))
	must(recomputeNativeBalances(ctx, conn, recompute))
	balance("finished range", corrected*4/5)

	// 100 blocks cover 1 Dec and 2 Dec (48 each) and 2 hours of 3 Dec. Only the
	// first day is processed, so the rebuild must stop there.
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, m := range gasPriceMetrics {
		must(chwrapper.WriteWatermark(ctx, conn, 43114, "evm_metrics/"+m, "day", day, 0))
	}
	must(rebuildGasPriceMetrics(ctx, conn, opts))
	for m, want := range map[string]uint64{
		"fees_burned_total": 1000 * (24*20 + 24*15),
		"fees_burned_base":  1000 * (24*19 + 24*15), // capped at the price paid
		"fees_paid":         1000 * (24*20 + 24*15) * gwei,
		"avg_gas_price":     17_500_000_000,
		"max_gas_price":     20 * gwei,
	} {
		var periods, v uint64
		must(conn.QueryRow(ctx, `SELECT count(), any(value) FROM (SELECT * FROM metrics FINAL) WHERE metric_name = ? AND granularity = 'day'`, m).Scan(&periods, &v))
		if periods != 1 || v != want {
			t.Errorf("%s: %d periods, value %d, want 1 and %d", m, periods, v, want)
		}
	}
}
