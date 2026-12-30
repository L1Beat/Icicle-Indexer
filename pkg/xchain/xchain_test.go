package xchain

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/require"

	"icicle/pkg/chwrapper"
)

const (
	in   = `{"assetID":"FvwEAhmxKfeiG8SnEvq42hc6whRyY3EFYAvebMqDNDGCgxN5Z","input":{"amount":%d,"signatureIndices":[0]}}`
	out  = `{"assetID":"FvwEAhmxKfeiG8SnEvq42hc6whRyY3EFYAvebMqDNDGCgxN5Z","output":{"amount":%d,"locktime":0}}`
	junk = `{"assetID":"other","input":{"amount":7},"output":{"amount":9}}`
)

func txJSON(id, fields string) string {
	return fmt.Sprintf(`{"id":%q,"unsignedTx":{"networkID":1,%s}}`, id, fields)
}

func TestFee(t *testing.T) {
	for _, c := range []struct {
		fields, kind string
		fee          uint64
	}{
		// Mainnet oSp6MsJjn8KEoSHMZdrNZwj449UNPBGeQjRZdr2xSb568PwAW, 2020.
		{`"outputs":[` + fmt.Sprintf(out+","+out, 100000000000, 181839000000) + `],"inputs":[` + fmt.Sprintf(in, 281840000000) + `]`, "BaseTx", 1_000_000},
		// Mainnet 2153bFsg3d5zDTzqWhBwq6nrTc5AkWCVt8woJQoJyMktHern6H, block 1.
		{`"outputs":[` + fmt.Sprintf(out+","+out, 13068217219, 88763920000) + `],"inputs":[` + fmt.Sprintf(in, 101833137219) + `]`, "BaseTx", 1_000_000},
		{`"inputs":[],"outputs":[` + fmt.Sprintf(out, 40) + `],"sourceChain":"C","importedInputs":[` + junk + "," + fmt.Sprintf(in, 100) + `]`, "ImportTx", 60},
		{`"inputs":[` + fmt.Sprintf(in, 100) + `],"outputs":[` + junk + `],"destinationChain":"C","exportedOutputs":[` + fmt.Sprintf(out, 90) + `]`, "ExportTx", 10},
		{`"inputs":[` + fmt.Sprintf(in, 100) + `],"outputs":[],"initialStates":[]`, "CreateAssetTx", 100},
		{`"inputs":[` + fmt.Sprintf(in, 100) + `],"outputs":[],"operations":[]`, "OperationTx", 100},
	} {
		var tx Tx
		require.NoError(t, json.Unmarshal([]byte(txJSON("x", c.fields)), &tx))
		fee, err := tx.Fee()
		require.NoError(t, err)
		require.Equal(t, c.fee, fee)
		require.Equal(t, c.kind, tx.Type())
	}
	var tx Tx
	require.NoError(t, json.Unmarshal([]byte(txJSON("x", `"outputs":[`+fmt.Sprintf(out, 1)+`]`)), &tx))
	_, err := tx.Fee()
	require.Error(t, err)
}

