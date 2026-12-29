-- One-time correction of block_time for P-Chain transactions from before Banff
-- (18 October 2022, last block 2716218). Those blocks carry no time and the indexer
-- stored a guess: 2020-09-21 plus 2 seconds per block, up to two years too early.
-- The chain kept its own clock, moved by AdvanceTime transactions, so each row gets
-- the time of the last one at or below its block. Block 1 is the first of them.
--
-- block_time is the version column of p_chain_txs, which ClickHouse can't update.
-- So the rows are written again with the right time, then the guessed ones are
-- deleted, and only where the corrected row exists. subnet_chains needs nothing:
-- the validator cycle rebuilds it from p_chain_txs every hour.
--
-- The indexer can keep running. Safe to run again: it only touches guessed times.
-- Run with: sed '/^ *--/d' this_file | docker exec -i icicle-clickhouse
--   clickhouse-client --user default --password "$CLICKHOUSE_PASSWORD" --multiquery

INSERT INTO p_chain_txs (tx_id, tx_type, block_number, block_time, p_chain_id, tx_data)
SELECT t.tx_id, t.tx_type, t.block_number, toDateTime64(a.chain_time, 3, 'UTC'), t.p_chain_id, t.tx_data
FROM (
    SELECT tx_id, tx_type, block_number, p_chain_id, tx_data
    FROM p_chain_txs
    WHERE p_chain_id = 0 AND block_number <= 2716218
      AND block_time = toDateTime64('2020-09-21 00:00:00', 3, 'UTC') + toIntervalSecond(block_number * 2)
) AS t
ASOF INNER JOIN (
    SELECT p_chain_id, block_number, toUInt32OrZero(toString(tx_data.time)) AS chain_time
    FROM p_chain_txs
    WHERE p_chain_id = 0 AND block_number <= 2716218 AND tx_type = 'AdvanceTime'
) AS a ON t.p_chain_id = a.p_chain_id AND t.block_number >= a.block_number
WHERE a.chain_time > 0
SETTINGS max_execution_time = 7200, max_threads = 8, max_memory_usage = 20000000000;

DELETE FROM p_chain_txs
WHERE p_chain_id = 0 AND block_number <= 2716218
  AND block_time = toDateTime64('2020-09-21 00:00:00', 3, 'UTC') + toIntervalSecond(block_number * 2)
  AND tx_id IN (
    SELECT tx_id FROM p_chain_txs
    WHERE p_chain_id = 0 AND block_number <= 2716218
      AND block_time != toDateTime64('2020-09-21 00:00:00', 3, 'UTC') + toIntervalSecond(block_number * 2));

INSERT INTO subnets (subnet_id, created_block, created_time, subnet_type, chain_id, converted_block, converted_time,
    validator_manager_address, validator_manager_owner, p_chain_id, last_updated)
SELECT s.subnet_id, s.created_block, b.block_time, s.subnet_type, s.chain_id, s.converted_block, s.converted_time,
    s.validator_manager_address, s.validator_manager_owner, s.p_chain_id, now64(3)
FROM (SELECT * FROM subnets FINAL) AS s
INNER JOIN (
    SELECT p_chain_id, block_number, max(block_time) AS block_time
    FROM p_chain_txs
    WHERE p_chain_id = 0 AND block_number <= 2716218
    GROUP BY p_chain_id, block_number
) AS b ON s.p_chain_id = b.p_chain_id AND s.created_block = b.block_number
WHERE s.subnet_type != 'primary' AND s.created_time != b.block_time;
