-- One-time backfill for the exposed_eoas and gas_limit_stats metrics (chain_id 43114).
--
-- Run with the INDEXER STOPPED (after deploying the build that adds the two
-- metric files), piped into clickhouse-client:
--   sudo systemctl stop icicle-indexer
--   docker exec -i icicle-clickhouse clickhouse-client --user default \
--     --password "$CLICKHOUSE_PASSWORD" --multiquery < ~/icicle/scripts/backfill_pq_metrics.sql
--   sudo systemctl start icicle-indexer
--
-- It (1) creates the first-send registry, (2) fills it from all raw_txs history,
-- (3) computes both metrics for every granularity in one pass each, and (4) parks
-- the watermarks so the restarted indexer only maintains forward instead of
-- crawling 6 periods per cycle from epoch.
--
-- Only COMPLETE periods are backfilled: each granularity stops before the period
-- that holds the newest indexed tx. Parking a watermark on a still-open period
-- would skip the rest of it forever (the cumulative_addresses offset bug of
-- 2026-05-29). The indexer computes the open period itself once it completes.
-- ReplacingMergeTree dedups on re-run, so the script is safe to repeat.

-- 1. Registry table (idempotent, matches pkg/evmindexer/indexer_tables.sql).
CREATE TABLE IF NOT EXISTS evm_sender_first_seen (
    chain_id UInt32,
    address FixedString(20),
    first_seen SimpleAggregateFunction(min, DateTime64(3, 'UTC'))
) ENGINE = AggregatingMergeTree()
ORDER BY (chain_id, address);

-- 2. First send of every address that ever sent a top-level tx.
INSERT INTO evm_sender_first_seen (chain_id, address, first_seen)
SELECT 43114 AS chain_id, from AS address, min(block_time) AS first_seen
FROM raw_txs
WHERE chain_id = 43114
GROUP BY address
SETTINGS max_threads = 8, max_bytes_before_external_group_by = 4000000000;

-- 3a. exposed_eoas: running total of first sends, per granularity. The cutoff is
--     the newest first send in the registry, not a fresh read of the chain head:
--     txs indexed after step 2 are not in the registry yet, so a period is only
--     complete here if it ends before the newest first send step 2 saw.
INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
SELECT 43114, 'exposed_eoas', 'hour', period,
       sum(new_count) OVER (ORDER BY period ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)
FROM (
    SELECT toStartOfHour(first_seen) AS period, count() AS new_count
    FROM (SELECT first_seen FROM evm_sender_first_seen FINAL WHERE chain_id = 43114) AS registry
    WHERE first_seen < toStartOfHour((SELECT max(first_seen) FROM evm_sender_first_seen WHERE chain_id = 43114))
    GROUP BY period
)
ORDER BY period;

INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
SELECT 43114, 'exposed_eoas', 'day', period,
       sum(new_count) OVER (ORDER BY period ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)
FROM (
    SELECT toStartOfDay(first_seen) AS period, count() AS new_count
    FROM (SELECT first_seen FROM evm_sender_first_seen FINAL WHERE chain_id = 43114) AS registry
    WHERE first_seen < toStartOfDay((SELECT max(first_seen) FROM evm_sender_first_seen WHERE chain_id = 43114))
    GROUP BY period
)
ORDER BY period;

INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
SELECT 43114, 'exposed_eoas', 'week', period,
       sum(new_count) OVER (ORDER BY period ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)
FROM (
    SELECT toStartOfWeek(first_seen) AS period, count() AS new_count
    FROM (SELECT first_seen FROM evm_sender_first_seen FINAL WHERE chain_id = 43114) AS registry
    WHERE first_seen < toStartOfWeek((SELECT max(first_seen) FROM evm_sender_first_seen WHERE chain_id = 43114))
    GROUP BY period
)
ORDER BY period;

INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
SELECT 43114, 'exposed_eoas', 'month', period,
       sum(new_count) OVER (ORDER BY period ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)
FROM (
    SELECT toStartOfMonth(first_seen) AS period, count() AS new_count
    FROM (SELECT first_seen FROM evm_sender_first_seen FINAL WHERE chain_id = 43114) AS registry
    WHERE first_seen < toStartOfMonth((SELECT max(first_seen) FROM evm_sender_first_seen WHERE chain_id = 43114))
    GROUP BY period
)
ORDER BY period;

