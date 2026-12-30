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

func TestReplayL1Fees(t *testing.T) {
	ev := func(id string, t int64, seconds uint64) l1FeeEvent {
		return l1FeeEvent{ValidationID: id, Time: t, Amount: seconds * l1FeeRate}
	}
	remove := func(id string, t int64) l1FeeEvent { return l1FeeEvent{ValidationID: id, Time: t, Removal: true} }
	spans := replayL1Fees([]l1FeeEvent{
		ev("dry", 100, 50), ev("dry", 500, 10), ev("dry", 505, 10), // runs out, then two top-ups that join
		ev("removed", 100, 1000), remove("removed", 130), ev("removed", 200, 5), // a disabled validator can be topped up
		ev("running", 900, 1000),
		{ValidationID: "tiny", Time: 100, Amount: 1}, ev("tiny", 300, 7), // starts with 1 nAVAX, like some real ones
	}, 1000)
	span := func(id string, from, to int64) l1FeeSpan { return l1FeeSpan{ValidationID: id, From: from, To: to} }
	require.Equal(t, []l1FeeSpan{
		span("dry", 100, 150), span("dry", 500, 520),
		span("removed", 100, 130), span("removed", 200, 205),
		span("running", 900, 1000), span("tiny", 300, 307),
	}, spans)

	var days []string
	l1FeeSpan{From: secondsPerDay - 10, To: 2*secondsPerDay + 5}.eachDay(func(day time.Time, seconds uint64) {
		days = append(days, fmt.Sprint(day.Format(time.DateOnly), " ", seconds))
	})
	require.Equal(t, []string{"1970-01-01 10", "1970-01-02 86400", "1970-01-03 5"}, days)
}

func TestXChainFees(t *testing.T) {
	for _, first := range []time.Time{{}, time.Unix(0, 0), time.Date(2020, 9, 23, 0, 0, 0, 0, time.UTC)} {
		require.Nil(t, xChainFees(first, 5), first)
	}
	require.Equal(t, "5", *xChainFees(time.Date(2020, 9, 22, 2, 0, 0, 0, time.UTC), 5))
}

func TestBurnedSeries_BadInput(t *testing.T) {
	server := NewTestServer(&MockConn{})
	for _, q := range []string{"granularity=hour", "from=nonsense", "to=nonsense"} {
		w := MakeRequest(t, server, "GET", "/api/v1/metrics/burned/timeseries?"+q)
		AssertErrorResponse(t, w, http.StatusBadRequest, ErrInvalidParameter)
	}
}

