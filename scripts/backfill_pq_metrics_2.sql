-- One-time backfill for the block_stats and icm_signers metrics, and the starting
-- watermark for tx_size_stats (chain_id 43114).
--
-- Run with the INDEXER STOPPED, after pulling the build that adds them and
-- before starting it:
--   sudo systemctl stop icicle-indexer
--   cd ~/icicle && git pull
--   docker exec -i icicle-clickhouse clickhouse-client --user default \
--     --password "$CLICKHOUSE_PASSWORD" --multiquery < ~/icicle/scripts/backfill_pq_metrics_2.sql
--   go build -o icicle . && sudo systemctl start icicle-indexer
--
-- The indexer must be stopped: icm_signers min/median/max cannot be rolled up
-- from hourly rows, so each granularity reads raw_txs on its own, and a fixed
-- chain head keeps every cutoff and watermark consistent. Only complete periods
-- are written (each stops before the period holding the newest indexed row),
-- and the watermarks park on the last complete period, so the restarted indexer
-- maintains forward. ReplacingMergeTree dedups on re-run.

-- 0. Column the new build writes (idempotent, matches pkg/chwrapper/raw_tables.sql).
ALTER TABLE raw_txs ADD COLUMN IF NOT EXISTS tx_size UInt32 DEFAULT 0;

-- 1. block_stats: block_bytes and block_count, per granularity, from raw_blocks.
INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
SELECT 43114, m.1, 'hour', period, m.2
FROM (
    SELECT toStartOfHour(block_time) AS period, sum(toUInt64(size)) AS bytes, count() AS blocks
    FROM raw_blocks
    WHERE chain_id = 43114 AND block_time < toStartOfHour((SELECT max(block_time) FROM raw_blocks WHERE chain_id = 43114))
    GROUP BY period
) AS per_period
ARRAY JOIN [('block_bytes', bytes), ('block_count', blocks)] AS m
SETTINGS max_threads = 8;

INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
SELECT 43114, m.1, 'day', period, m.2
FROM (
    SELECT toStartOfDay(block_time) AS period, sum(toUInt64(size)) AS bytes, count() AS blocks
    FROM raw_blocks
    WHERE chain_id = 43114 AND block_time < toStartOfDay((SELECT max(block_time) FROM raw_blocks WHERE chain_id = 43114))
    GROUP BY period
) AS per_period
ARRAY JOIN [('block_bytes', bytes), ('block_count', blocks)] AS m
SETTINGS max_threads = 8;

INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
SELECT 43114, m.1, 'week', period, m.2
FROM (
    SELECT toStartOfWeek(block_time) AS period, sum(toUInt64(size)) AS bytes, count() AS blocks
    FROM raw_blocks
    WHERE chain_id = 43114 AND block_time < toStartOfWeek((SELECT max(block_time) FROM raw_blocks WHERE chain_id = 43114))
    GROUP BY period
) AS per_period
ARRAY JOIN [('block_bytes', bytes), ('block_count', blocks)] AS m
SETTINGS max_threads = 8;

INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
SELECT 43114, m.1, 'month', period, m.2
FROM (
    SELECT toStartOfMonth(block_time) AS period, sum(toUInt64(size)) AS bytes, count() AS blocks
    FROM raw_blocks
    WHERE chain_id = 43114 AND block_time < toStartOfMonth((SELECT max(block_time) FROM raw_blocks WHERE chain_id = 43114))
    GROUP BY period
) AS per_period
ARRAY JOIN [('block_bytes', bytes), ('block_count', blocks)] AS m
SETTINGS max_threads = 8;

-- 2. icm_signers: same SQL as sql/evm_metrics/icm_signers.sql, whole history, per granularity.
INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
SELECT
    43114 AS chain_id,
    concat(m.1, '_', grp) AS metric_name,
    'hour' AS granularity,
    period,
    m.2 AS value
