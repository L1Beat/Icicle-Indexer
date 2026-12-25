package cmd

import (
	"context"
	"fmt"
	"math/big"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"icicle/pkg/chwrapper"
)

func TestPickStepEnd(t *testing.T) {
	for _, c := range []struct {
		name        string
		ranges      []blockRange
		next, limit uint32
		end         uint32
		ok, err     bool
	}{
		{"empty window", nil, 1, 100, 0, false, false},
		{"last range that fits", []blockRange{{1, 10}, {11, 20}, {21, 30}}, 1, 25, 20, true, false},
		// The production bug: a one-block atomic row at the window's edge,
		// inside a range that reaches past it.
		{"one-block row inside a crossing range", []blockRange{{1, 20}, {21, 21}, {21, 40}}, 1, 21, 20, true, false},
		{"one-block row inside a fitting range", []blockRange{{1, 10}, {5, 5}, {11, 20}}, 1, 20, 20, true, false},
		{"one span wider than the window", []blockRange{{1, 40}, {5, 5}}, 1, 21, 0, false, false},
		{"chained overlaps", []blockRange{{1, 5}, {6, 12}, {10, 18}, {15, 30}}, 1, 20, 5, true, false},
		{"gap before the first range", []blockRange{{8, 10}, {15, 30}}, 1, 20, 10, true, false},
		{"range crosses the start", []blockRange{{1, 30}, {21, 25}}, 21, 40, 0, false, true},
	} {
		end, ok, err := pickStepEnd(c.ranges, c.next, c.limit)
		if end != c.end || ok != c.ok || (err != nil) != c.err {
			t.Errorf("%s: got (%d, %v, %v), want (%d, %v, err=%v)", c.name, end, ok, err, c.end, c.ok, c.err)
		}
	}
}

