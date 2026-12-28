package evmindexer

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"icicle/pkg/chwrapper"
)

// TestCumulativeDeployersAgainstClickHouse checks that a deployer counts once,
// in the period of its first deployment, at every granularity, and that the
// one-time repair script gives the same values. Set ICICLE_TEST_CLICKHOUSE to
// the address of a throwaway server.
func TestCumulativeDeployersAgainstClickHouse(t *testing.T) {
	addr := os.Getenv("ICICLE_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("ICICLE_TEST_CLICKHOUSE not set")
	}
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	admin, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}})
	must(err)
	defer admin.Close()
	const db = "icicle_deployers_test"
	must(admin.Exec(ctx, "DROP DATABASE IF EXISTS "+db))
	must(admin.Exec(ctx, "CREATE DATABASE "+db))
	defer func() { _ = admin.Exec(ctx, "DROP DATABASE "+db) }()
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Database: db}})
	must(err)
	defer conn.Close()
	must(chwrapper.CreateTables(conn))
	tables, err := os.ReadFile("indexer_tables.sql")
	must(err)
	must(chwrapper.ExecuteSql(conn, string(tables)))

	// Deployer a deploys in every hour below, b and c once and twice.
	at := func(day, hour int) time.Time { return time.Date(2026, 6, day, hour, 30, 0, 0, time.UTC) }
	add := func(from string, when time.Time, callType string, ok bool) {
		t.Helper()
		must(conn.Exec(ctx, `INSERT INTO raw_traces (chain_id, block_time, from, call_type, tx_success)
			SELECT 43114, toDateTime64(?, 3, 'UTC'), unhex(repeat(?, 20)), ?, ?`,
			when.Format("2006-01-02 15:04:05"), from, callType, ok))
	}
	add("aa", at(1, 0), "CREATE", true)
	add("aa", at(1, 2), "CREATE2", true)
	add("bb", at(1, 2), "CREATE", true)
	add("bb", at(1, 2), "CREATE", true)
	add("aa", at(1, 4), "CREATE", true)
	add("aa", at(2, 1), "CREATE", true)
	add("cc", at(2, 1), "CREATE", true)
	add("cc", at(3, 5), "CREATE", true) // a day with no new deployer
	add("dd", at(1, 0), "CALL", true)
	add("ee", at(1, 0), "CREATE", false)

	type row struct {
		when  time.Time
		value uint64
	}
	hour := func(d, h int) time.Time { return time.Date(2026, 6, d, h, 0, 0, 0, time.UTC) }
	want := map[string][]row{
		"hour": {{hour(1, 0), 1}, {hour(1, 2), 2}, {hour(1, 4), 2}, {hour(2, 1), 3}, {hour(3, 5), 3}},
		"day":  {{hour(1, 0), 2}, {hour(2, 0), 3}, {hour(3, 0), 3}},
		// 31 May 2026 is the Sunday that starts the week.
		"week":  {{time.Date(2026, 5, 31, 0, 0, 0, 0, time.UTC), 3}},
		"month": {{hour(1, 0), 3}},
	}
	check := func(step string) {
		t.Helper()
		for g, rows := range want {
			var periods []time.Time
			var values []uint64
			must(conn.QueryRow(ctx, `SELECT groupArray(period), groupArray(value) FROM (
				SELECT period, value FROM (SELECT * FROM metrics FINAL)
				WHERE metric_name = 'cumulative_deployers' AND granularity = ? ORDER BY period)`, g).Scan(&periods, &values))
			if len(periods) != len(rows) {
				t.Errorf("%s %s: periods %v, want %d", step, g, periods, len(rows))
				continue
			}
			for i, r := range rows {
				if !periods[i].Equal(r.when) || values[i] != r.value {
					t.Errorf("%s %s: %v = %d, want %v = %d", step, g, periods[i], values[i], r.when, r.value)
				}
			}
		}
	}

	// The indexer runs a few periods at a time, so split the hours and the days.
	r := &IndexRunner{chainId: 43114, conn: conn, sqlDir: "../../sql"}
	run := func(g string, first, last time.Time) {
		t.Helper()
		var periods []time.Time
		for p := toStartOfPeriod(first, g); !p.After(last); p = nextPeriod(p, g) {
			periods = append(periods, p)
		}
		must(r.runGranularMetric("cumulative_deployers", g, periods))
	}
	run("hour", hour(1, 0), hour(1, 3))
	run("hour", hour(1, 4), hour(2, 2))
	run("hour", hour(2, 3), hour(3, 5))
	run("day", hour(1, 0), hour(1, 0))
	run("day", hour(2, 0), hour(3, 0))
	run("week", hour(1, 0), hour(1, 0))
	run("month", hour(1, 0), hour(1, 0))
	check("indexer")

	// The repair replaces every stored value, fills periods that only the deployers
	// metric has, and adds no row for an open period.
	must(conn.Exec(ctx, `INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
		SELECT chain_id, 'deployers', granularity, period, 1 FROM (SELECT * FROM metrics FINAL) WHERE granularity = 'day'`))
	must(conn.Exec(ctx, `ALTER TABLE metrics DELETE WHERE metric_name = 'cumulative_deployers' AND granularity = 'day'
		AND period = toDateTime64('2026-06-03 00:00:00', 3, 'UTC') SETTINGS mutations_sync = 2`))
	must(conn.Exec(ctx, `INSERT INTO metrics (chain_id, metric_name, granularity, period, value, computed_at)
		SELECT chain_id, metric_name, granularity, period, value + 7, now64(3) FROM (SELECT * FROM metrics FINAL)`))
	add("ff", at(4, 9), "CREATE", true)
	want["week"][0].value, want["month"][0].value = 4, 4
	time.Sleep(5 * time.Millisecond) // the newest computed_at wins
	must(executeSQLFile(conn, "../../sql", filepath.Join("oneoff", "fix_cumulative_deployers_2026-12-29.sql"), nil, nil))
	check("repair")
}
