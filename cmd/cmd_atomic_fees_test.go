package cmd

import (
	"context"
	"encoding/hex"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/require"

	"icicle/pkg/chwrapper"
)

// TestAtomicFeesAgainstClickHouse backfills the fees of real mainnet blocks,
// twice. The expected fees come from Avalanche's Data API. Set
// ICICLE_TEST_CLICKHOUSE to the address of a throwaway server.
func TestAtomicFeesAgainstClickHouse(t *testing.T) {
	addr := os.Getenv("ICICLE_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("ICICLE_TEST_CLICKHOUSE not set")
	}
	ctx := context.Background()
	admin, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}})
	require.NoError(t, err)
	defer admin.Close()
	const db = "icicle_atomic_fees_test"
	require.NoError(t, admin.Exec(ctx, "DROP DATABASE IF EXISTS "+db))
	require.NoError(t, admin.Exec(ctx, "CREATE DATABASE "+db))
	defer func() { _ = admin.Exec(ctx, "DROP DATABASE "+db) }()
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Database: db}})
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, chwrapper.CreateTables(conn))

	apricot := time.Date(2021, 9, 29, 16, 18, 0, 0, time.UTC)
	helicon := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	for _, b := range []struct {
		fixture string
		block   uint32
		time    time.Time
	}{{"export_single", 5_000_013, apricot}, {"import_single", 5_000_026, apricot},
		{"import_batch", 102_700_788, helicon}, {"export_batch", 102_769_151, helicon}} {
		raw, err := os.ReadFile("../pkg/atomictx/testdata/" + b.fixture + ".hex")
		require.NoError(t, err)
		ext, err := hex.DecodeString(strings.TrimSpace(string(raw)))
		require.NoError(t, err)
		hash := extDataHash(ext)
		require.NoError(t, conn.Exec(ctx, `INSERT INTO raw_blocks (chain_id, block_number, block_time, block_extra_data, ext_data_hash) VALUES (43114, ?, ?, unhex(?), unhex(?))`,
			b.block, b.time, hex.EncodeToString(ext), hex.EncodeToString(hash[:])))
	}
	// A range finished before fees were stored must still get them.
	require.NoError(t, saveBackfillState(ctx, conn, "atomic-decode:43114:0-103000000", 103_000_000, 103_000_000))
	// Its transfers are enough for the balance phase, which stops later, at the
	// native_balances watermark. The EVM indexer creates that table.
	require.NoError(t, conn.Exec(ctx, `CREATE TABLE indexer_watermarks (chain_id UInt32, indexer_name String, last_block_num UInt64) ENGINE = ReplacingMergeTree ORDER BY (chain_id, indexer_name)`))
	require.ErrorContains(t, applyAtomic(ctx, conn, AtomicBackfillOptions{To: 103_000_000}), "native_balances watermark")
	require.ErrorContains(t, applyAtomic(ctx, conn, AtomicBackfillOptions{To: 103_000_001}), "decode phase")
	for _, to := range []uint32{103_000_000, 103_000_001} { // a new range decodes again
		require.NoError(t, decodeAtomic(ctx, conn, AtomicBackfillOptions{To: to, DecodeStep: 50_000_000}))
		type row struct {
			Block uint32 `ch:"block_number"`
			Kind  string `ch:"kind"`
			Fee   uint64 `ch:"fee"`
		}
		var got []row
		require.NoError(t, conn.Select(ctx, &got, `SELECT block_number, kind, fee FROM c_chain_atomic_fees FINAL ORDER BY block_number`))
		require.Equal(t, []row{{5_000_013, "export", 1_000_000}, {5_000_026, "import", 1_000_000},
			{102_700_788, "import", 10_000_000}, {102_769_151, "export", 168_450}}, got)
		var transfers uint64
		require.NoError(t, conn.QueryRow(ctx, `SELECT count() FROM raw_atomic_transfers FINAL`).Scan(&transfers))
		require.EqualValues(t, 4, transfers)
	}
}
