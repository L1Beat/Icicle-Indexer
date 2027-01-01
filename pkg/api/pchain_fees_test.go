package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/stretchr/testify/require"

	"icicle/pkg/chwrapper"
)

func TestHandlePChainFeeBurn_BadInput(t *testing.T) {
	server := NewTestServer(&MockConn{})
	for _, q := range []string{"granularity=year", "from=nonsense", "to=nonsense"} {
		w := MakeRequest(t, server, "GET", "/api/v1/metrics/pchain/fees/burned?"+q)
		AssertErrorResponse(t, w, http.StatusBadRequest, ErrInvalidParameter)
	}
}

// TestPChainFeesAgainstClickHouse computes the fees of real mainnet transactions
// (testdata/pchain_fee_txs.json) with the view and with the backfill script. The
// expected fee and time of each come from Avalanche's Data API: amountBurned
// less amountL1ValidatorBalanceBurned, and blockTimestamp. Set
// ICICLE_TEST_CLICKHOUSE to the address of a throwaway server.
func TestPChainFeesAgainstClickHouse(t *testing.T) {
	addr := os.Getenv("ICICLE_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("ICICLE_TEST_CLICKHOUSE not set")
	}
	ctx := context.Background()
	admin, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}})
	require.NoError(t, err)
	defer admin.Close()
	const db = "icicle_pchain_fees_test"
	require.NoError(t, admin.Exec(ctx, "DROP DATABASE IF EXISTS "+db))
	require.NoError(t, admin.Exec(ctx, "CREATE DATABASE "+db))
	defer func() { _ = admin.Exec(ctx, "DROP DATABASE "+db) }()
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Database: db}})
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, chwrapper.CreateTables(conn))

	raw, err := os.ReadFile("testdata/pchain_fee_txs.json")
	require.NoError(t, err)
	var txs []struct {
		TxID        string          `json:"tx_id"`
		TxType      string          `json:"tx_type"`
		BlockNumber uint64          `json:"block_number"`
		BlockTime   time.Time       `json:"block_time"`
		TxData      json.RawMessage `json:"tx_data"`
		WantFee     uint64          `json:"want_fee"`
		WantTime    int64           `json:"want_time"`
	}
	require.NoError(t, json.Unmarshal(raw, &txs))
	type row struct {
		Fee  uint64
		Time int64
	}
	stored, want := map[string]row{}, map[string]row{}
	var total uint64
	insert := func() {
		batch, err := conn.PrepareBatch(ctx, `INSERT INTO p_chain_txs (tx_id, tx_type, block_number, block_time, p_chain_id, tx_data)`)
		require.NoError(t, err)
		for _, tx := range txs {
			require.NoError(t, batch.Append(tx.TxID, tx.TxType, tx.BlockNumber, tx.BlockTime, uint32(0), string(tx.TxData)))
		}
		require.NoError(t, batch.Send())
	}
	insert()
	for _, tx := range txs {
		if tx.WantFee > 0 {
			stored[tx.TxID] = row{tx.WantFee, tx.BlockTime.Unix()}
			want[tx.TxID] = row{tx.WantFee, tx.WantTime}
			total += tx.WantFee
		}
	}
	fees := func(conn driver.Conn) map[string]row {
		rows, err := conn.Query(ctx, `SELECT tx_id, fee, toInt64(toUnixTimestamp(block_time)) FROM p_chain_tx_fees FINAL`)
		require.NoError(t, err)
		defer rows.Close()
		out := map[string]row{}
		for rows.Next() {
			var id string
			var r row
			require.NoError(t, rows.Scan(&id, &r.Fee, &r.Time))
			out[id] = r
		}
		require.NoError(t, rows.Err())
		return out
	}
	require.Equal(t, stored, fees(conn), "view")

	script, err := os.ReadFile("../../scripts/backfill_pchain_tx_fees.sql")
	require.NoError(t, err)
	sql := regexp.MustCompile(`(?m)^--.*$|;\s*$`).ReplaceAllString(string(script), "")
	for range 2 { // running it again changes nothing
		require.NoError(t, conn.Exec(ctx, sql))
		require.Equal(t, want, fees(conn), "backfill")
	}
	insert()
	require.Equal(t, want, fees(conn), "a resynced block must not bring the estimated time back")
	// The script alone, as for history from before the view existed.
	require.NoError(t, conn.Exec(ctx, "TRUNCATE TABLE p_chain_tx_fees"))
	require.NoError(t, conn.Exec(ctx, sql))
	require.Equal(t, want, fees(conn), "backfill into an empty table")

	// One validator active for 11 seconds: 5632 nAVAX. The other 68 are too little
	// for a second and burned too.
	require.NoError(t, conn.Exec(ctx, `INSERT INTO l1_validator_history (validation_id, subnet_id, node_id, created_time, initial_balance) VALUES ('v', 'a', 'n', '2026-12-28 23:59:50', 5700)`))
	// The EVM indexer creates this one.
	require.NoError(t, conn.Exec(ctx, `CREATE TABLE metrics (chain_id UInt32, metric_name LowCardinality(String), granularity LowCardinality(String),
		period DateTime64(3, 'UTC'), value UInt64, computed_at DateTime64(3, 'UTC') DEFAULT now64(3))
		ENGINE = ReplacingMergeTree(computed_at) ORDER BY (chain_id, metric_name, granularity, period)`))
	require.NoError(t, conn.Exec(ctx, `INSERT INTO metrics (chain_id, metric_name, granularity, period, value) VALUES (43114, 'fees_burned_total', 'day', '2026-12-28 00:00:00', 9000000)`))
	for range 2 { // a block stored twice counts once
		require.NoError(t, conn.Exec(ctx, `INSERT INTO c_chain_atomic_fees (chain_id, block_number, tx_index, kind, fee) VALUES (43114, 7, 0, 'import', 300), (43114, 7, 1, 'export', 40)`))
	}
	server := NewTestServer(&MockConn{})
	server.conn = conn
	get := func(path string, data any) {
		w := MakeRequest(t, server, "GET", path)
		AssertJSONResponse(t, w, http.StatusOK)
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &struct{ Data any }{data}))
	}
	var net NetworkBurnedTotal
	get("/api/v1/metrics/burned/total", &net)
	require.Equal(t, fmt.Sprint(total+5700), *net.ByChain.PChain)
	require.Equal(t, "9000340", *net.ByChain.CChain)
	require.Nil(t, net.ByChain.XChain)
	require.Equal(t, BurnedBySource{CChainTxFees: "9000000", CChainImportExportFees: "340", PChainTxFees: fmt.Sprint(total), L1ValidatorFees: "5700"}, net.BySource)
	require.Equal(t, fmt.Sprint(total+5700+9000340), net.TotalBurned)

	// The same transaction from two vertices counts once.
	require.NoError(t, conn.Exec(ctx, `INSERT INTO x_chain_tx_fees (block_number, tx_id, block_time, fee) VALUES (9, 'x', '2026-01-01 00:00:00', 1000), (0, 'old', '2023-01-01 00:00:00', 70)`))
	require.NoError(t, conn.Exec(ctx, `INSERT INTO x_chain_tx_fees (block_number, tx_id, block_time, fee) VALUES (0, 'old', '2023-01-01 00:00:00', 70)`))
	net = NetworkBurnedTotal{}
	get("/api/v1/metrics/burned/total", &net)
	require.Nil(t, net.ByChain.XChain, "the history is incomplete")
	require.Equal(t, fmt.Sprint(total+5700+9000340), net.TotalBurned)
	require.NoError(t, conn.Exec(ctx, `INSERT INTO x_chain_tx_fees (tx_id, block_time, fee) VALUES ('first', '2020-09-22 02:09:05', 5)`))
	net = NetworkBurnedTotal{}
	get("/api/v1/metrics/burned/total", &net)
	require.Equal(t, "1075", *net.ByChain.XChain)
	require.Equal(t, "1075", *net.BySource.XChainTxFees)
	require.Equal(t, fmt.Sprint(total+5700+9000340+1075), net.TotalBurned)

	for _, g := range []string{"hour", "day", "week", "month"} {
		var burn PChainFeeBurnResponse
		get("/api/v1/metrics/pchain/fees/burned?limit=1000&granularity="+g, &burn)
		require.Equal(t, fmt.Sprint(total), burn.TotalBurned)
		var count uint64
		for i, p := range burn.Series {
			count += p.TxCount
			require.True(t, i == 0 || burn.Series[i-1].Period.Before(p.Period), g)
		}
		require.Len(t, want, int(count), g)
	}
	var burn PChainFeeBurnResponse
	get("/api/v1/metrics/pchain/fees/burned?from=2020-09-22&to=2020-09-22", &burn)
	require.Equal(t, []PChainFeeBurnPoint{{Period: time.Date(2020, 9, 22, 0, 0, 0, 0, time.UTC), TotalBurned: "1000000", TxCount: 1}}, burn.Series)
}