-- 3b. gas_limit_stats: same SQL as sql/evm_metrics/gas_limit_stats.sql. One raw_txs
--     scan at hour level, then day/week/month rolled up from the hourly rows (every
--     series is an additive sum or count, so the rollup is exact). The rollup
--     bound comes from the hourly rows just written, not from a fresh read of the
--     chain head, so a period is only rolled up once all its hours are in.
INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
SELECT 43114, m.1, 'hour', period, m.2
FROM (
    SELECT
        toStartOfHour(block_time) AS period,
        sum(toUInt64(gas_limit)) AS gl,
        sumIf(toUInt64(gas_limit), is_call) AS glc,
        sumIf(toUInt64(gas_used), is_call) AS guc,
        countIf(is_call) AS txc,
        countIf(is_half) AS h,
        countIf(is_half AND is_call) AS hc,
        sumIf(toUInt64(gas_limit), is_short) AS gls,
        sumIf(toUInt64(gas_used), is_short) AS gus,
        countIf(is_short) AS txs_short
    FROM (
        SELECT block_time, gas_limit, gas_used, notEmpty(input) AS is_call,
            length(input) BETWEEN 1 AND 68 AS is_short,
               toUInt64(gas_used) * 2 >= toUInt64(gas_limit)
                   AND toUInt64(gas_used) * 2 <= toUInt64(gas_limit) + 1 AS is_half
        FROM raw_txs
        WHERE chain_id = 43114
          AND block_time < toStartOfHour((SELECT max(block_time) FROM raw_txs WHERE chain_id = 43114))
    ) AS txs
    GROUP BY period
) AS per_period
ARRAY JOIN [('gas_limit', gl), ('gas_limit_calls', glc), ('gas_used_calls', guc),
            ('tx_count_calls', txc), ('half_limit_txs', h), ('half_limit_calls', hc),
    ('gas_limit_short_calls', gls), ('gas_used_short_calls', gus), ('tx_count_short_calls', txs_short)] AS m
SETTINGS max_threads = 8;

INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
SELECT 43114, metric_name, 'day', toStartOfDay(period) AS p, sum(value)
FROM (
    SELECT metric_name, period, value FROM metrics FINAL
    WHERE chain_id = 43114 AND granularity = 'hour'
      AND metric_name IN ('gas_limit', 'gas_limit_calls', 'gas_used_calls', 'tx_count_calls', 'half_limit_txs', 'half_limit_calls',
                          'gas_limit_short_calls', 'gas_used_short_calls', 'tx_count_short_calls')
) AS hourly
WHERE period < toStartOfDay((SELECT max(period) + INTERVAL 1 HOUR FROM metrics WHERE chain_id = 43114 AND metric_name = 'gas_limit' AND granularity = 'hour'))
GROUP BY metric_name, p;

INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
SELECT 43114, metric_name, 'week', toStartOfWeek(period) AS p, sum(value)
FROM (
    SELECT metric_name, period, value FROM metrics FINAL
    WHERE chain_id = 43114 AND granularity = 'hour'
      AND metric_name IN ('gas_limit', 'gas_limit_calls', 'gas_used_calls', 'tx_count_calls', 'half_limit_txs', 'half_limit_calls',
                          'gas_limit_short_calls', 'gas_used_short_calls', 'tx_count_short_calls')
) AS hourly
WHERE period < toStartOfWeek((SELECT max(period) + INTERVAL 1 HOUR FROM metrics WHERE chain_id = 43114 AND metric_name = 'gas_limit' AND granularity = 'hour'))
GROUP BY metric_name, p;

INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
SELECT 43114, metric_name, 'month', toStartOfMonth(period) AS p, sum(value)
FROM (
    SELECT metric_name, period, value FROM metrics FINAL
    WHERE chain_id = 43114 AND granularity = 'hour'
      AND metric_name IN ('gas_limit', 'gas_limit_calls', 'gas_used_calls', 'tx_count_calls', 'half_limit_txs', 'half_limit_calls',
                          'gas_limit_short_calls', 'gas_used_short_calls', 'tx_count_short_calls')
) AS hourly
WHERE period < toStartOfMonth((SELECT max(period) + INTERVAL 1 HOUR FROM metrics WHERE chain_id = 43114 AND metric_name = 'gas_limit' AND granularity = 'hour'))
GROUP BY metric_name, p;

-- 4. Park watermarks at the last backfilled (complete) period per granularity.
--    Watermarks are keyed by metric FILE name, so gas_limit_stats parks on its
--    gas_limit series.
INSERT INTO indexer_watermarks (chain_id, indexer_name, granularity, last_period, last_block_num)
SELECT 43114, 'evm_metrics/exposed_eoas', granularity, max(period), 0
FROM metrics
WHERE chain_id = 43114 AND metric_name = 'exposed_eoas'
GROUP BY granularity;

INSERT INTO indexer_watermarks (chain_id, indexer_name, granularity, last_period, last_block_num)
SELECT 43114, 'evm_metrics/gas_limit_stats', granularity, max(period), 0
FROM metrics
WHERE chain_id = 43114 AND metric_name = 'gas_limit'
GROUP BY granularity;
