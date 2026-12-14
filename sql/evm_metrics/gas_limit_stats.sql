-- Gas-limit utilisation metrics - one raw_txs scan, nine series per period
-- Parameters: chain_id, first_period, last_period, granularity
--
-- Series (all exact integer sums or counts, so ratios are left to the reader):
--   gas_limit         sum(gas_limit) over all txs. Padding = gas_limit / gas_used.
--   gas_limit_calls   sum(gas_limit) over txs with calldata (contract calls).
--   gas_used_calls    sum(gas_used) over txs with calldata.
--   tx_count_calls    txs with calldata. Plain transfers = tx_count - tx_count_calls.
--   half_limit_txs    txs charged exactly half their gas limit (gas_used = gas_limit / 2,
--                     rounded either way), the minimum charge since Helicon.
--   half_limit_calls  the same, contract calls only.
--   gas_limit_short_calls / gas_used_short_calls / tx_count_short_calls
--                     the same sums for calldata of 1-68 bytes: a selector plus up to
--                     two words, i.e. ERC-20-style transfer/approve calls.
-- Before Helicon a half-limit charge only happens by coincidence, so the
-- half_limit series are only meaningful from Helicon onwards.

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
        SELECT
            block_time,
            gas_limit,
            gas_used,
            notEmpty(input) AS is_call,
            length(input) BETWEEN 1 AND 68 AS is_short,
            toUInt64(gas_used) * 2 >= toUInt64(gas_limit)
                AND toUInt64(gas_used) * 2 <= toUInt64(gas_limit) + 1 AS is_half
        FROM raw_txs
        WHERE chain_id = @chain_id
          AND block_time >= @first_period
          AND block_time < @last_period
    ) AS txs
    GROUP BY period
) AS per_period
ARRAY JOIN [
    ('gas_limit', gl),
    ('gas_limit_calls', glc),
    ('gas_used_calls', guc),
    ('tx_count_calls', txc),
    ('half_limit_txs', h),
    ('half_limit_calls', hc),
    ('gas_limit_short_calls', gls),
    ('gas_used_short_calls', gus),
    ('tx_count_short_calls', txs_short)
] AS m
ORDER BY period;
