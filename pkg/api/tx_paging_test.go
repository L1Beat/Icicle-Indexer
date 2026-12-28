package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/require"

	"icicle/pkg/chwrapper"
)

// TestTxPagingAgainstClickHouse walks the transaction, address and internal
// transaction lists page by page, and requires exactly the rows of the whole
// table in order. Set ICICLE_TEST_CLICKHOUSE to the address of a throwaway server.
func TestTxPagingAgainstClickHouse(t *testing.T) {
	addr := os.Getenv("ICICLE_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("ICICLE_TEST_CLICKHOUSE not set")
	}
	ctx := context.Background()
	admin, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}})
	require.NoError(t, err)
	defer admin.Close()
	const db = "icicle_tx_paging_test"
	require.NoError(t, admin.Exec(ctx, "DROP DATABASE IF EXISTS "+db))
	require.NoError(t, admin.Exec(ctx, "CREATE DATABASE "+db))
	defer func() { _ = admin.Exec(ctx, "DROP DATABASE "+db) }()
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Database: db}})
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, chwrapper.CreateTables(conn))

	// Blocks of 0 to 6 transactions, in several parts, plus another chain whose
	// rows must never show up. The materialized views fill the address tables.
	const txs = `SELECT %d AS chain_id, b AS block_number, arrayJoin(range(b %% 7)) AS transaction_index,
			unhex(leftPad(hex(b * 10 + transaction_index), 64, '0')) AS hash, toDateTime64(1767225600 + b, 3, 'UTC') AS block_time,
			unhex(repeat('aa', 20)) AS from, unhex(repeat('bb', 20)) AS to
		FROM (SELECT toUInt32(number) AS b FROM numbers(%d, 40))`
	for _, chain := range []int{43114, 99999} {
		for from := 0; from < 120; from += 40 {
			rows := fmt.Sprintf(txs, chain, from)
			require.NoError(t, conn.Exec(ctx, `INSERT INTO raw_txs (chain_id, block_number, transaction_index, hash, block_time, from, to, success) SELECT *, true FROM (`+rows+`)`))
			require.NoError(t, conn.Exec(ctx, `INSERT INTO raw_traces (chain_id, block_number, transaction_index, tx_hash, block_time, from, to, trace_address, value, call_type)
				SELECT *, arrayJoin([[], [0], [0, 1], [1]]), 1, 'CALL' FROM (`+rows+`)`))
		}
	}
	var server *Server

	want := func(sql string) []string {
		rows, err := conn.Query(ctx, sql)
		require.NoError(t, err)
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			require.NoError(t, rows.Scan(&s))
			out = append(out, s)
		}
		require.NoError(t, rows.Err())
		require.NotEmpty(t, out)
		return out
	}
	type item struct {
		Hash       string `json:"hash"`
		TxHash     string `json:"tx_hash"`
		TraceIndex string `json:"trace_index"`
	}
	get := func(path string) ([]string, string) {
		w := MakeRequest(t, server, "GET", path)
		AssertJSONResponse(t, w, http.StatusOK)
		var resp struct {
			Data []item
			Meta Meta
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		var out []string
		for _, i := range resp.Data {
			out = append(out, i.Hash+i.TxHash+"/"+i.TraceIndex)
		}
		return out, resp.Meta.NextCursor
	}

	base := "/api/v1/data/evm/43114"
	address := base + "/address/0x" + strings.Repeat("aa", 20)
	txOrder := `SELECT concat('0x', lower(hex(hash)), '/') FROM raw_txs WHERE chain_id = 43114 ORDER BY block_number DESC, transaction_index DESC`
	traceOrder := `SELECT concat('0x', lower(hex(tx_hash)), '/', arrayStringConcat(trace_address, ',')) FROM raw_traces
		WHERE chain_id = 43114 ORDER BY block_number DESC, transaction_index DESC, trace_address DESC`
	for path, sql := range map[string]string{
		base + "/txs":             txOrder,
		address + "/txs":          txOrder,
		address + "/internal-txs": traceOrder,
	} {
		server = NewTestServer(&MockConn{}) // a new one per path, for its request limit
		server.conn = conn
		all := want(sql)
		for _, limit := range []int{23, 100} {
			var got []string
			cursor := ""
			for page := 0; page == 0 || cursor != ""; page++ {
				require.Less(t, page, 200, path)
				var rows []string
				rows, cursor = get(fmt.Sprintf("%s?limit=%d&cursor=%s", path, limit, cursor))
				got = append(got, rows...)
			}
			require.Equal(t, all, got, "%s limit %d", path, limit)
		}
		for _, offset := range []int{1, 50, len(all) - 5} {
			got, _ := get(fmt.Sprintf("%s?limit=10&offset=%d", path, offset))
			require.Equal(t, all[offset:min(offset+10, len(all))], got, "%s offset %d", path, offset)
		}
		empty, _ := get(path + "?limit=10&offset=5000")
		require.Empty(t, empty, path)
	}
}
