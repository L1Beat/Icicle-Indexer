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
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"

	"icicle/pkg/chwrapper"
	"icicle/pkg/evmrpc"
)

func TestTouchedAddresses(t *testing.T) {
	word := func(hex string) string { return strings.Repeat("0", 64-len(hex)) + hex }
	a := func(b string) string { return strings.Repeat(b, 20) }
	block := &evmrpc.NormalizedBlock{
		Block: evmrpc.Block{Transactions: []evmrpc.Transaction{{Hash: "0x1", From: "0x" + a("aa")}, {Hash: "0x2", From: "0x" + a("99")}}},
		Traces: []evmrpc.TraceResultOptional{
			{Result: &evmrpc.CallTrace{Type: "CALL", From: "0x" + a("aa"), To: "0x" + a("ab"), Calls: []evmrpc.CallTrace{{
				Type: "CALL", From: "0x" + a("ab"), To: nativeAssetCall,
				Input: "0x" + a("CC") + word("1") + word("2") + "fdb5a03e" + word(a("dd")) + word("ffff") + word(""),
				// Named nowhere but in the fresh trace: a stored recipient, a new
				// contract and a self-destruct's beneficiary, one rolled back.
				Calls: []evmrpc.CallTrace{{Type: "CALL", From: "0x" + a("ab"), To: "0x" + a("cc"), Calls: []evmrpc.CallTrace{
					{Type: "CALL", From: "0x" + a("cc"), To: "0x" + a("21"), Value: "0x5"},
					{Type: "CREATE", From: "0x" + a("cc"), To: "0x" + a("22"), Value: "0x5"},
					{Type: "CREATE", From: "0x" + a("cc"), Error: "out of gas"},
					{Type: "CALL", From: "0x" + a("cc"), To: "0x" + a("23"), Error: "execution reverted", Calls: []evmrpc.CallTrace{
						{Type: "SELFDESTRUCT", From: "0x" + a("23"), To: "0x" + a("24"), Value: "0x5"}}},
				}}}}}}},
			// Burns: only the frame that holds value, and only if not rolled back.
			{Result: &evmrpc.CallTrace{Type: "CALL", From: "0x" + a("99"), To: "0x" + a("98"), Calls: []evmrpc.CallTrace{
				{Type: "SELFDESTRUCT", From: "0x" + a("97"), To: "0x" + a("97"), Value: "0x5"},
				{Type: "SELFDESTRUCT", From: "0x" + a("96"), To: "0x" + a("96"), Value: "0x0"},
				{Type: "SELFDESTRUCT", From: "0x" + a("95"), To: "0x" + a("94"), Value: "0x5"},
				{Type: "CALL", Error: "execution reverted", Calls: []evmrpc.CallTrace{{Type: "SELFDESTRUCT", From: "0x" + a("93"), To: "0x" + a("93"), Value: "0x5"}}},
			}}},
		},
		Receipts: []evmrpc.Receipt{{Logs: []evmrpc.Log{{Address: "0x" + a("ee"), Topics: []string{"0x" + a("12") + strings.Repeat("3", 24), "0x" + word(a("ef"))}, Data: "0x" + word("de0b6b3a7640000") + word(a("f1"))}}},
			{Logs: []evmrpc.Log{{Address: "0x" + a("92")}}}},
	}
	got, err := touchedAddresses(block)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{nativeAssetCall: true}
	for _, b := range []string{"aa", "ab", "cc", "dd", "ee", "ef", "f1", "97", "21", "22", "23", "24"} {
		want["0x"+a(b)] = true
	}
	if !reflect.DeepEqual(got.addresses, want) || !reflect.DeepEqual(got.burned, map[string]bool{"0x" + a("97"): true}) {
		t.Errorf("got %v", got)
	}
	if got.hidden {
		t.Error("the trace shows what the nativeAssetCall ran")
	}
	block.Traces[0].Result.Calls[0].Calls = nil
	if got, err := touchedAddresses(block); err != nil || !got.hidden || !got.addresses["0x"+a("dd")] {
		t.Errorf("without the inner calls: %v, %v", got, err)
	}
	block.Traces[0].Result = nil
	if _, err := touchedAddresses(block); err == nil {
		t.Error("a missing trace must be an error")
	}
}

