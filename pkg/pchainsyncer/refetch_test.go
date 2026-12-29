package pchainsyncer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ava-labs/avalanchego/ids"
	"github.com/ava-labs/avalanchego/utils/formatting"
	"github.com/ava-labs/avalanchego/vms/platformvm/block"
	"github.com/ava-labs/avalanchego/vms/platformvm/txs"
	"github.com/stretchr/testify/require"

	"icicle/pkg/chwrapper"
	"icicle/pkg/pchainrpc"
)

// TestRefetchFixesGuessedTimesAgainstClickHouse corrects pre-Banff rows stored
// with guessed times: RefetchBlocks, then the one-time cleanup script. Set
// ICICLE_TEST_CLICKHOUSE to the address of a throwaway server.
func TestRefetchFixesGuessedTimesAgainstClickHouse(t *testing.T) {
	addr := os.Getenv("ICICLE_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("ICICLE_TEST_CLICKHOUSE not set")
	}
	ctx := context.Background()
	admin, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}})
	require.NoError(t, err)
	defer admin.Close()
	const db = "icicle_pchain_refetch_test"
	require.NoError(t, admin.Exec(ctx, "DROP DATABASE IF EXISTS "+db))
	require.NoError(t, admin.Exec(ctx, "CREATE DATABASE "+db))
	defer func() { _ = admin.Exec(ctx, "DROP DATABASE "+db) }()
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Database: db}})
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, chwrapper.CreateTables(conn))

	// Clock: genesis until block 2 commits 1600740000. The proposal in block 5 is
	// rejected by block 6, the one in block 9 is committed by block 10.
	blocks := map[uint64][]byte{}
	want := map[string]int64{}
	var guessed []*pchainrpc.JSONBlock
	guess := func(h uint64) time.Time {
		return time.Date(2020, 9, 21, 0, 0, 0, 0, time.UTC).Add(time.Duration(h) * 2 * time.Second)
	}
	proposal := func(h uint64, utx txs.UnsignedTx, at int64) string {
		tx := &txs.Tx{Unsigned: utx}
		require.NoError(t, tx.Initialize(txs.Codec))
		blk, err := block.NewApricotProposalBlock(ids.Empty, h, tx)
		require.NoError(t, err)
		blocks[h] = blk.Bytes()
		data, err := json.Marshal(utx)
		require.NoError(t, err)
		guessed = append(guessed, &pchainrpc.JSONBlock{Height: h, Transactions: []pchainrpc.JSONTx{{
			TxID: tx.ID(), TxType: pchainrpc.TxTypeString(tx), BlockHeight: h, BlockTime: guess(h), TxData: data}}})
		want[tx.ID().String()] = at
		return tx.ID().String()
	}
	for _, h := range []uint64{2, 4, 6, 8, 10, 12} {
		var blk block.Block
		var err error
		if h == 6 {
			blk, err = block.NewApricotAbortBlock(ids.Empty, h)
		} else {
			blk, err = block.NewApricotCommitBlock(ids.Empty, h)
		}
		require.NoError(t, err)
		blocks[h] = blk.Bytes()
	}
	const genesis, first, second = 1599696000, 1600740000, 1600760000
	proposal(1, &txs.AdvanceTimeTx{Time: first}, genesis)
	proposal(3, &txs.RewardValidatorTx{TxID: ids.GenerateTestID()}, first)
	proposal(5, &txs.AdvanceTimeTx{Time: 1600750000}, first)
	proposal(7, &txs.RewardValidatorTx{TxID: ids.GenerateTestID()}, first)
	proposal(9, &txs.AdvanceTimeTx{Time: second}, first)
	last := proposal(11, &txs.RewardValidatorTx{TxID: ids.GenerateTestID()}, second)
	require.NoError(t, InsertPChainTxs(ctx, conn, 0, guessed))
	missing := ids.GenerateTestID() // never refetched, must survive the cleanup
	require.NoError(t, InsertPChainTxs(ctx, conn, 0, []*pchainrpc.JSONBlock{{Height: 13, Transactions: []pchainrpc.JSONTx{{
		TxID: missing, TxType: "Import", BlockHeight: 13, BlockTime: guess(13), TxData: []byte("{}")}}}}))
	want[missing.String()] = guess(13).Unix()

	require.NoError(t, conn.Exec(ctx, `INSERT INTO p_chain_tx_fees VALUES (0, 11, ?, ?, 'Import', 1000, 1)`, time.Unix(1600755000, 0), last))
	for id, kind := range map[string]string{"old": "legacy", "primary": "primary"} {
		require.NoError(t, conn.Exec(ctx, `INSERT INTO subnets (subnet_id, created_block, created_time, subnet_type, p_chain_id, last_updated, validator_manager_owner)
			VALUES (?, 11, ?, ?, 0, now64(3) - 60, '0xowner')`, id, guess(11), kind))
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Params struct{ Height json.RawMessage }
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		h, _ := strconv.ParseUint(strings.Trim(string(req.Params.Height), `"`), 10, 64)
		enc, _ := formatting.Encode(formatting.Hex, blocks[h])
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"block": enc, "encoding": "hex"}})
	}))
	defer srv.Close()
	fetcher := pchainrpc.NewFetcher(pchainrpc.FetcherOptions{RpcURL: srv.URL, MaxConcurrency: 4})
	defer fetcher.Close()

	script, err := os.ReadFile("../../sql/oneoff/fix_pchain_block_times_2026-12-30.sql")
	require.NoError(t, err)
	sql := regexp.MustCompile(`(?m)^ *--.*$`).ReplaceAllString(string(script), "")
	statements := strings.Split(strings.TrimSuffix(strings.TrimSpace(sql), ";"), ";\n")
	require.Len(t, statements, 3)
	cleanup := func() {
		for _, s := range statements {
			require.NoError(t, conn.Exec(ctx, s))
		}
	}
	// Distinct (time, data) per transaction without FINAL, to see leftovers.
	read := func() map[string]int64 {
		rows, err := conn.Query(ctx, `SELECT tx_id, uniqExact(block_time), uniqExact(toString(tx_data)), toInt64(toUnixTimestamp(max(block_time))) FROM p_chain_txs GROUP BY tx_id`)
		require.NoError(t, err)
		defer rows.Close()
		out := map[string]int64{}
		for rows.Next() {
			var id string
			var times, data uint64
			var at int64
			require.NoError(t, rows.Scan(&id, &times, &data, &at))
			require.EqualValues(t, 1, times, id)
			require.EqualValues(t, 1, data, id)
			out[id] = at
		}
		require.NoError(t, rows.Err())
		return out
	}

	before := read()
	cleanup() // without the refetch it must not remove or change a transaction
	require.Equal(t, before, read())

	for range 2 { // repeating it changes nothing
		require.NoError(t, RefetchBlocks(ctx, conn, fetcher, 0, 1, 12, 5))
		cleanup()
		require.Equal(t, want, read())

		var at time.Time
		var owner string
		require.NoError(t, conn.QueryRow(ctx, `SELECT block_time FROM p_chain_tx_fees FINAL WHERE tx_id = ?`, last).Scan(&at))
		require.EqualValues(t, second, at.Unix())
		require.NoError(t, conn.QueryRow(ctx, `SELECT created_time, validator_manager_owner FROM subnets FINAL WHERE subnet_id = 'old'`).Scan(&at, &owner))
		require.EqualValues(t, second, at.Unix())
		require.Equal(t, "0xowner", owner)
		require.NoError(t, conn.QueryRow(ctx, `SELECT created_time FROM subnets FINAL WHERE subnet_id = 'primary'`).Scan(&at))
		require.Equal(t, guess(11).Unix(), at.Unix())
	}
}
