package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/require"

	"icicle/pkg/chwrapper"
)

// TestPChainTxJSONAgainstClickHouse reads transactions whose tx_data has more
// paths than ClickHouse keeps as separate columns. The rest go to the column's
// shared data, which the driver cannot decode in the default format: the query
// failed with "unexpected packet". Set ICICLE_TEST_CLICKHOUSE to the address of
// a throwaway server.
func TestPChainTxJSONAgainstClickHouse(t *testing.T) {
	addr := os.Getenv("ICICLE_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("ICICLE_TEST_CLICKHOUSE not set")
	}
	ctx := context.Background()
	admin, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}})
	require.NoError(t, err)
	defer admin.Close()
	const db = "icicle_pchain_json_test"
	require.NoError(t, admin.Exec(ctx, "DROP DATABASE IF EXISTS "+db))
	require.NoError(t, admin.Exec(ctx, "CREATE DATABASE "+db))
	defer func() { _ = admin.Exec(ctx, "DROP DATABASE "+db) }()
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Database: db}})
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, chwrapper.CreateTables(conn))

	raw, err := os.ReadFile("testdata/pchain_fee_txs.json")
	require.NoError(t, err)
	var txs []PChainTx
	require.NoError(t, json.Unmarshal(raw, &txs))
	insert := func(txs ...PChainTx) {
		batch, err := conn.PrepareBatch(ctx, `INSERT INTO p_chain_txs (tx_id, tx_type, block_number, block_time, p_chain_id, tx_data)`)
		require.NoError(t, err)
		for _, tx := range txs {
			data, err := json.Marshal(tx.TxData)
			require.NoError(t, err)
			require.NoError(t, batch.Append(tx.TxID, tx.TxType, tx.BlockNumber, tx.BlockTime, uint32(0), string(data)))
		}
		require.NoError(t, batch.Send())
	}
	insert(txs...)

	// Without shared data both formats must give the same response, nulls included.
	read := func(ctx context.Context) string {
		rows, err := conn.Query(ctx, "SELECT tx_data FROM p_chain_txs FINAL ORDER BY tx_id")
		require.NoError(t, err)
		defer rows.Close()
		var all []map[string]interface{}
		for rows.Next() {
			var data map[string]interface{}
			require.NoError(t, rows.Scan(&data))
			all = append(all, data)
		}
		require.NoError(t, rows.Err())
		require.Len(t, all, len(txs))
		out, err := json.Marshal(all)
		require.NoError(t, err)
		return string(out)
	}
	require.JSONEq(t, read(ctx), read(withFlatJSON(ctx)))

	many := map[string]interface{}{}
	for i := range 600 {
		many[fmt.Sprintf("extra%03d", i)] = fmt.Sprint("value", i)
	}
	txs = append(txs, PChainTx{TxID: "manyPaths", TxType: "Base", BlockNumber: 30_000_000, BlockTime: time.Now(), TxData: many})
	insert(txs[len(txs)-1])
	want := map[string]interface{}{}
	for _, tx := range txs {
		want[tx.TxID] = withoutNulls(tx.TxData)
	}
	var overflow uint64
	require.NoError(t, conn.QueryRow(ctx, "SELECT countIf(notEmpty(JSONSharedDataPaths(tx_data))) FROM p_chain_txs").Scan(&overflow))
	require.NotZero(t, overflow, "the test needs a transaction with shared data")

	server := NewTestServer(&MockConn{})
	server.conn = conn
	w := MakeRequest(t, server, "GET", "/api/v1/data/pchain/txs?limit=100")
	AssertJSONResponse(t, w, http.StatusOK)
	var list struct{ Data []PChainTx }
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
	got := map[string]interface{}{}
	for _, tx := range list.Data {
		got[tx.TxID] = withoutNulls(tx.TxData)
	}
	require.Equal(t, want, got)

	for _, id := range []string{"manyPaths", txs[0].TxID} {
		w = MakeRequest(t, server, "GET", "/api/v1/data/pchain/txs/"+id)
		AssertJSONResponse(t, w, http.StatusOK)
		var one struct{ Data PChainTx }
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &one))
		require.Equal(t, want[id], withoutNulls(one.Data.TxData))
	}
	w = MakeRequest(t, server, "GET", "/api/v1/data/pchain/txs/missing")
	require.Equal(t, http.StatusNotFound, w.Code)
}

// withoutNulls drops null fields and the objects left empty: the API lists every
// field any transaction on the page has.
func withoutNulls(v interface{}) interface{} {
	switch v := v.(type) {
	case map[string]interface{}:
		out := map[string]interface{}{}
		for k, x := range v {
			x = withoutNulls(x)
			if m, ok := x.(map[string]interface{}); x != nil && (!ok || len(m) > 0) {
				out[k] = x
			}
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(v))
		for i := range v {
			out[i] = withoutNulls(v[i])
		}
		return out
	}
	return v
}
