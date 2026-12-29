-- One-time cleanup of guessed times on P-Chain data from before Banff (18 October
-- 2022, last block 2716218). Those blocks carry no time and the indexer stored a
-- guess: 2020-09-21 plus 2 seconds per block, up to two years too early.
--
-- First run: icicle pchain-refetch --from 1 --to 2716218
-- It stores the same transactions again with the chain's own time, read from the
-- node. (Not possible in SQL alone: whether an AdvanceTime proposal was committed
-- is only in the blocks.) block_time is the version column of p_chain_txs, which
-- ClickHouse can't update, so the guessed rows stay until this script deletes
-- them, and only where the refetched row exists.
--
-- Then it corrects the copies of those times in p_chain_tx_fees and subnets.
-- subnet_chains needs nothing: the validator cycle rebuilds it every hour.
--
-- The indexer can keep running. Safe to run again.
-- Run with: sed '/^ *--/d' this_file | docker exec -i icicle-clickhouse
--   clickhouse-client --user default --password "$CLICKHOUSE_PASSWORD" --multiquery

DELETE FROM p_chain_txs
WHERE p_chain_id = 0 AND block_number <= 2716218
  AND block_time = toDateTime64('2020-09-21 00:00:00', 3, 'UTC') + toIntervalSecond(block_number * 2)
  AND tx_id IN (
    SELECT tx_id FROM p_chain_txs
    WHERE p_chain_id = 0 AND block_number <= 2716218
      AND block_time != toDateTime64('2020-09-21 00:00:00', 3, 'UTC') + toIntervalSecond(block_number * 2));

INSERT INTO p_chain_tx_fees (p_chain_id, block_number, block_time, tx_id, tx_type, fee, backfilled)
SELECT f.p_chain_id, f.block_number, t.block_time, f.tx_id, f.tx_type, f.fee, 1
FROM (SELECT * FROM p_chain_tx_fees FINAL WHERE p_chain_id = 0 AND block_number <= 2716218) AS f
INNER JOIN (
    SELECT tx_id, block_time FROM p_chain_txs FINAL WHERE p_chain_id = 0 AND block_number <= 2716218
) AS t ON f.tx_id = t.tx_id
WHERE f.block_time != t.block_time;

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