FROM (
    SELECT
        toStartOfHour(block_time) AS period,
        if(source_chain IN (
            unhex('0000000000000000000000000000000000000000000000000000000000000000'),
            unhex('ed5f38341e436e5d46e2bb00b45d62ae97d1b050c64bc634ae10626739e35c4b'),
            unhex('0427d4b22a2a78bcddd456742caf91b56badbff985ee19aef14573e7343fd652')
        ), 'primary', 'l1') AS grp,
        count() AS messages,
        min(signers) AS signers_min,
        toUInt64(quantileExactLow(0.5)(signers)) AS signers_median,
        max(signers) AS signers_max
    FROM (
        SELECT
            block_time,
            substring(msg, 7, 32) AS source_chain,
            reinterpretAsUInt32(reverse(substring(msg, 39, 4))) AS payload_len,
            reinterpretAsUInt32(reverse(substring(msg, 43 + payload_len + 4, 4))) AS bitset_len,
            substring(msg, 43 + payload_len + 8, bitset_len) AS bitset,
            toUInt64(arraySum(arrayMap(i -> bitCount(reinterpretAsUInt8(substring(bitset, i, 1))), range(1, length(bitset) + 1)))) AS signers
        FROM (
            SELECT
                block_time,
                -- via hex: casting a FixedString key to String drops its trailing zero bytes
                unhex(arrayStringConcat(arrayMap(k -> hex(k), entry.2))) AS msg
            FROM raw_txs
            ARRAY JOIN access_list AS entry
            WHERE chain_id = 43114
              AND block_time < toStartOfHour((SELECT max(block_time) FROM raw_txs WHERE chain_id = 43114))
              AND success
              AND entry.1 = unhex('0200000000000000000000000000000000000005')
        ) AS predicates
    ) AS decoded
    GROUP BY period, grp
) AS per_group
ARRAY JOIN [
    ('icm_signed_received', messages),
    ('icm_signers_min', signers_min),
    ('icm_signers_median', signers_median),
    ('icm_signers_max', signers_max)
] AS m
ORDER BY period
SETTINGS max_threads = 8;

INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
SELECT
    43114 AS chain_id,
    concat(m.1, '_', grp) AS metric_name,
    'day' AS granularity,
    period,
    m.2 AS value
FROM (
    SELECT
        toStartOfDay(block_time) AS period,
        if(source_chain IN (
            unhex('0000000000000000000000000000000000000000000000000000000000000000'),
            unhex('ed5f38341e436e5d46e2bb00b45d62ae97d1b050c64bc634ae10626739e35c4b'),
            unhex('0427d4b22a2a78bcddd456742caf91b56badbff985ee19aef14573e7343fd652')
        ), 'primary', 'l1') AS grp,
        count() AS messages,
        min(signers) AS signers_min,
        toUInt64(quantileExactLow(0.5)(signers)) AS signers_median,
        max(signers) AS signers_max
    FROM (
        SELECT
            block_time,
            substring(msg, 7, 32) AS source_chain,
            reinterpretAsUInt32(reverse(substring(msg, 39, 4))) AS payload_len,
            reinterpretAsUInt32(reverse(substring(msg, 43 + payload_len + 4, 4))) AS bitset_len,
            substring(msg, 43 + payload_len + 8, bitset_len) AS bitset,
            toUInt64(arraySum(arrayMap(i -> bitCount(reinterpretAsUInt8(substring(bitset, i, 1))), range(1, length(bitset) + 1)))) AS signers
        FROM (
            SELECT
                block_time,
                -- via hex: casting a FixedString key to String drops its trailing zero bytes
                unhex(arrayStringConcat(arrayMap(k -> hex(k), entry.2))) AS msg
            FROM raw_txs
            ARRAY JOIN access_list AS entry
            WHERE chain_id = 43114
              AND block_time < toStartOfDay((SELECT max(block_time) FROM raw_txs WHERE chain_id = 43114))
              AND success
              AND entry.1 = unhex('0200000000000000000000000000000000000005')
        ) AS predicates
    ) AS decoded
    GROUP BY period, grp
) AS per_group
ARRAY JOIN [
    ('icm_signed_received', messages),
    ('icm_signers_min', signers_min),
    ('icm_signers_median', signers_median),
    ('icm_signers_max', signers_max)
] AS m
ORDER BY period
SETTINGS max_threads = 8;

INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
SELECT
    43114 AS chain_id,
    concat(m.1, '_', grp) AS metric_name,
    'week' AS granularity,
    period,
    m.2 AS value
