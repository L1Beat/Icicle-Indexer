package api

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"icicle/pkg/chwrapper"
)

// Pages without a transaction that can be affected must not pay for the lookup.
func TestApplyChargedGasPrices_SkipsUnaffected(t *testing.T) {
	queries := 0
	server := NewTestServer(&MockConn{QueryFunc: func(ctx context.Context, query string, args ...interface{}) (driver.Rows, error) {
		queries++
		return nil, ErrMockDB
	}})
	inRange := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	unaffected := []Transaction{
		{Type: 2, BlockTime: chargedPricesFrom.Add(-time.Second)},
		{Type: 2, BlockTime: chargedPricesTo},
		{Type: 0, BlockTime: inRange},
	}
	require.NoError(t, server.applyChargedGasPrices(context.Background(), 43114, unaffected))
	assert.Zero(t, queries)

	// A failed lookup is an error, not a page with prices that may be wrong.
	require.Error(t, server.applyChargedGasPrices(context.Background(), 43114, []Transaction{{Type: 2, BlockTime: inRange}}))
	assert.Equal(t, 1, queries)
}

// TestChargedGasPriceAgainstClickHouse checks every endpoint that returns a
// transaction. Set ICICLE_TEST_CLICKHOUSE to the address of a throwaway server.
func TestChargedGasPriceAgainstClickHouse(t *testing.T) {
	addr := os.Getenv("ICICLE_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("ICICLE_TEST_CLICKHOUSE not set")
	}
	ctx := context.Background()
	admin, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}})
	require.NoError(t, err)
	defer admin.Close()
	const db = "icicle_charged_price_test"
	require.NoError(t, admin.Exec(ctx, "DROP DATABASE IF EXISTS "+db))
	require.NoError(t, admin.Exec(ctx, "CREATE DATABASE "+db))
	defer func() { _ = admin.Exec(ctx, "DROP DATABASE "+db) }()
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Database: db}})
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, chwrapper.CreateTables(conn))

	// Txs 1-3 share a block, all stored at 20 gwei. Only 1 and 3 have a correction.
	require.NoError(t, conn.Exec(ctx, `INSERT INTO raw_txs (chain_id, hash, block_number, block_time, transaction_index, from, to, gas_used, gas_price, type, success)
		SELECT 43114, unhex(leftPad(hex(number), 64, '0')), 100, toDateTime64('2026-11-01 00:00:00.123', 3, 'UTC'), number,
			unhex(repeat('aa', 20)), unhex(repeat('bb', 20)), 21000, 20000000000, 2, true FROM numbers(1, 3)`))
	require.NoError(t, conn.Exec(ctx, `INSERT INTO raw_tx_gas_prices (chain_id, block_number, hash, block_time, gas_price, stored_gas_price)
		SELECT 43114, 100, unhex(leftPad(hex(number), 64, '0')), toDateTime64('2026-11-01 00:00:00.123', 3, 'UTC'), 5000000000 + number, 20000000000 FROM numbers(1, 3) WHERE number != 2`))

	server := NewTestServer(&MockConn{})
	server.conn = conn
	hash := func(n string) string { return "0x" + strings.Repeat("0", 63) + n }
	want := map[string]uint64{hash("1"): 5000000001, hash("2"): 20000000000, hash("3"): 5000000003}

	base := "/api/v1/data/evm/43114"
	address := base + "/address/0x" + strings.Repeat("aa", 20) + "/txs"
	for _, path := range []string{
		base + "/txs", base + "/txs?include=transfers", base + "/txs?block_number=100",
		address, address + "?include=transfers",
	} {
		w := MakeRequest(t, server, "GET", path)
		AssertJSONResponse(t, w, http.StatusOK)
		var resp struct{ Data []Transaction }
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		got := map[string]uint64{}
		for _, tx := range resp.Data {
			got[tx.Hash] = tx.GasPrice
		}
		assert.Equal(t, want, got, path)
	}
	for h, price := range want {
		w := MakeRequest(t, server, "GET", base+"/txs/"+h)
		AssertJSONResponse(t, w, http.StatusOK)
		var resp struct{ Data TransactionDetail }
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, price, resp.Data.GasPrice, h)
	}
}
