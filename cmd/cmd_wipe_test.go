package cmd

import (
	"context"
	"os"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/require"

	"icicle/pkg/chwrapper"
)

// A wipe of the calculated tables must keep the P-Chain fees and the view that
// fills them, because their history does not come back on its own. Set
// ICICLE_TEST_CLICKHOUSE to the address of a throwaway server.
func TestWipeKeepsPChainFees(t *testing.T) {
	addr := os.Getenv("ICICLE_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("ICICLE_TEST_CLICKHOUSE not set")
	}
	ctx := context.Background()
	admin, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}})
	require.NoError(t, err)
	defer admin.Close()
	const db = "icicle_wipe_test"
	require.NoError(t, admin.Exec(ctx, "DROP DATABASE IF EXISTS "+db))
	require.NoError(t, admin.Exec(ctx, "CREATE DATABASE "+db))
	defer func() { _ = admin.Exec(ctx, "DROP DATABASE "+db) }()
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Database: db}})
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, chwrapper.CreateTables(conn))
	require.NoError(t, conn.Exec(ctx, "INSERT INTO p_chain_tx_fees (tx_id, fee) VALUES ('a', 5)"))
	count := func(sql string) (n uint64) {
		require.NoError(t, conn.QueryRow(ctx, sql).Scan(&n))
		return n
	}

	require.NoError(t, wipeCalculatedTables(conn, false))
	require.Equal(t, uint64(1), count("SELECT count() FROM p_chain_tx_fees"))
	require.Equal(t, uint64(1), count("SELECT count() FROM system.tables WHERE database = currentDatabase() AND name = 'p_chain_tx_fees_mv'"))
	require.Zero(t, count("SELECT count() FROM system.tables WHERE database = currentDatabase() AND name = 'l1_fee_stats'"))

	require.NoError(t, chwrapper.CreateTables(conn))
	require.NoError(t, wipePChainTables(conn, true))
	require.Zero(t, count("SELECT count() FROM p_chain_tx_fees"))
}
