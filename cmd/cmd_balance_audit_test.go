package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"

	"icicle/pkg/chwrapper"
	"icicle/pkg/evmrpc"
)

func TestBadSteps(t *testing.T) {
	// Errors after steps 0..8: they change at 3, 4 and 7.
	errs := []int64{0, 0, 0, 5, 2, 2, 2, 9, 9}
	at := func(i int) *big.Int { return big.NewInt(errs[i]) }
	got, err := badSteps(8, at(0), at(8), func(idx []int) ([]*big.Int, error) {
		var out []*big.Int
		for _, i := range idx {
			out = append(out, at(i))
		}
		return out, nil
	})
	seen := map[int]bool{}
	for _, s := range got {
		seen[s] = true
	}
	if err != nil || len(got) != 3 || !seen[3] || !seen[4] || !seen[7] {
		t.Fatalf("got %v, %v, want steps 3, 4 and 7", got, err)
	}
	if got, _ := badSteps(8, at(0), at(0), nil); got != nil {
		t.Fatalf("equal ends: got %v", got)
	}
}

func TestRangesWithBlocks(t *testing.T) {
	ranges := []blockRange{{1, 20}, {21, 40}, {25, 25}, {41, 60}, {61, 80}}
	got := rangesWithBlocks(ranges, []uint32{3, 7, 30, 61})
	if want := []blockRange{{1, 20}, {21, 40}, {61, 80}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// TestBalanceAuditAgainstClickHouse audits, fixes and audits again on a
// throwaway server, like TestRecomputeAgainstClickHouse, with a fake node.
func TestBalanceAuditAgainstClickHouse(t *testing.T) {
	addr := os.Getenv("ICICLE_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("ICICLE_TEST_CLICKHOUSE not set")
	}
	defer func(d int) { auditDigits = d }(auditDigits)
	auditDigits = 1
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
	const db = "icicle_balance_audit_test"
	must(admin.Exec(ctx, "DROP DATABASE IF EXISTS "+db))
	must(admin.Exec(ctx, "CREATE DATABASE "+db))
	defer func() { _ = admin.Exec(ctx, "DROP DATABASE "+db) }()
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Database: db}})
	must(err)
	defer conn.Close()
	must(chwrapper.CreateTables(conn))
	b, err := os.ReadFile("../sql/evm_incremental/native_balances.sql")
	must(err)
	must(chwrapper.ExecuteSql(conn, string(b[:strings.Index(string(b), "INSERT INTO native_balance_changes")])))
	insertSQL, err := recomputeInsertSQL(string(b))
	must(err)

	// In every block 1..100, bb.. sends 10 wei to the contract cc.., which sends
	// 3 on to dd... In blocks 33 and 71 cc.. sends 5 more to dd.., rolled back.
	// cc.. imports 1 nAVAX at block 45, kept in its own one-block row.
	bb, cc, dd, ee := strings.Repeat("bb", 20), strings.Repeat("cc", 20), strings.Repeat("dd", 20), strings.Repeat("ee", 20)
	wallets := []string{bb, cc, dd}
	insert := func(from, to string, value int, path, where string) {
		t.Helper()
		must(conn.Exec(ctx, fmt.Sprintf(`INSERT INTO raw_traces (chain_id, block_number, tx_hash, trace_address, from, to, value, tx_success, call_type)
			SELECT 43114, number + 1, unhex(leftPad(hex(number + 1), 64, '0')), %s, unhex('%s'), unhex('%s'), %d, true, 'CALL'
			FROM numbers(100) WHERE %s`, path, from, to, value, where)))
	}
	insert(bb, cc, 10, "[]", "1")
	insert(cc, dd, 3, "[0]", "1")
	insert(cc, dd, 5, "[1,0]", "number + 1 IN (33, 71)")
	// Rolled back too, but already marked, as the live indexer does.
	must(conn.Exec(ctx, `INSERT INTO raw_traces (chain_id, block_number, tx_hash, trace_address, from, to, value, tx_success, call_type, reverted)
		SELECT 43114, arrayJoin([28, 36, 66]) AS n, unhex(leftPad(hex(n), 64, '0')), [2,0], unhex(repeat('cc', 20)), unhex(repeat('dd', 20)), 50, true, 'CALL', true`))
	must(conn.Exec(ctx, `INSERT INTO raw_txs (chain_id, hash, block_number, from, gas_used, gas_price, success)
		SELECT 43114, unhex(leftPad(hex(number + 1), 64, '0')), number + 1, unhex(repeat('bb', 20)), 1, 1, true FROM numbers(100)`))
	for from := uint32(1); from < 100; from += 20 {
		must(conn.Exec(ctx, insertSQL, clickhouse.Named("chain_id", uint32(43114)),
			clickhouse.Named("from_block", from), clickhouse.Named("to_block", from+19)))
	}
	must(conn.Exec(ctx, `INSERT INTO raw_atomic_transfers (chain_id, block_number, address, amount, kind) VALUES (43114, 45, unhex(repeat('cc', 20)), 1, 'import')`))
	must(conn.Exec(ctx, `INSERT INTO native_balance_changes (chain_id, wallet, from_block, to_block, atomic_in) VALUES (43114, unhex(repeat('cc', 20)), 45, 45, 1000000000)`))
	var viaMV uint64
	must(conn.QueryRow(ctx, `SELECT count() FROM address_traces`).Scan(&viaMV))
	if viaMV == 0 {
		t.Fatal("address_traces is empty: the test needs its materialized view")
	}

	truth := func(address string, n int64) int64 {
		switch address[2:] {
		case cc:
			v := 7 * n
			if n >= 45 {
				v += 1_000_000_000
			}
			return v
		case dd:
			return 3 * n
		case ee:
			if n >= 5 {
				return 1_000_000_000
			}
			return 0
		}
		return -11 * n
	}
	var traced atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reqs []struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&reqs); err != nil {
			t.Error(err)
		}
		var out []string
		for _, q := range reqs {
			arg := q.Params[0]
			if q.Method == "eth_getBalance" {
				arg = q.Params[1]
			}
			n, _ := strconv.ParseInt(strings.TrimPrefix(fmt.Sprint(arg), "0x"), 16, 64)
			hash := fmt.Sprintf("0x%064x", n)
			var res string
			switch q.Method {
			case "eth_getBalance":
				res = fmt.Sprintf(`"0x%x"`, truth(q.Params[0].(string), n))
			case "eth_getBlockByNumber":
				res = fmt.Sprintf(`{"number":"0x%x","hash":"%s","timestamp":"0x1","transactions":[{"hash":"%s","blockNumber":"0x%x","transactionIndex":"0x0"}]}`, n, hash, hash, n)
			case "eth_getTransactionReceipt":
				res = fmt.Sprintf(`{"transactionHash":"%s","status":"0x1","gasUsed":"0x1"}`, hash)
			case "eth_getBlockReceipts":
				res = fmt.Sprintf(`[{"transactionHash":"%s","status":"0x1","gasUsed":"0x1"}]`, hash)
			case "debug_traceBlockByNumber":
				traced.Add(1)
				call := func(from, to string, value int, extra string) string {
					return fmt.Sprintf(`{"type":"CALL","from":"0x%s","to":"0x%s","value":"0x%x","gas":"0x1","gasUsed":"0x1","input":"0x"%s}`, from, to, value, extra)
				}
				calls := call(cc, dd, 3, "")
				if n == 33 || n == 71 {
					calls += "," + call(cc, cc, 0, `,"error":"execution reverted","calls":[`+call(cc, dd, 5, "")+`]`)
				}
				res = fmt.Sprintf(`[{"txHash":"%s","result":%s}]`, hash, call(bb, cc, 10, `,"calls":[`+calls+`]`))
			default:
				t.Errorf("unexpected %s", q.Method)
				res = "null"
			}
			out = append(out, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":%s}`, q.ID, res))
		}
		fmt.Fprintf(w, "[%s]", strings.Join(out, ","))
	}))
	defer srv.Close()

	opts := BalanceAuditOptions{ChainID: 43114, To: 101, RPC: srv.URL, Concurrency: 2, Workers: 2, DebugBatch: 1, SQLDir: "../sql"}
	fetcher := newRevertFetcher(ctx, opts.revertOptions())
	defer fetcher.Close()
	calls := 0
	fetch := func(q []evmrpc.BalanceQuery) ([]*big.Int, error) {
		if len(q) > 0 {
			calls++
		}
		return fetcher.FetchBalances(q)
	}
	listed := func() (n uint64, blocks []uint32) {
		t.Helper()
		must(conn.QueryRow(ctx, `SELECT count() FROM balance_audit FINAL`).Scan(&n))
		must(conn.QueryRow(ctx, `SELECT arraySort(groupUniqArray(block_number)) FROM revert_block_lists`).Scan(&blocks))
		return n, blocks
	}
	checkBalance := func(step string) {
		t.Helper()
		for _, w := range wallets {
			var v big.Int
			must(conn.QueryRow(ctx, fmt.Sprintf(`SELECT balance FROM native_balances WHERE wallet = unhex('%s')`, w)).Scan(&v))
			if want := truth("0x"+w, 100); v.Int64() != want {
				t.Errorf("%s: %s.. = %s, want %d", step, w[:2], v.String(), want)
			}
		}
	}

	if err := fixAuditedBalances(ctx, conn, opts, fetcher); err == nil {
		t.Fatal("--fix must refuse to run before the audit")
	}
	must(auditBalances(ctx, conn, opts, fetch))
	if n, blocks := listed(); n != 1 || !reflect.DeepEqual(blocks, []uint32{33, 71}) {
		t.Fatalf("audit found %d wallets, blocks %v, want 1 and [33 71]", n, blocks)
	}
	// A finished audit is not repeated.
	calls = 0
	must(auditBalances(ctx, conn, opts, fetch))
	if calls != 0 {
		t.Errorf("finished audit fetched %d times", calls)
	}

	// A --fix stopped after deleting the rows of 21-40 picks that range up again.
	must(saveBackfillState(ctx, conn, opts.key("rebuild"), 40, 21))
	must(conn.Exec(ctx, `DELETE FROM native_balance_changes WHERE from_block >= 21 AND to_block <= 40`))
	must(fixAuditedBalances(ctx, conn, opts, fetcher))
	if traced.Load() != 2 {
		t.Errorf("traced %d blocks, want 2", traced.Load())
	}
	checkBalance("after --fix")

	must(auditBalances(ctx, conn, opts, fetch))
	if n, blocks := listed(); n != 0 || len(blocks) != 0 {
		t.Errorf("second audit found %d wallets, blocks %v", n, blocks)
	}

	// ee.. imported 1 nAVAX at block 5. Its only transfer, in block 52, was
	// rolled back. That is recorded, but the row still counts it, as after a
	// trace whose rebuild never ran.
	must(fixAuditedBalances(ctx, conn, opts, fetcher)) // nothing to fix, clears the finished audit
	insert(ee, dd, 5, "[3,0]", "number + 1 = 52")
	must(conn.Exec(ctx, `INSERT INTO raw_trace_reverts (chain_id, block_number, tx_hash, trace_address)
		SELECT 43114, 52, unhex(leftPad(hex(52), 64, '0')), [3,0]`))
	must(conn.Exec(ctx, `INSERT INTO raw_atomic_transfers (chain_id, block_number, address, amount, kind) VALUES (43114, 5, unhex(repeat('ee', 20)), 1, 'import')`))
	must(conn.Exec(ctx, `INSERT INTO native_balance_changes (chain_id, wallet, from_block, to_block, atomic_in) VALUES (43114, unhex(repeat('ee', 20)), 5, 5, 1000000000)`))
	must(conn.Exec(ctx, `INSERT INTO native_balance_changes (chain_id, wallet, from_block, to_block, withdrawals) VALUES (43114, unhex(repeat('ee', 20)), 41, 60, 5)`))
	must(auditBalances(ctx, conn, opts, fetch))
	if n, blocks := listed(); n != 1 || !reflect.DeepEqual(blocks, []uint32{52}) {
		t.Errorf("stale row: found %d wallets, blocks %v, want 1 and [52]", n, blocks)
	}
	must(fixAuditedBalances(ctx, conn, opts, fetcher))
	wallets = append(wallets, ee)
	checkBalance("stale row after --fix")
	must(auditBalances(ctx, conn, opts, fetch))
	if n, blocks := listed(); n != 0 || len(blocks) != 0 {
		t.Errorf("audit after the stale row found %d wallets, blocks %v", n, blocks)
	}

	// --all-wallets is an audit of its own, not the finished one.
	all := opts
	all.AllWallets = true
	if err := fixAuditedBalances(ctx, conn, all, fetcher); err == nil {
		t.Error("--fix --all-wallets must not use the contracts audit")
	}
	must(conn.Exec(ctx, `INSERT INTO native_balance_changes (chain_id, wallet, from_block, to_block, gas_spent) VALUES (43114, unhex(repeat('bb', 20)), 101, 101, 1)`))
	must(conn.Exec(ctx, `INSERT INTO native_balance_changes (chain_id, wallet, from_block, to_block, gas_spent) SELECT 43114, unhex(repeat('bb', 20)), 1, 20, 21`))
	must(auditBalances(ctx, conn, all, fetch))
	var wallet string
	must(conn.QueryRow(ctx, `SELECT lower(hex(any(wallet))) FROM balance_audit FINAL WHERE audit = ?`, all.key("audit")).Scan(&wallet))
	if wallet != bb {
		t.Errorf("--all-wallets found %q, want the gas payer bb..", wallet)
	}
}
