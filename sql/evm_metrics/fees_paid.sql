-- Fees paid metric
-- Parameters: chain_id, first_period, last_period, granularity

INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
SELECT
    {chain_id} as chain_id,
    'fees_paid' as metric_name,
    '{granularity}' as granularity,
    toStartOf{granularityCamelCase}(block_time) as period,
    sum(toUInt64(gas_used) * toUInt64(gas_price)) as value
FROM (
    -- raw_tx_gas_prices overrides prices stored too high after Helicon
    SELECT t.block_time AS block_time, t.gas_used AS gas_used, t.base_fee_per_gas AS base_fee_per_gas,
        if(c.charged > 0, c.charged, t.gas_price) AS gas_price
    FROM raw_txs AS t
    LEFT ANY JOIN (
        SELECT hash, gas_price AS charged
        FROM raw_tx_gas_prices
        WHERE chain_id = @chain_id
          AND block_time >= @first_period
          AND block_time < @last_period
    ) AS c ON t.hash = c.hash
    WHERE t.chain_id = @chain_id
      AND t.block_time >= @first_period
      AND t.block_time < @last_period
) AS txs
GROUP BY period
ORDER BY period;