// TestBalanceCorrectionsAgainstClickHouse checks that --fix repairs balances
// the raw data cannot explain, on a throwaway server like
// TestRecomputeAgainstClickHouse, and that later rebuilds keep the repair.
func TestBalanceCorrectionsAgainstClickHouse(t *testing.T) {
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
	const db = "icicle_balance_corrections_test"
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

	// Every block 1..60: the payer aa.. sends 10 to cc.., which passes 1 on to
	// dd... Blocks 12 and 47: aa.. calls nativeAssetCall instead, inside which
	// cc.. sends 7 to dd.. with no trace, and in block 12 also 2 to ff.., which
	// only a fresh trace names. In block 47 cc.. also sends dd.. 5 in a
	// frame that is rolled back, not recorded yet. Block 3: ee.. gets 4 from
	// aa.., and in block 25 it burns them by self-destructing to itself.
	aa, cc, dd, ee, ff := strings.Repeat("aa", 20), strings.Repeat("cc", 20), strings.Repeat("dd", 20), strings.Repeat("ee", 20), strings.Repeat("ff", 20)
	const native = "0100000000000000000000000000000000000002"
	isNative := func(n int64) bool { return n == 12 || n == 47 }
	type frame struct {
		typ, from, to string
		value         int
		reverted      bool
	}
	frames := func(n int64) []frame { // the first is the top call
		if isNative(n) {
			fs := []frame{{"CALL", aa, native, 0, false}}
			if n == 47 {
				fs = append(fs, frame{"CALL", cc, dd, 5, true})
			}
			return fs
		}
		fs := []frame{{"CALL", aa, cc, 10, false}, {"CALL", cc, dd, 1, false}}
		switch n {
		case 3:
			fs = append(fs, frame{"CALL", aa, ee, 4, false})
		case 25:
			fs = append(fs, frame{"SELFDESTRUCT", ee, ee, 4, false})
		}
		return fs
	}
	truth := func(address string, last int64) int64 {
		var v int64
		for n := int64(1); n <= last; n++ {
			for _, f := range frames(n) {
				if f.reverted {
					continue
				}
				if f.from == address {
					v -= int64(f.value)
				}
				if f.to == address && f.typ != "SELFDESTRUCT" {
					v += int64(f.value)
				}
			}
			if isNative(n) && address == cc {
				v -= 7
			}
			if isNative(n) && address == dd {
				v += 7
			}
			if n == 12 && address == cc {
				v -= 2
			}
			if n == 12 && address == ff {
				v += 2
			}
			if address == aa {
				v-- // gas
			}
		}
		if address == aa {
			v += 10_000 // from genesis, which Icicle does not see
		}
		return v
	}
	for n := int64(1); n <= 60; n++ {
		for i, f := range frames(n) {
			path := "[]"
			if i > 0 {
				path = fmt.Sprintf("[%d]", i-1)
				if f.reverted {
					path = fmt.Sprintf("[%d,0]", i-1)
				}
			}
			must(conn.Exec(ctx, fmt.Sprintf(`INSERT INTO raw_traces (chain_id, block_number, tx_hash, trace_address, from, to, value, tx_success, call_type)
				SELECT 43114, %d, unhex(leftPad(hex(%d), 64, '0')), %s, unhex('%s'), unhex('%s'), %d, true, '%s'`, n, n, path, f.from, f.to, f.value, f.typ)))
		}
		must(conn.Exec(ctx, fmt.Sprintf(`INSERT INTO raw_txs (chain_id, hash, block_number, from, to, gas_used, gas_price, success)
			SELECT 43114, unhex(leftPad(hex(%d), 64, '0')), %d, unhex('%s'), unhex('%s'), 1, 1, true`, n, n, aa, frames(n)[0].to)))
	}
	rebuildAll := func() {
		t.Helper()
		for from := uint32(1); from < 60; from += 20 {
			must(rebuildBalanceRange(ctx, conn, insertSQL, 43114, from, from+19))
		}
	}
	rebuildAll()

	word := func(hex string) string { return strings.Repeat("0", 64-len(hex)) + hex }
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
			hash, res := fmt.Sprintf("0x%064x", n), "null"
			receipt := func() string {
				logs := ""
				if isNative(n) {
					logs = fmt.Sprintf(`{"address":"0x%s","topics":["0x%s","0x%s"],"data":"0x"}`, cc, strings.Repeat("1", 64), word(dd))
				}
				return fmt.Sprintf(`{"transactionHash":"%s","status":"0x1","gasUsed":"0x1","logs":[%s]}`, hash, logs)
			}
			switch q.Method {
			case "eth_getBalance":
				res = fmt.Sprintf(`"0x%x"`, truth(q.Params[0].(string)[2:], n))
			case "eth_getBlockByNumber":
				res = fmt.Sprintf(`{"number":"0x%x","hash":"%s","timestamp":"0x1","transactions":[{"hash":"%s","from":"0x%s","blockNumber":"0x%x","transactionIndex":"0x0"}]}`, n, hash, hash, aa, n)
			case "eth_getTransactionReceipt":
				res = receipt()
			case "eth_getBlockReceipts":
				res = "[" + receipt() + "]"
			case "debug_traceBlockByNumber":
				call := func(f frame, extra string) string {
					return fmt.Sprintf(`{"type":"%s","from":"0x%s","to":"0x%s","value":"0x%x","gas":"0x1","gasUsed":"0x1","input":"0x%s"%s}`, f.typ, f.from, f.to, f.value, cc, extra)
				}
				var calls []string
				for _, f := range frames(n)[1:] {
					c := call(f, "")
					if f.reverted {
						c = call(frame{"CALL", cc, cc, 0, false}, `,"error":"execution reverted","calls":[`+c+`]`)
					}
					calls = append(calls, c)
				}
				if n == 12 {
					calls = append(calls, call(frame{"CALL", aa, cc, 0, false}, `,"calls":[`+call(frame{"CALL", cc, ff, 2, false}, "")+`]`))
				}
				res = fmt.Sprintf(`[{"txHash":"%s","result":%s}]`, hash, call(frames(n)[0], `,"calls":[`+strings.Join(calls, ",")+`]`))
			default:
				t.Errorf("unexpected %s", q.Method)
			}
			out = append(out, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":%s}`, q.ID, res))
		}
		fmt.Fprintf(w, "[%s]", strings.Join(out, ","))
	}))
	defer srv.Close()

	opts := BalanceAuditOptions{ChainID: 43114, To: 61, RPC: srv.URL, Concurrency: 2, Workers: 2, DebugBatch: 1, SQLDir: "../sql"}
	fetcher := newRevertFetcher(ctx, opts.revertOptions())
	defer fetcher.Close()
	wrong := func() (n uint64) {
		t.Helper()
		must(conn.QueryRow(ctx, `SELECT count() FROM balance_audit FINAL`).Scan(&n))
		return n
	}
	corrections := func() (out string) {
		t.Helper()
		must(conn.QueryRow(ctx, `SELECT arrayStringConcat(arraySort(groupArray(concat(toString(block_number), ':', lower(hex(substring(address, 1, 1))), ':', toString(amount)))), ' ')
			FROM raw_balance_corrections FINAL`).Scan(&out))
		return out
	}
	check := func(step string) {
		t.Helper()
		for _, w := range []string{cc, dd, ee, ff} {
			var v big.Int
			must(conn.QueryRow(ctx, fmt.Sprintf(`SELECT balance FROM native_balances WHERE wallet = unhex('%s')`, w)).Scan(&v))
			if want := truth(w, 60); v.Int64() != want {
				t.Errorf("%s: %s.. = %s, want %d", step, w[:2], v.String(), want)
			}
		}
	}

	must(auditBalances(ctx, conn, opts, fetcher.FetchBalances))
	if n := wrong(); n != 2 { // cc.. and ee.., dd.. sends nothing
		t.Fatalf("audit found %d wrong wallets, want 2", n)
	}
	const want = "12:cc:-9 12:dd:7 12:ff:2 25:ee:-4 47:cc:-7 47:dd:7"
	for _, step := range []string{"--fix", "--fix again"} {
		must(fixAuditedBalances(ctx, conn, opts, fetcher))
		if got := corrections(); got != want {
			t.Errorf("%s: corrections %q, want %q", step, got, want)
		}
		check(step)
		must(auditBalances(ctx, conn, opts, fetcher.FetchBalances))
		if n := wrong(); n != 0 {
			t.Errorf("%s: %d wallets still wrong", step, n)
		}
	}
	rebuildAll()
	check("after a full rebuild")

	// The audit counts corrections when it narrows a new difference down.
	must(fixAuditedBalances(ctx, conn, opts, fetcher))
	must(conn.Exec(ctx, `INSERT INTO raw_balance_corrections (chain_id, block_number, address, amount) SELECT 43114, 47, unhex(?), -9`, cc))
	rebuildAll()
	must(auditBalances(ctx, conn, opts, fetcher.FetchBalances))
	var blocks []uint32
	must(conn.QueryRow(ctx, `SELECT arraySort(groupUniqArray(block_number)) FROM revert_block_lists`).Scan(&blocks))
	if n := wrong(); n != 1 || !reflect.DeepEqual(blocks, []uint32{47}) {
		t.Errorf("bad correction: %d wrong wallets, blocks %v, want 1 and [47]", n, blocks)
	}
	must(fixAuditedBalances(ctx, conn, opts, fetcher))
	check("bad correction after --fix")
}
