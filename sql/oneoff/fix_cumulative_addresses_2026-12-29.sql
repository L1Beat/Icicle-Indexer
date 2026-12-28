-- One-time repair of cumulative_addresses (chain_id 43114) after the 2026-05-29
-- backfill parked every watermark on a period that was still open. Addresses first
-- seen between the backfill and the end of that hour, day, week or month were never
-- counted in that series, so every later value is too low by a constant.
--
-- Step 1 registers the addresses active on 2026-05-29 (blocks 86618777-86698757).
-- The part of the backfill hour after the backfill ran was never read by the hour
-- indexer. evm_address_first_seen keeps the earliest time per address, so rows that
-- are already right stay as they are.
-- Step 2 recomputes all four series from that registry, from May 2026 up to each
-- watermark. Later periods are left to the indexer, which adds to the last value.
-- Periods that already have a row are kept even with no new address left in them:
-- step 1 can move the only one back to 29 May, and the old row has to be replaced.
--
-- Run with the INDEXER STOPPED, so that it cannot add to an old value meanwhile.
-- Safe to run again.
-- Run with: sed '/^ *--/d' this_file | docker exec -i icicle-clickhouse
--   clickhouse-client --user default --password "$CLICKHOUSE_PASSWORD" --multiquery

INSERT INTO evm_address_first_seen (chain_id, address, first_seen)
SELECT 43114, address, min(block_time)
FROM (
    SELECT from AS address, block_time
    FROM raw_traces
    WHERE chain_id = 43114 AND block_number BETWEEN 86618777 AND 86698757

    UNION ALL

    SELECT assumeNotNull(to) AS address, block_time
    FROM raw_traces
    WHERE chain_id = 43114 AND block_number BETWEEN 86618777 AND 86698757
      AND to IS NOT NULL
)
WHERE address != unhex('0000000000000000000000000000000000000000')
GROUP BY address;

INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
SELECT 43114, 'cumulative_addresses', c.granularity, c.period, c.value
FROM (
    SELECT granularity, period,
        sum(new_count) OVER (PARTITION BY granularity ORDER BY period
            ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS value
    FROM (
        SELECT granularity, period, sum(n) AS new_count
        FROM (
            SELECT p.1 AS granularity, p.2 AS period, count() AS n
            FROM (
                SELECT first_seen
                FROM evm_address_first_seen FINAL
                WHERE chain_id = 43114
            )
            ARRAY JOIN [
                ('hour', toDateTime64(toStartOfHour(first_seen), 3, 'UTC')),
                ('day', toDateTime64(toStartOfDay(first_seen), 3, 'UTC')),
                ('week', toDateTime64(toStartOfWeek(first_seen), 3, 'UTC')),
                ('month', toDateTime64(toStartOfMonth(first_seen), 3, 'UTC'))
            ] AS p
            GROUP BY granularity, period

            UNION ALL

            SELECT toString(granularity) AS granularity, period, 0 AS n
            FROM metrics
            WHERE chain_id = 43114 AND metric_name = 'cumulative_addresses'
        )
        GROUP BY granularity, period
    )
) AS c
INNER JOIN (
    SELECT toString(granularity) AS granularity, last_period
    FROM indexer_watermarks FINAL
    WHERE chain_id = 43114 AND indexer_name = 'evm_metrics/cumulative_addresses'
) AS w ON c.granularity = w.granularity
WHERE c.period >= toDateTime64('2026-05-01 00:00:00', 3, 'UTC')
  AND c.period <= w.last_period;
