package api

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/require"

	"icicle/pkg/chwrapper"
)

// TestPChainBlockTimesFixAgainstClickHouse runs the one-time correction on real
// mainnet transactions stored with guessed times. The expected times are
// blockTimestamp from Avalanche's Data API. Set ICICLE_TEST_CLICKHOUSE to the
// address of a throwaway server.
func TestPChainBlockTimesFixAgainstClickHouse(t *testing.T) {
	addr := os.Getenv("ICICLE_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("ICICLE_TEST_CLICKHOUSE not set")
	}
	ctx := context.Background()
	admin, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}})
	require.NoError(t, err)
	defer admin.Close()
	const db = "icicle_pchain_times_test"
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
		WantTime    int64           `json:"want_time"`
	}
	require.NoError(t, json.Unmarshal(raw, &txs))
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO p_chain_txs (tx_id, tx_type, block_number, block_time, p_chain_id, tx_data)`)
	require.NoError(t, err)
	want := map[string]int64{}
	var old, recent uint64 // a pre-Banff block and a later one
	guessed := 0
	for _, tx := range txs {
		require.NoError(t, batch.Append(tx.TxID, tx.TxType, tx.BlockNumber, tx.BlockTime, uint32(0), string(tx.TxData)))
		want[tx.TxID] = tx.BlockTime.Unix()
		if tx.BlockNumber > 2716218 {
			recent = tx.BlockNumber
			continue
		}
		guessed++
		if tx.TxType == "AdvanceTime" {
			var data struct{ Time int64 }
			require.NoError(t, json.Unmarshal(tx.TxData, &data))
			want[tx.TxID] = data.Time
		} else {
			want[tx.TxID] = tx.WantTime
			old = tx.BlockNumber
		}
	}
	// No clock at or below this block: the row must survive as it is.
	early := time.Date(2020, 9, 21, 0, 0, 0, 0, time.UTC)
	require.NoError(t, batch.Append("no-clock", "Import", uint64(0), early, uint32(0), "{}"))
	want["no-clock"] = early.Unix()
	require.NoError(t, batch.Send())
	require.NotZero(t, old)
	require.NotZero(t, recent)
	require.Greater(t, guessed, 5)

	var oldGuess, recentTime time.Time
	require.NoError(t, conn.QueryRow(ctx, `SELECT any(block_time) FROM p_chain_txs WHERE block_number = ?`, old).Scan(&oldGuess))
	require.NoError(t, conn.QueryRow(ctx, `SELECT any(block_time) FROM p_chain_txs WHERE block_number = ?`, recent).Scan(&recentTime))
	for id, s := range map[string]struct {
		block uint64
		at    time.Time
		kind  string
	}{"old": {old, oldGuess, "legacy"}, "recent": {recent, recentTime, "legacy"}, "primary": {0, early, "primary"}} {
		require.NoError(t, conn.Exec(ctx, `INSERT INTO subnets (subnet_id, created_block, created_time, subnet_type, chain_id, p_chain_id, last_updated, validator_manager_owner)
			VALUES (?, ?, ?, ?, 'c', 0, now64(3) - 60, '0xowner')`, id, s.block, s.at, s.kind))
	}

	// Without FINAL, so a leftover guessed row would show.
	const dataQuery = `SELECT tx_id, toInt64(toUnixTimestamp(block_time)), toString(tx_data) FROM p_chain_txs`
	read := func() (map[string]int64, map[string]string) {
		rows, err := conn.Query(ctx, dataQuery)
		require.NoError(t, err)
		defer rows.Close()
		times, data := map[string]int64{}, map[string]string{}
		for rows.Next() {
			var id, d string
			var at int64
			require.NoError(t, rows.Scan(&id, &at, &d))
			require.NotContains(t, times, id, "stored twice")
			times[id], data[id] = at, d
		}
		require.NoError(t, rows.Err())
		return times, data
	}
	_, before := read()

	script, err := os.ReadFile("../../sql/oneoff/fix_pchain_block_times_2026-12-30.sql")
	require.NoError(t, err)
	sql := regexp.MustCompile(`(?m)^ *--.*$`).ReplaceAllString(string(script), "")
	statements := strings.Split(strings.TrimSuffix(strings.TrimSpace(sql), ";"), ";\n")
	require.Len(t, statements, 3)

	// The delete alone must not remove a row that has no corrected copy.
	require.NoError(t, conn.Exec(ctx, statements[1]))
	_, kept := read()
	require.Equal(t, before, kept)

	for range 2 { // running it again changes nothing
		for _, s := range statements {
			require.NoError(t, conn.Exec(ctx, s))
		}
		times, data := read()
		require.Equal(t, want, times)
		require.Equal(t, before, data)
	}

	subnet := func(id string) (at time.Time) {
		var owner string
		require.NoError(t, conn.QueryRow(ctx, `SELECT created_time, validator_manager_owner FROM subnets FINAL WHERE subnet_id = ?`, id).Scan(&at, &owner))
		require.Equal(t, "0xowner", owner)
		return at
	}
	var oldTime time.Time
	require.NoError(t, conn.QueryRow(ctx, `SELECT any(block_time) FROM p_chain_txs WHERE block_number = ?`, old).Scan(&oldTime))
	require.NotEqual(t, oldGuess, oldTime)
	require.Equal(t, oldTime, subnet("old"))
	require.Equal(t, recentTime, subnet("recent"))
	require.Equal(t, early, subnet("primary"))
}
