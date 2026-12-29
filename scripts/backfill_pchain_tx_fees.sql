-- Fills p_chain_tx_fees from every P-Chain transaction already in p_chain_txs.
-- Start the new indexer first: it creates the table and the view that adds new
-- transactions, so nothing falls between the two. Safe to run again, and the
-- indexer can keep running: a row written twice collapses into one.
--
-- Before Banff (October 2022) blocks carry no time, and p_chain_txs used to hold an
-- estimate (2020-09-21 plus 2 seconds per block) that is up to two years off. The
-- indexer no longer guesses, sql/oneoff/fix_pchain_block_times_2026-12-30.sql fixed
-- the stored rows, and this correction only matters for a table without that fix.
-- The chain's clock was set by AdvanceTime transactions, so those rows take the
-- time of the last one. Before the first one the clock stood at genesis.
INSERT INTO p_chain_tx_fees (p_chain_id, block_number, block_time, tx_id, tx_type, fee, backfilled)
SELECT
    t.p_chain_id, t.block_number,
    if(t.block_time = toDateTime64('2020-09-21 00:00:00', 3, 'UTC') + toIntervalSecond(t.block_number * 2),
        toDateTime64(greatest(a.chain_time, 1599696000), 3, 'UTC'), t.block_time) AS block_time,
    t.tx_id, t.tx_type, toUInt64(t.net) AS fee, 1 AS backfilled
FROM (
    SELECT p_chain_id, block_number, block_time, tx_id, tx_type,
        arraySum(x -> if(x.assetID = 'FvwEAhmxKfeiG8SnEvq42hc6whRyY3EFYAvebMqDNDGCgxN5Z', toInt64(x.input.amount + x.input.input.amount), 0),
            JSONExtract(ifNull(toJSONString(tx_data.inputs), ''), 'Array(Tuple(assetID String, input Tuple(amount UInt64, input Tuple(amount UInt64))))'))
        + arraySum(x -> if(x.assetID = 'FvwEAhmxKfeiG8SnEvq42hc6whRyY3EFYAvebMqDNDGCgxN5Z', toInt64(x.input.amount + x.input.input.amount), 0),
            JSONExtract(ifNull(toJSONString(tx_data.importedInputs), ''), 'Array(Tuple(assetID String, input Tuple(amount UInt64, input Tuple(amount UInt64))))'))
        - arraySum(x -> if(x.assetID = 'FvwEAhmxKfeiG8SnEvq42hc6whRyY3EFYAvebMqDNDGCgxN5Z', toInt64(x.output.amount + x.output.output.amount), 0),
            JSONExtract(ifNull(toJSONString(tx_data.outputs), ''), 'Array(Tuple(assetID String, output Tuple(amount UInt64, output Tuple(amount UInt64))))'))
        - arraySum(x -> if(x.assetID = 'FvwEAhmxKfeiG8SnEvq42hc6whRyY3EFYAvebMqDNDGCgxN5Z', toInt64(x.output.amount + x.output.output.amount), 0),
            JSONExtract(ifNull(toJSONString(tx_data.exportedOutputs), ''), 'Array(Tuple(assetID String, output Tuple(amount UInt64, output Tuple(amount UInt64))))'))
        - arraySum(x -> if(x.assetID = 'FvwEAhmxKfeiG8SnEvq42hc6whRyY3EFYAvebMqDNDGCgxN5Z', toInt64(x.output.amount + x.output.output.amount), 0),
            JSONExtract(ifNull(toJSONString(tx_data.stake), ''), 'Array(Tuple(assetID String, output Tuple(amount UInt64, output Tuple(amount UInt64))))'))
        - if(tx_type IN ('RegisterL1Validator', 'IncreaseL1ValidatorBalance'), toInt64OrZero(toString(tx_data.balance)), 0)
        - if(tx_type = 'ConvertSubnetToL1', arraySum(v -> toInt64(v.balance),
            JSONExtract(ifNull(toJSONString(tx_data.validators), ''), 'Array(Tuple(balance UInt64))')), 0) AS net
    FROM p_chain_txs
    WHERE tx_type NOT IN ('RewardValidator', 'AdvanceTime')
) AS t
ASOF LEFT JOIN (
    SELECT p_chain_id, block_number, toUInt32OrZero(toString(tx_data.time)) AS chain_time
    FROM p_chain_txs
    WHERE tx_type = 'AdvanceTime'
) AS a ON t.p_chain_id = a.p_chain_id AND t.block_number >= a.block_number
WHERE t.net > 0
SETTINGS max_execution_time = 7200, max_threads = 8, max_memory_usage = 20000000000;
