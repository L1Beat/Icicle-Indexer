-- Exposed EOAs metric - cumulative count of addresses that have ever sent a transaction
-- Parameters: chain_id, first_period, last_period, granularity
--
-- Sending a transaction publishes the sender's public key (it is recoverable from
-- the signature), so every address that has ever been the `from` of a top-level
-- transaction is "exposed". Failed transactions count: they are signed too. Only
-- EOAs can sign, so every sender is an EOA (EIP-7702-delegated accounts included).
--
-- Same incremental strategy as cumulative_addresses (see that file for the memory
-- notes): keep the earliest send per address in evm_sender_first_seen via a
-- min-merge, count senders whose global first send falls in each period, and add
-- the running sum to the prior cumulative value stored in `metrics`.

-- Step 1: register/refresh the first send of every address that sent in this window.
INSERT INTO evm_sender_first_seen (chain_id, address, first_seen)
SELECT
    @chain_id AS chain_id,
    from AS address,
    min(block_time) AS first_seen
FROM raw_txs
WHERE chain_id = @chain_id
  AND block_time >= @first_period
  AND block_time < @last_period
GROUP BY address
SETTINGS max_bytes_before_external_group_by = 2000000000;

-- Step 2: count genuinely-new senders per period and accumulate.
INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
WITH
new_per_period AS (
    SELECT
        toStartOf{granularityCamelCase}(first_seen) AS period,
        count() AS new_count
    FROM (
        SELECT first_seen
        FROM evm_sender_first_seen FINAL
        WHERE chain_id = @chain_id
    ) AS registry
    WHERE first_seen >= @first_period
      AND first_seen < @last_period
    GROUP BY period
),
baseline AS (
    SELECT toUInt64(0) AS prev_cumulative
    UNION ALL
    (
        SELECT value AS prev_cumulative
        FROM metrics FINAL
        WHERE chain_id = @chain_id
          AND metric_name = 'exposed_eoas'
          AND granularity = '{granularity}'
          AND period < @first_period
        ORDER BY period DESC
        LIMIT 1
    )
)
SELECT
    {chain_id} AS chain_id,
    'exposed_eoas' AS metric_name,
    '{granularity}' AS granularity,
    period,
    (SELECT max(prev_cumulative) FROM baseline)
        + sum(new_count) OVER (ORDER BY period ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS value
FROM new_per_period
ORDER BY period;