// TestSyncAndBackfill runs both against a fake node and Data API. Set
// ICICLE_TEST_CLICKHOUSE to the address of a throwaway server.
func TestSyncAndBackfill(t *testing.T) {
	addr := os.Getenv("ICICLE_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("ICICLE_TEST_CLICKHOUSE not set")
	}
	ctx := context.Background()
	admin, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}})
	require.NoError(t, err)
	defer admin.Close()
	const db = "icicle_xchain_test"
	require.NoError(t, admin.Exec(ctx, "DROP DATABASE IF EXISTS "+db))
	require.NoError(t, admin.Exec(ctx, "CREATE DATABASE "+db))
	defer func() { _ = admin.Exec(ctx, "DROP DATABASE "+db) }()
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Database: db}})
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, chwrapper.CreateTables(conn))

	tx := func(id string, fee int) string {
		return txJSON(id, `"inputs":[`+fmt.Sprintf(in, 1000+fee)+`],"outputs":[`+fmt.Sprintf(out, 1000)+`]`)
	}
	var tip, blockReads atomic.Int64
	var failPage atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			switch r.URL.Query().Get("pageToken") {
			case "": // "b" is in two vertices, the older one on the next page
				fmt.Fprint(w, `{"vertices":[{"vertexTimestamp":300,"txCount":0,"transactions":[]},{"vertexTimestamp":200,"txCount":2,"transactions":["a","b"]}],"nextPageToken":"p2"}`)
			case "p2":
				if failPage.Load() {
					http.Error(w, "busy", http.StatusTooManyRequests)
					return
				}
				fmt.Fprint(w, `{"vertices":[{"vertexTimestamp":100,"txCount":1,"transactions":["b"]}]}`)
			}
			return
		}
		var req struct {
			Method string
			Params struct{ Height, TxID string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		result := ""
		switch req.Method {
		case "avm.getHeight":
			result = fmt.Sprintf(`{"height":"%d"}`, tip.Load())
		case "avm.getBlockByHeight":
			blockReads.Add(1)
			h, _ := strconv.Atoi(req.Params.Height)
			result = fmt.Sprintf(`{"block":{"height":%d,"time":%d,"txs":[%s]}}`, h, 1682434942+h, tx("block"+req.Params.Height, 5))
		case "avm.getTx":
			result = fmt.Sprintf(`{"tx":%s}`, tx(req.Params.TxID, 7))
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%s}`, result)
	}))
	defer srv.Close()
	c := NewClient(srv.URL + "/")
	c.dataURL, c.backoff, c.dataInterval = srv.URL, time.Millisecond, 20*time.Millisecond

	type sums struct{ Txs, Fees, Last uint64 }
	stored := func(where string) (s sums) {
		require.NoError(t, conn.QueryRow(ctx, `SELECT count(), sum(fee), max(block_number) FROM (SELECT * FROM x_chain_tx_fees FINAL) WHERE `+where).Scan(&s.Txs, &s.Fees, &s.Last))
		return s
	}
	tip.Store(1200)
	require.NoError(t, syncToTip(ctx, conn, c))
	require.Equal(t, sums{1200, 6000, 1200}, stored("1"))
	tip.Store(1203)
	require.NoError(t, syncToTip(ctx, conn, c)) // reads only the new blocks
	require.Equal(t, sums{1203, 6015, 1203}, stored("1"))
	require.EqualValues(t, 1203, blockReads.Load())

	state := filepath.Join(t.TempDir(), "state.json")
	failPage.Store(true)
	start := time.Now()
	require.ErrorContains(t, Backfill(ctx, conn, c, state), "429")
	require.GreaterOrEqual(t, time.Since(start), 7*20*time.Millisecond, "the second page and its 6 retries wait")
	failPage.Store(false)
	for i := range 3 { // the second run has nothing left to do, the third starts over
		if i == 2 {
			require.NoError(t, conn.Exec(ctx, "TRUNCATE TABLE x_chain_tx_fees"))
			failPage.Store(true) // stops before the first insert
			require.Error(t, Backfill(ctx, conn, c, state))
			failPage.Store(false)
			b, err := os.ReadFile(state)
			require.NoError(t, err)
			require.JSONEq(t, `{"token":"","vertices":0,"txs":0,"done":false}`, string(b))
		}
		require.NoError(t, Backfill(ctx, conn, c, state))
		require.Equal(t, sums{2, 14, 0}, stored("block_number = 0"))
	}
	require.Equal(t, uint64(1), stored("tx_id = 'b' AND toUnixTimestamp(block_time) = 100").Txs, "the earliest vertex sets the time")
	b, err := os.ReadFile(state)
	require.NoError(t, err)
	require.True(t, strings.Contains(string(b), `"vertices":3,"txs":3,"done":true`), string(b))
}