FROM (
    SELECT
        toStartOfWeek(block_time) AS period,
        if(source_chain IN (
            unhex('0000000000000000000000000000000000000000000000000000000000000000'),
            unhex('ed5f38341e436e5d46e2bb00b45d62ae97d1b050c64bc634ae10626739e35c4b'),
            unhex('0427d4b22a2a78bcddd456742caf91b56badbff985ee19aef14573e7343fd652')
        ), 'primary', 'l1') AS grp,
        count() AS messages,
        min(signers) AS signers_min,
        toUInt64(quantileExactLow(0.5)(signers)) AS signers_median,
        max(signers) AS signers_max
    FROM (
        SELECT
            block_time,
            substring(msg, 7, 32) AS source_chain,
            reinterpretAsUInt32(reverse(substring(msg, 39, 4))) AS payload_len,
            reinterpretAsUInt32(reverse(substring(msg, 43 + payload_len + 4, 4))) AS bitset_len,
            substring(msg, 43 + payload_len + 8, bitset_len) AS bitset,
            toUInt64(arraySum(arrayMap(i -> bitCount(reinterpretAsUInt8(substring(bitset, i, 1))), range(1, length(bitset) + 1)))) AS signers
        FROM (
            SELECT
                block_time,
                -- via hex: casting a FixedString key to String drops its trailing zero bytes
                unhex(arrayStringConcat(arrayMap(k -> hex(k), entry.2))) AS msg
            FROM raw_txs
            ARRAY JOIN access_list AS entry
            WHERE chain_id = 43114
              AND block_time < toStartOfWeek((SELECT max(block_time) FROM raw_txs WHERE chain_id = 43114))
              AND success
              AND entry.1 = unhex('0200000000000000000000000000000000000005')
        ) AS predicates
    ) AS decoded
    GROUP BY period, grp
) AS per_group
ARRAY JOIN [
    ('icm_signed_received', messages),
    ('icm_signers_min', signers_min),
    ('icm_signers_median', signers_median),
    ('icm_signers_max', signers_max)
] AS m
ORDER BY period
SETTINGS max_threads = 8;

INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
SELECT
    43114 AS chain_id,
    concat(m.1, '_', grp) AS metric_name,
    'month' AS granularity,
    period,
    m.2 AS value
FROM (
    SELECT
        toStartOfMonth(block_time) AS period,
        if(source_chain IN (
            unhex('0000000000000000000000000000000000000000000000000000000000000000'),
            unhex('ed5f38341e436e5d46e2bb00b45d62ae97d1b050c64bc634ae10626739e35c4b'),
            unhex('0427d4b22a2a78bcddd456742caf91b56badbff985ee19aef14573e7343fd652')
        ), 'primary', 'l1') AS grp,
        count() AS messages,
        min(signers) AS signers_min,
        toUInt64(quantileExactLow(0.5)(signers)) AS signers_median,
        max(signers) AS signers_max
    FROM (
        SELECT
            block_time,
            substring(msg, 7, 32) AS source_chain,
            reinterpretAsUInt32(reverse(substring(msg, 39, 4))) AS payload_len,
            reinterpretAsUInt32(reverse(substring(msg, 43 + payload_len + 4, 4))) AS bitset_len,
            substring(msg, 43 + payload_len + 8, bitset_len) AS bitset,
            toUInt64(arraySum(arrayMap(i -> bitCount(reinterpretAsUInt8(substring(bitset, i, 1))), range(1, length(bitset) + 1)))) AS signers
        FROM (
            SELECT
                block_time,
                -- via hex: casting a FixedString key to String drops its trailing zero bytes
                unhex(arrayStringConcat(arrayMap(k -> hex(k), entry.2))) AS msg
            FROM raw_txs
            ARRAY JOIN access_list AS entry
            WHERE chain_id = 43114
              AND block_time < toStartOfMonth((SELECT max(block_time) FROM raw_txs WHERE chain_id = 43114))
              AND success
              AND entry.1 = unhex('0200000000000000000000000000000000000005')
        ) AS predicates
    ) AS decoded
    GROUP BY period, grp
) AS per_group
ARRAY JOIN [
    ('icm_signed_received', messages),
    ('icm_signers_min', signers_min),
    ('icm_signers_median', signers_median),
    ('icm_signers_max', signers_max)
] AS m
ORDER BY period
SETTINGS max_threads = 8;

