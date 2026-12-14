-- Transaction size metrics
-- Parameters: chain_id, first_period, last_period, granularity
--
--   tx_bytes        sum of encoded transaction sizes in bytes (raw_txs.tx_size, the
--                   eth_getRawTransactionByHash length)
--   tx_count_sized  transactions with a known size. Average size = tx_bytes / tx_count_sized.
-- Sizes are recorded from the moment the indexer started storing them, so periods
-- before that have no rows, and the period it started in is partial:
-- tx_count_sized < tx_count tells how much of it is covered.

INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
SELECT
    {chain_id} AS chain_id,
    m.1 AS metric_name,
    '{granularity}' AS granularity,
    period,
    m.2 AS value
FROM (
    SELECT
        toStartOf{granularityCamelCase}(block_time) AS period,
        sum(toUInt64(tx_size)) AS bytes,
        count() AS sized
    FROM raw_txs
    WHERE chain_id = @chain_id
      AND block_time >= @first_period
      AND block_time < @last_period
      AND tx_size > 0
    GROUP BY period
) AS per_period
ARRAY JOIN [('tx_bytes', bytes), ('tx_count_sized', sized)] AS m
ORDER BY period;
