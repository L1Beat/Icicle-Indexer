package pchainsyncer

import (
	"context"
	"os"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/require"

	"icicle/pkg/chwrapper"
)

// TestUpdateL1FeesAgainstClickHouse needs ICICLE_TEST_CLICKHOUSE, the address of
// a throwaway server.
func TestUpdateL1FeesAgainstClickHouse(t *testing.T) {
	addr := os.Getenv("ICICLE_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("ICICLE_TEST_CLICKHOUSE not set")
	}
	ctx := context.Background()
	admin, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}})
	require.NoError(t, err)
	defer admin.Close()
	const db = "icicle_l1_fees_test"
	require.NoError(t, admin.Exec(ctx, "DROP DATABASE IF EXISTS "+db))
	require.NoError(t, admin.Exec(ctx, "CREATE DATABASE "+db))
	defer func() { _ = admin.Exec(ctx, "DROP DATABASE "+db) }()
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Database: db}})
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, chwrapper.CreateTables(conn))

	for _, q := range []string{
		`INSERT INTO subnets (subnet_id, subnet_type, p_chain_id) VALUES ('s1', 'l1', 0), ('empty', 'l1', 0), ('old', 'legacy', 0), ('s1', 'l1', 5)`,
		`INSERT INTO l1_validator_history (validation_id, subnet_id, node_id, created_block, created_time, initial_balance, p_chain_id) VALUES
			('a', 's1', 'n1', 1, '2026-11-01 00:00:00', 51200, 0), ('other', 's1', 'n1', 1, '2026-11-01 00:00:00', 512, 5)`,
		// "b" and "c" start only here, and the top-up of "a" is missing. The refund is a
		// wrong estimate. "c" is in no other table, and one of its rows has no node.
		`INSERT INTO l1_validator_balance_txs (validation_id, tx_id, tx_type, subnet_id, node_id, block_number, block_time, amount, p_chain_id) VALUES
			('b', 'tb', 'RegisterL1Validator', 's1', 'n2', 2, '2026-11-01 00:00:00', 512000, 0),
			('c', 'tc', 'ConvertSubnetToL1', 's1', 'n3', 2, '2026-11-01 00:00:00', 1024, 0), ('c', 'rc', 'DisableL1Validator', 's1', '', 3, '2026-11-01 00:01:00', 5, 0)`,
		`INSERT INTO l1_validator_refunds (tx_id, validation_id, subnet_id, refund_amount, block_number, block_time, p_chain_id) VALUES
			('w', 'b', 's1', 99, 4, '2026-11-01 00:01:40', 0)`,
		`INSERT INTO p_chain_txs (tx_id, tx_type, block_number, block_time, p_chain_id, tx_data) VALUES
			('t', 'IncreaseL1ValidatorBalance', 3, '2026-11-02 00:00:00', 0, '{"validationID":"a","balance":5120}')`,
		`INSERT INTO l1_validator_weight_txs (validation_id, tx_id, weight, block_number, block_time, p_chain_id) VALUES ('b', 'w', 0, 4, '2026-11-01 00:01:40', 0)`,
		`INSERT INTO l1_validator_state (validation_id, subnet_id, node_id, weight, balance, active, start_time, last_updated, p_chain_id) VALUES
			('a', 's1', 'n1', 7, 0, false, '2026-11-01 00:00:00', '2026-11-03 00:00:00', 0), ('b', 's1', 'n2', 8, 0, false, '2026-11-01 00:00:00', '2026-11-03 00:00:00', 0)`,
	} {
		require.NoError(t, conn.Exec(ctx, q))
	}
	require.NoError(t, updateL1Fees(ctx, conn, 0))

	// "a" ran out twice: 100 s and 10 s. "b" was removed after 100 s of 1000, "c" had 2 s.
	var got string
	require.NoError(t, conn.QueryRow(ctx, `SELECT toString(groupArray(r)) FROM (
		SELECT (subnet_id, initial_deposits, top_up_deposits, total_deposited, total_refunded, current_balance, total_fees_paid, deposit_tx_count, validator_count) AS r
		FROM l1_fee_stats FINAL ORDER BY subnet_id)`).Scan(&got))
	require.Equal(t, `[('empty',0,0,0,0,0,0,0,0),('s1',564224,5120,569344,460800,0,108544,4,3)]`, got)
	require.NoError(t, conn.QueryRow(ctx, `SELECT toString(groupArray(r)) FROM (
		SELECT (validation_id, weight, initial_deposit, total_topups, refund_amount, balance, fees_paid) AS r
		FROM l1_validator_state FINAL ORDER BY validation_id)`).Scan(&got))
	require.Equal(t, `[('a',7,51200,5120,0,0,56320),('b',8,512000,0,460800,0,51200)]`, got)

	// Both still have funds in the replay. "gone" left, but its removal is not indexed.
	require.NoError(t, conn.Exec(ctx, `INSERT INTO l1_validator_history (validation_id, subnet_id, node_id, created_block, created_time, initial_balance) VALUES
		('gone', 's1', 'n4', 5, '2026-11-01 00:00:00', 1000000000000000), ('here', 's1', 'n5', 5, '2026-11-01 00:00:00', 1000000000000000)`))
	require.NoError(t, conn.Exec(ctx, `INSERT INTO l1_validator_state (validation_id, subnet_id, node_id, balance, active, last_updated) VALUES
		('gone', 's1', 'n4', 0, false, '2026-11-03 00:00:00'), ('here', 's1', 'n5', 1, true, '2026-11-03 00:00:00')`))
	require.NoError(t, updateL1Fees(ctx, conn, 0))
	require.NoError(t, conn.QueryRow(ctx, `SELECT toString(groupArray(r)) FROM (
		SELECT (validation_id, balance > 1, initial_deposit = balance + fees_paid) AS r
		FROM l1_validator_state FINAL WHERE validation_id IN ('gone', 'here') ORDER BY validation_id)`).Scan(&got))
	require.Equal(t, `[('gone',0,0),('here',1,1)]`, got)
}