// TestBurnedSeriesAgainstClickHouse needs ICICLE_TEST_CLICKHOUSE, the address of
// a throwaway server.
func TestBurnedSeriesAgainstClickHouse(t *testing.T) {
	addr := os.Getenv("ICICLE_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("ICICLE_TEST_CLICKHOUSE not set")
	}
	ctx := context.Background()
	admin, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}})
	require.NoError(t, err)
	defer admin.Close()
	const db = "icicle_burned_series_test"
	require.NoError(t, admin.Exec(ctx, "DROP DATABASE IF EXISTS "+db))
	require.NoError(t, admin.Exec(ctx, "CREATE DATABASE "+db))
	defer func() { _ = admin.Exec(ctx, "DROP DATABASE "+db) }()
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Database: db}})
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, chwrapper.CreateTables(conn))

	for _, q := range []string{
		`CREATE TABLE metrics (chain_id UInt32, metric_name LowCardinality(String), granularity LowCardinality(String),
			period DateTime64(3, 'UTC'), value UInt64, computed_at DateTime64(3, 'UTC') DEFAULT now64(3))
			ENGINE = ReplacingMergeTree(computed_at) ORDER BY (chain_id, metric_name, granularity, period)`,
		// Saturday 28 November to Tuesday 1 December 2026. The hour row and the other chain must not count.
		`INSERT INTO metrics (chain_id, metric_name, granularity, period, value) VALUES
			(43114, 'fees_burned_total', 'day', '2026-11-28 00:00:00', 1000), (43114, 'fees_burned_total', 'day', '2026-11-29 00:00:00', 2000),
			(43114, 'fees_burned_total', 'day', '2026-12-01 00:00:00', 3000), (43114, 'fees_burned_total', 'hour', '2026-12-01 01:00:00', 5),
			(1, 'fees_burned_total', 'day', '2026-12-01 00:00:00', 5)`,
		// The fee of 2 December comes after the last C-Chain day.
		`INSERT INTO c_chain_atomic_fees (chain_id, block_number, tx_index, kind, block_time, fee) VALUES
			(43114, 1, 0, 'import', '2026-11-28 12:00:00', 10), (43114, 2, 0, 'export', '2026-12-02 12:00:00', 10)`,
		`INSERT INTO x_chain_tx_fees (block_number, tx_id, block_time, fee) VALUES (1, 'x', '2026-11-30 23:59:59', 20)`,
		`INSERT INTO p_chain_tx_fees (p_chain_id, block_number, tx_id, block_time, fee) VALUES (0, 1, 'p', '2026-12-01 00:00:00', 30), (5, 1, 'q', '2026-12-01 00:00:00', 7)`,
		// "both" is in both tables and must count once. It burns 20 s over midnight,
		// runs out, and is topped up on 1 December with 30 s, removed after 10 s.
		`INSERT INTO l1_validator_history (validation_id, subnet_id, node_id, created_block, created_time, initial_balance) VALUES
			('both', 's1', 'n1', 1, '2026-11-28 23:59:50', 10240),
			('same second', 's1', 'n3', 2, '2026-11-29 06:00:00', 512000)`,
		`INSERT INTO l1_validator_balance_txs (validation_id, tx_id, tx_type, subnet_id, node_id, block_time, amount) VALUES
			('both', 'a', 'RegisterL1Validator', 's1', 'n1', '2026-11-28 23:59:50', 10240),
			('only', 'b', 'ConvertSubnetToL1', 's2', 'n2', '2026-11-29 05:00:00', 512000)`,
		// Primary Network validators are in this table too. They do not pay the fee.
		`INSERT INTO l1_validator_state (validation_id, subnet_id, node_id, active, start_time, balance) VALUES
			('only', 's2', 'n2', false, '2026-11-29 05:00:00', 0),
			('primary', '11111111111111111111111111111111LpoYY', 'n4', true, '2026-11-01 00:00:00', 0)`,
		`INSERT INTO p_chain_txs (tx_id, tx_type, block_number, block_time, tx_data) VALUES
			('t', 'IncreaseL1ValidatorBalance', 5, '2026-12-01 10:00:00', '{"validationID":"both","balance":15360}'),
			('t', 'IncreaseL1ValidatorBalance', 5, '2026-12-01 10:00:00', '{"validationID":"both","balance":15360}'),
			('d', 'DisableL1Validator', 6, '2026-11-29 05:01:40', '{"validationID":"only"}')`,
		`INSERT INTO l1_validator_weight_txs (validation_id, tx_id, weight, block_number, block_time) VALUES
			('both', 'w', 0, 7, '2026-12-01 10:00:10'), ('only', 'w2', 9, 2, '2026-11-29 05:00:01'),
			('same second', 'w3', 0, 3, '2026-11-29 06:00:00')`,
	} {
		require.NoError(t, conn.Exec(ctx, q))
	}
	server := NewTestServer(&MockConn{})
	server.conn = conn
	get := func(path string, data any) {
		w := MakeRequest(t, server, "GET", path)
		AssertJSONResponse(t, w, http.StatusOK)
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &struct{ Data any }{data}))
	}
	series := func(query string) (out []string) {
		var s BurnedSeries
		get("/api/v1/metrics/burned/timeseries?"+query, &s)
		require.Equal(t, "2026-12-01", s.Through)
		for _, p := range s.Series {
			b, x := p.BySource, "null"
			if b.XChainTxFees != nil {
				x = *b.XChainTxFees
			}
			out = append(out, fmt.Sprint(p.Period.Format(time.DateOnly), " ", p.TotalBurned, " = ", b.CChainTxFees, " ", b.CChainImportExportFees, " ", x, " ", b.PChainTxFees, " ", b.L1ValidatorFees))
		}
		return out
	}
	// Not all X-Chain history yet: null, and the day with only an X-Chain fee is left out.
	require.Equal(t, []string{"2026-11-28 6130 = 1000 10 null 0 5120", "2026-11-29 58320 = 2000 0 null 0 56320", "2026-12-01 8150 = 3000 0 null 30 5120"}, series(""))

	require.NoError(t, conn.Exec(ctx, `INSERT INTO x_chain_tx_fees (tx_id, block_time, fee) VALUES ('first', '2020-09-22 02:09:05', 1)`))
	server.burnCache = newTTLCache(time.Hour)
	days := []string{
		"2020-09-22 1 = 0 0 1 0 0",
		"2026-11-28 6130 = 1000 10 0 0 5120",
		"2026-11-29 58320 = 2000 0 0 0 56320", // 10 s + 100 s
		"2026-11-30 20 = 0 0 20 0 0",
		"2026-12-01 8150 = 3000 0 0 30 5120",
	}
	require.Equal(t, days, series(""))
	require.Equal(t, days[3:], series("limit=2"))
	require.Equal(t, days[2:4], series("from=2026-11-29&to=2026-11-30"))
	require.Equal(t, []string{"2026-11-22 6130 = 1000 10 0 0 5120", "2026-11-29 66490 = 5000 0 20 30 61440"}, series("granularity=week&limit=2"))
	require.Equal(t, []string{"2026-11-01 64470 = 3000 10 20 0 61440", "2026-12-01 8150 = 3000 0 0 30 5120"}, series("granularity=month&limit=2"))

	var daily []DailyFeeBurn
	get("/api/v1/metrics/fees/daily", &daily)
	require.Equal(t, []DailyFeeBurn{
		{Date: "2026-11-28", TotalFeesBurned: 5120, ActiveValidators: 1},
		{Date: "2026-11-29", TotalFeesBurned: 56320, ActiveValidators: 2},
		{Date: "2026-12-01", TotalFeesBurned: 5120, ActiveValidators: 1},
	}, daily)
	daily = nil
	get("/api/v1/metrics/fees/daily?subnet_id=s2&validators=true&days=365", &daily)
	if time.Since(time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)) < 300*24*time.Hour {
		require.Equal(t, []DailyFeeBurn{{Date: "2026-11-29", TotalFeesBurned: 51200, ActiveValidators: 1,
			Validators: []ValidatorDailyFeeBurn{{ValidationID: "only", NodeID: "n2", FeesBurned: 51200, ActiveSecs: 100}}}}, daily)
	}
	var net NetworkBurnedTotal
	get("/api/v1/metrics/burned/total", &net)
	require.Equal(t, "66560", net.BySource.L1ValidatorFees)
}
