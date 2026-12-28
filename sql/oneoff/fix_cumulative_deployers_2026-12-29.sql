-- One-time recompute of cumulative_deployers history (chain_id 43114). The old SQL
-- counted every deployer active in a period as new, even one that had deployed
-- before, so each value was too high by the number of repeat deployers. It also
-- wrote no row for a period when all its deployers appeared earlier in the same run.
--
-- One scan of raw_traces finds each deployer's first deployment. Every period that
-- has a row in cumulative_deployers or deployers gets a value: the deployers metric
-- covers every closed period with a deployment, so its rows show the missing ones.
--
-- Run AFTER deploying the new cumulative_deployers.sql and restarting the indexer,
-- otherwise the indexer writes new rows with the old rule. The indexer can keep
-- running: it counts from raw_traces, not from the stored values. Safe to run again.
-- Run with: sed '/^ *--/d' this_file | docker exec -i icicle-clickhouse
--   clickhouse-client --user default --password "$CLICKHOUSE_PASSWORD" --multiquery

INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
SELECT 43114, 'cumulative_deployers', granularity, period, value
FROM (
    SELECT granularity, period, has_row,
        sum(new_count) OVER (PARTITION BY granularity ORDER BY period
            ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS value
    FROM (
        SELECT granularity, period, sum(n) AS new_count, max(stored) AS has_row
        FROM (
            SELECT p.1 AS granularity, p.2 AS period, count() AS n, 0 AS stored
            FROM (
                SELECT min(block_time) AS first_time
                FROM raw_traces
                WHERE chain_id = 43114
                  AND call_type IN ('CREATE', 'CREATE2', 'CREATE3')
                  AND tx_success = true
                  AND from != unhex('0000000000000000000000000000000000000000')
                GROUP BY from
            )
            ARRAY JOIN [
                ('hour', toDateTime64(toStartOfHour(first_time), 3, 'UTC')),
                ('day', toDateTime64(toStartOfDay(first_time), 3, 'UTC')),
                ('week', toDateTime64(toStartOfWeek(first_time), 3, 'UTC')),
                ('month', toDateTime64(toStartOfMonth(first_time), 3, 'UTC'))
            ] AS p
            GROUP BY granularity, period

            UNION ALL

            SELECT DISTINCT toString(granularity) AS granularity, period, 0 AS n, 1 AS stored
            FROM metrics
            WHERE chain_id = 43114 AND metric_name IN ('cumulative_deployers', 'deployers')
        )
        GROUP BY granularity, period
    )
)
WHERE has_row = 1
SETTINGS max_execution_time = 3600;