func TestOverlapClusters(t *testing.T) {
	got := overlapClusters([]blockRange{{1, 10}, {11, 21}, {21, 30}, {22, 41}, {42, 50}, {60, 70}, {61, 65}})
	if want := []blockRange{{11, 41}, {60, 70}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := overlapClusters([]blockRange{{1, 10}, {11, 20}}); got != nil {
		t.Fatalf("adjacent ranges are not overlaps: %v", got)
	}
}

// TestRecomputeAgainstClickHouse runs the recompute and the repair on a real
// server. It drops and creates tables, so it needs a throwaway one:
//
//	ICICLE_TEST_CLICKHOUSE=127.0.0.1:19000 go test ./cmd -run AgainstClickHouse
func TestRecomputeAgainstClickHouse(t *testing.T) {
	addr := os.Getenv("ICICLE_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("ICICLE_TEST_CLICKHOUSE not set")
	}
	ctx := context.Background()
	admin, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}})
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	const db = "icicle_recompute_test"
	exec := func(conn driver.Conn, q string, args ...any) {
		t.Helper()
		if err := conn.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(admin, "DROP DATABASE IF EXISTS "+db)
	exec(admin, "CREATE DATABASE "+db)
	defer func() { _ = admin.Exec(ctx, "DROP DATABASE "+db) }()
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Database: db}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := chwrapper.CreateTables(conn); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("../sql/evm_incremental/native_balances.sql")
	if err != nil {
		t.Fatal(err)
	}
	ddl := string(b[:strings.Index(string(b), "INSERT INTO native_balance_changes")])
	if err := chwrapper.ExecuteSql(conn, ddl); err != nil {
		t.Fatal(err)
	}
	insertSQL, err := recomputeInsertSQL(string(b))
	if err != nil {
		t.Fatal(err)
	}

	// Every block 1..200 moves 1 wei from bb.. to aa.., and cc.. imports
	// 5 nAVAX at block 21.
	a, c := strings.Repeat("aa", 20), strings.Repeat("cc", 20)
	exec(conn, `INSERT INTO raw_traces (chain_id, block_number, tx_hash, from, to, value, tx_success, call_type)
		SELECT 43114, number + 1, unhex(leftPad(hex(number + 1), 64, '0')), unhex(repeat('bb', 20)), unhex(repeat('aa', 20)), 1, true, 'CALL'
		FROM numbers(200)`)
	exec(conn, `INSERT INTO raw_atomic_transfers (chain_id, block_number, address, amount, kind)
		VALUES (43114, 21, unhex(repeat('cc', 20)), 5, 'import')`)

	build := func(from, to uint32) {
		t.Helper()
		if err := conn.Exec(ctx, insertSQL, clickhouse.Named("chain_id", uint32(43114)),
			clickhouse.Named("from_block", from), clickhouse.Named("to_block", to)); err != nil {
			t.Fatal(err)
		}
	}
	oldLayout := func() {
		t.Helper()
		exec(conn, "TRUNCATE TABLE native_balance_changes")
		for from := uint32(1); from < 200; from += 20 {
			build(from, from+19)
		}
		// As atomic-backfill --apply leaves it: cc.. in its own one-block row.
		exec(conn, `DELETE FROM native_balance_changes WHERE wallet = unhex(repeat('cc', 20))`)
		exec(conn, `INSERT INTO native_balance_changes (chain_id, wallet, from_block, to_block, atomic_in)
			VALUES (43114, unhex(repeat('cc', 20)), 21, 21, 5000000000)`)
	}
	balance := func(wallet string) int64 {
		t.Helper()
		var v big.Int
		if err := conn.QueryRow(ctx, fmt.Sprintf(`SELECT balance FROM native_balances WHERE wallet = unhex('%s')`, wallet)).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v.Int64()
	}
	check := func(step string) {
		t.Helper()
		if got := balance(a); got != 200 {
			t.Errorf("%s: aa.. = %d, want 200", step, got)
		}
		if got := balance(c); got != 5000000000 {
			t.Errorf("%s: cc.. = %d, want 5000000000", step, got)
		}
	}

	for _, from := range []uint32{0, 1} {
		oldLayout()
		check("old layout")
		opts := RevertBackfillOptions{ChainID: 43114, From: from, To: 201, Recompute: true, RecomputeChunk: 20,
			AllowUntraced: true, SQLDir: "../sql"}
		if err := recomputeNativeBalances(ctx, conn, opts); err != nil {
			t.Fatal(err)
		}
		check(fmt.Sprintf("recompute from %d", from))
		ranges, err := loadBlockRanges(ctx, conn, 43114, 0, 300, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(ranges) != 10 || overlapClusters(ranges) != nil {
			t.Errorf("recompute from %d left ranges %v", from, ranges)
		}
	}

	// The rows the old step selection left: 21-40 survives between 1-21 and 22-40.
	repair := RevertBackfillOptions{ChainID: 43114, From: 0, To: 201, RepairOverlaps: true, AllowUntraced: true, SQLDir: "../sql"}
	oldLayout()
	exec(conn, `DELETE FROM native_balance_changes WHERE to_block <= 21`)
	build(1, 21)
	build(22, 40)
	if got := balance(a); got != 220 {
		t.Fatalf("damaged layout: aa.. = %d, want 220", got)
	}
	if err := recomputeNativeBalances(ctx, conn, repair); err != nil {
		t.Fatal(err)
	}
	check("repair")

	// A one-block step inside a surviving row is damage too, unlike the
	// atomic-only row at the same block.
	oldLayout()
	build(21, 21)
	if got := balance(a); got != 201 {
		t.Fatalf("one-block step: aa.. = %d, want 201", got)
	}
	if err := recomputeNativeBalances(ctx, conn, repair); err != nil {
		t.Fatal(err)
	}
	check("repair of a one-block step")

	// So is an atomic-only row whose wallet the surviving row already covers.
	oldLayout()
	exec(conn, `DELETE FROM native_balance_changes WHERE from_block = 21`)
	build(21, 40)
	exec(conn, `INSERT INTO native_balance_changes (chain_id, wallet, from_block, to_block, atomic_in)
		VALUES (43114, unhex(repeat('cc', 20)), 21, 21, 5000000000)`)
	if got := balance(c); got != 10000000000 {
		t.Fatalf("atomic-only duplicate: cc.. = %d, want 10000000000", got)
	}
	if err := recomputeNativeBalances(ctx, conn, repair); err != nil {
		t.Fatal(err)
	}
	check("repair of an atomic-only duplicate")

	// The atomic-only row on its own is left alone.
	oldLayout()
	if err := recomputeNativeBalances(ctx, conn, repair); err != nil {
		t.Fatal(err)
	}
	check("repair of an undamaged layout")
	if r, err := loadBlockRanges(ctx, conn, 43114, 21, 21, false); err != nil || len(r) != 2 {
		t.Errorf("repair touched an undamaged layout: %v, %v", r, err)
	}

	// A step the old version interrupted at 1-21, whose end cuts row 21-40.
	oldLayout()
	exec(conn, `DELETE FROM native_balance_changes WHERE to_block <= 21`)
	resumed := RevertBackfillOptions{ChainID: 43114, From: 0, To: 201, Recompute: true, RecomputeChunk: 20,
		AllowUntraced: true, SQLDir: "../sql"}
	if err := saveBackfillState(ctx, conn, revertStateKey("recompute", resumed), 21, 1); err != nil {
		t.Fatal(err)
	}
	if err := recomputeNativeBalances(ctx, conn, resumed); err != nil {
		t.Fatal(err)
	}
	check("resumed old step")

	// An old run that finished step 1-21 and stopped: row 21-40 crosses the
	// start of the next step.
	oldLayout()
	exec(conn, `DELETE FROM native_balance_changes WHERE to_block <= 21`)
	build(1, 21)
	if err := saveBackfillState(ctx, conn, revertStateKey("recompute", resumed), 0, 22); err != nil {
		t.Fatal(err)
	}
	if err := recomputeNativeBalances(ctx, conn, resumed); err != nil {
		t.Fatal(err)
	}
	check("continued old run")

	// A step that ends at block 0, stopped between its delete and its insert.
	oldLayout()
	exec(conn, `INSERT INTO raw_traces (chain_id, block_number, tx_hash, from, to, value, tx_success, call_type)
		VALUES (43114, 0, unhex(repeat('ff', 32)), unhex(repeat('bb', 20)), unhex(repeat('dd', 20)), 7, true, 'CALL')`)
	if err := saveBackfillState(ctx, conn, revertStateKey("recompute", resumed), 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := recomputeNativeBalances(ctx, conn, resumed); err != nil {
		t.Fatal(err)
	}
	check("resumed block 0 step")
	if got := balance(strings.Repeat("dd", 20)); got != 7 {
		t.Errorf("resumed block 0 step: dd.. = %d, want 7", got)
	}

	// A repair stopped between its delete and its insert finishes on re-run.
	key := revertStateKey("repair", repair)
	if err := saveBackfillState(ctx, conn, key, 40, 1); err != nil {
		t.Fatal(err)
	}
	exec(conn, `DELETE FROM native_balance_changes WHERE to_block <= 40`)
	if err := recomputeNativeBalances(ctx, conn, repair); err != nil {
		t.Fatal(err)
	}
	check("resumed repair")
}
