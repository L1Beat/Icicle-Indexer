package xchain

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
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

// TestSync runs against a fake node. Set ICICLE_TEST_CLICKHOUSE to the address
// of a throwaway server.
func TestSync(t *testing.T) {
	conn := testDB(t)
	ctx := context.Background()
	tx := func(id string, fee int) string {
		return txJSON(id, `"inputs":[`+fmt.Sprintf(in, 1000+fee)+`],"outputs":[`+fmt.Sprintf(out, 1000)+`]`)
	}
	var tip, blockReads atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string
			Params struct{ Height string }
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
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%s}`, result)
	}))
	defer srv.Close()
	c := NewClient(srv.URL + "/")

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
}

func testDB(t *testing.T) driver.Conn {
	t.Helper()
	addr := os.Getenv("ICICLE_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("ICICLE_TEST_CLICKHOUSE not set")
	}
	ctx := context.Background()
	admin, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}})
	require.NoError(t, err)
	const db = "icicle_xchain_test"
	require.NoError(t, admin.Exec(ctx, "DROP DATABASE IF EXISTS "+db))
	require.NoError(t, admin.Exec(ctx, "CREATE DATABASE "+db))
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Database: db}})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = conn.Close()
		_ = admin.Exec(ctx, "DROP DATABASE "+db)
		_ = admin.Close()
	})
	require.NoError(t, chwrapper.CreateTables(conn))
	return conn
}
