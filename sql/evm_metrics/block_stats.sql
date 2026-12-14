-- Block size metrics
-- Parameters: chain_id, first_period, last_period, granularity
--
--   block_bytes   sum of block sizes in bytes (the RPC block `size`: the RLP-encoded
--                 block, header and transactions)
--   block_count   blocks in the period. Average block size = block_bytes / block_count.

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
        sum(toUInt64(size)) AS bytes,
        count() AS blocks
    FROM raw_blocks
    WHERE chain_id = @chain_id
      AND block_time >= @first_period
      AND block_time < @last_period
    GROUP BY period
) AS per_period
ARRAY JOIN [('block_bytes', bytes), ('block_count', blocks)] AS m
ORDER BY period;
