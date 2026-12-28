-- Cumulative deployers metric - total unique deployers up to each period
-- Parameters: chain_id, first_period, last_period, granularity
-- Strategy: one scan of all history up to last_period finds each deployer's first
-- deployment and the periods of our range it deployed in. A deployer is new only in
-- the period of its first deployment. Those from before our range are the baseline.

INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
WITH
deployers AS (
    SELECT
        min(block_time) as first_time,
        groupUniqArrayIf(
            toDateTime64(toStartOf{granularityCamelCase}(block_time), 3, 'UTC'),
            block_time >= @first_period
        ) as active_periods
    FROM raw_traces
    WHERE chain_id = @chain_id
      AND block_time < @last_period
      AND call_type IN ('CREATE', 'CREATE2', 'CREATE3')
      AND tx_success = true
      AND from != unhex('0000000000000000000000000000000000000000')
    GROUP BY from
),
-- Period 0 holds the baseline. A period whose deployers are all known still gets a row.
new_per_period AS (
    SELECT
        arrayJoin(if(
            first_time < @first_period,
            arrayPushBack(active_periods, toDateTime64(0, 3, 'UTC')),
            active_periods
        )) as period,
        countIf(period = toDateTime64(0, 3, 'UTC')
            OR period = toDateTime64(toStartOf{granularityCamelCase}(first_time), 3, 'UTC')) as new_count
    FROM deployers
    GROUP BY period
)
SELECT
    {chain_id} as chain_id,
    'cumulative_deployers' as metric_name,
    '{granularity}' as granularity,
    period,
    value
FROM (
    SELECT
        period,
        sum(new_count) OVER (ORDER BY period ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) as value
    FROM new_per_period
)
WHERE period >= @first_period
ORDER BY period;