-- 3. Park watermarks on the last complete period per granularity.
INSERT INTO indexer_watermarks (chain_id, indexer_name, granularity, last_period, last_block_num)
SELECT 43114, 'evm_metrics/block_stats', 'hour', toStartOfHour((SELECT max(block_time) FROM raw_blocks WHERE chain_id = 43114)) - INTERVAL 1 HOUR, 0;
INSERT INTO indexer_watermarks (chain_id, indexer_name, granularity, last_period, last_block_num)
SELECT 43114, 'evm_metrics/icm_signers', 'hour', toStartOfHour((SELECT max(block_time) FROM raw_txs WHERE chain_id = 43114)) - INTERVAL 1 HOUR, 0;

INSERT INTO indexer_watermarks (chain_id, indexer_name, granularity, last_period, last_block_num)
SELECT 43114, 'evm_metrics/block_stats', 'day', toStartOfDay((SELECT max(block_time) FROM raw_blocks WHERE chain_id = 43114)) - INTERVAL 1 DAY, 0;
INSERT INTO indexer_watermarks (chain_id, indexer_name, granularity, last_period, last_block_num)
SELECT 43114, 'evm_metrics/icm_signers', 'day', toStartOfDay((SELECT max(block_time) FROM raw_txs WHERE chain_id = 43114)) - INTERVAL 1 DAY, 0;

INSERT INTO indexer_watermarks (chain_id, indexer_name, granularity, last_period, last_block_num)
SELECT 43114, 'evm_metrics/block_stats', 'week', toStartOfWeek((SELECT max(block_time) FROM raw_blocks WHERE chain_id = 43114)) - INTERVAL 1 WEEK, 0;
INSERT INTO indexer_watermarks (chain_id, indexer_name, granularity, last_period, last_block_num)
SELECT 43114, 'evm_metrics/icm_signers', 'week', toStartOfWeek((SELECT max(block_time) FROM raw_txs WHERE chain_id = 43114)) - INTERVAL 1 WEEK, 0;

INSERT INTO indexer_watermarks (chain_id, indexer_name, granularity, last_period, last_block_num)
SELECT 43114, 'evm_metrics/block_stats', 'month', toStartOfMonth((SELECT max(block_time) FROM raw_blocks WHERE chain_id = 43114)) - INTERVAL 1 MONTH, 0;
INSERT INTO indexer_watermarks (chain_id, indexer_name, granularity, last_period, last_block_num)
SELECT 43114, 'evm_metrics/icm_signers', 'month', toStartOfMonth((SELECT max(block_time) FROM raw_txs WHERE chain_id = 43114)) - INTERVAL 1 MONTH, 0;

-- 4. tx_size_stats: sizes are only stored from the restart on, so there is no
--    history to fill. Park its watermarks on the period before the current one so
--    the indexer starts with the period the restart falls in (partly covered,
--    see tx_count_sized) instead of crawling empty periods from epoch.
INSERT INTO indexer_watermarks (chain_id, indexer_name, granularity, last_period, last_block_num)
SELECT 43114, 'evm_metrics/tx_size_stats', 'hour', toStartOfHour((SELECT max(block_time) FROM raw_txs WHERE chain_id = 43114)) - INTERVAL 1 HOUR, 0;
INSERT INTO indexer_watermarks (chain_id, indexer_name, granularity, last_period, last_block_num)
SELECT 43114, 'evm_metrics/tx_size_stats', 'day', toStartOfDay((SELECT max(block_time) FROM raw_txs WHERE chain_id = 43114)) - INTERVAL 1 DAY, 0;
INSERT INTO indexer_watermarks (chain_id, indexer_name, granularity, last_period, last_block_num)
SELECT 43114, 'evm_metrics/tx_size_stats', 'week', toStartOfWeek((SELECT max(block_time) FROM raw_txs WHERE chain_id = 43114)) - INTERVAL 1 WEEK, 0;
INSERT INTO indexer_watermarks (chain_id, indexer_name, granularity, last_period, last_block_num)
SELECT 43114, 'evm_metrics/tx_size_stats', 'month', toStartOfMonth((SELECT max(block_time) FROM raw_txs WHERE chain_id = 43114)) - INTERVAL 1 MONTH, 0;
