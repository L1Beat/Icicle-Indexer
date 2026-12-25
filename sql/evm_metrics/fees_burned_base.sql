-- Base-fee portion of the transaction fee burned per period
-- gas_used * base_fee_per_gas; the rest (gas_price - base_fee) is the priority tip
-- Since Helicon the header base fee can exceed the price charged, so it is capped
-- at gas_price. The executed base fee is not indexed, so this stays an upper bound
-- Stored in nAVAX (1 nAVAX = 1e9 wei) to stay inside UInt64; wei = value * 1e9
-- UInt256 sum + intDiv avoids overflow and floating-point rounding
-- Parameters: chain_id, first_period, last_period, granularity
INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
SELECT
    {chain_id} as chain_id,
    'fees_burned_base' as metric_name,
    '{granularity}' as granularity,
    toStartOf{granularityCamelCase}(block_time) as period,
    toUInt64(intDiv(sum(toUInt256(gas_used) * toUInt256(least(base_fee_per_gas, gas_price))), 1000000000)) as value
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
