-- Native Token Balance Tracking (AVAX, ETH, etc.)
-- Stage 1: native_balance_changes table (stores diffs per block range)
-- Stage 2: native_balances view (aggregates all diffs)

-- ========================================================================
-- STAGE 1: CREATE BALANCE CHANGES TABLE
-- ========================================================================

CREATE TABLE IF NOT EXISTS native_balance_changes (
    chain_id UInt32,
    wallet FixedString(20),
    from_block UInt32,
    to_block UInt32,
    deposits UInt256,      -- incoming value from traces
    withdrawals UInt256,   -- outgoing value from traces
    gas_spent UInt256,     -- gas fees paid (only for tx senders)
    atomic_in UInt256 DEFAULT 0,   -- C-Chain atomic imports from P/X, in wei
    atomic_out UInt256 DEFAULT 0,  -- C-Chain atomic exports to P/X, in wei, fee included
    computed_at DateTime64(3, 'UTC') DEFAULT now64(3)
) ENGINE = ReplacingMergeTree(computed_at)
ORDER BY (chain_id, wallet, from_block, to_block);

-- Atomic columns were added 2026-12-10. Rows written before read 0 until
-- atomic-backfill --apply sets them.
ALTER TABLE native_balance_changes ADD COLUMN IF NOT EXISTS atomic_in UInt256 DEFAULT 0 AFTER gas_spent;
ALTER TABLE native_balance_changes ADD COLUMN IF NOT EXISTS atomic_out UInt256 DEFAULT 0 AFTER atomic_in;

-- ========================================================================
-- STAGE 2: CREATE BALANCE VIEW
-- ========================================================================

CREATE OR REPLACE VIEW native_balances AS
SELECT
    chain_id,
    wallet,
    sum(deposits) + sum(atomic_in) as total_in,
    sum(withdrawals) + sum(atomic_out) as total_out,
    sum(gas_spent) as total_gas,
    toInt256(sum(deposits)) + toInt256(sum(atomic_in))
        - toInt256(sum(withdrawals)) - toInt256(sum(atomic_out)) - toInt256(sum(gas_spent)) as balance,
    max(to_block) as last_updated_block
FROM native_balance_changes FINAL
GROUP BY chain_id, wallet;

-- ========================================================================
-- INSERT: Process balance changes for block range
-- ========================================================================

INSERT INTO native_balance_changes (chain_id, wallet, from_block, to_block, deposits, withdrawals, gas_spent, atomic_in, atomic_out)
SELECT
    @chain_id as chain_id,
    wallet,
    @from_block as from_block,
    @to_block as to_block,
    sum(deposit_amount) as deposits,
    sum(withdrawal_amount) as withdrawals,
    sum(gas_amount) as gas_spent,
    sum(atomic_in_amount) as atomic_in,
    sum(atomic_out_amount) as atomic_out
FROM (
    -- ========================================================================
    -- INCOMING VALUE (DEPOSITS) from traces
    -- ========================================================================
    -- Value received via CALL, as contract creation, or as the beneficiary of a
    -- SELFDESTRUCT (from = the destructed contract, value = its balance)
    SELECT
        to as wallet,
        value as deposit_amount,
        toUInt256(0) as withdrawal_amount,
        toUInt256(0) as gas_amount,
        toUInt256(0) as atomic_in_amount,
        toUInt256(0) as atomic_out_amount
    FROM raw_traces
    WHERE chain_id = @chain_id
      AND block_number >= @from_block
      AND block_number <= @to_block
      AND to IS NOT NULL
      AND value > 0
      AND tx_success = true
      AND NOT reverted  -- frame or an ancestor failed: the transfer was rolled back
      AND call_type IN ('CALL', 'CREATE', 'CREATE2', 'SELFDESTRUCT')

    UNION ALL

    -- ========================================================================
    -- OUTGOING VALUE (WITHDRAWALS) from traces
    -- ========================================================================
    -- Value sent via CALL, contract creation, or SELFDESTRUCT. A contract that
    -- names itself as beneficiary nets to zero, which is right under EIP-6780.
    -- Before EIP-6780 activated on the chain that balance was burned instead,
    -- which this leaves counted (rare) until balance-audit --fix records it in
    -- raw_balance_corrections.
    SELECT
        from as wallet,
        toUInt256(0) as deposit_amount,
        value as withdrawal_amount,
        toUInt256(0) as gas_amount,
        toUInt256(0) as atomic_in_amount,
        toUInt256(0) as atomic_out_amount
    FROM raw_traces
    WHERE chain_id = @chain_id
      AND block_number >= @from_block
      AND block_number <= @to_block
      AND value > 0
      AND tx_success = true
      AND NOT reverted  -- frame or an ancestor failed: the transfer was rolled back
      AND call_type IN ('CALL', 'CREATE', 'CREATE2', 'SELFDESTRUCT')

    UNION ALL

    -- ========================================================================
    -- GAS COSTS from transactions
    -- ========================================================================
    -- Gas is always paid by tx sender, regardless of success
    SELECT
        from as wallet,
        toUInt256(0) as deposit_amount,
        toUInt256(0) as withdrawal_amount,
        toUInt256(gas_used) * toUInt256(gas_price) as gas_amount,
        toUInt256(0) as atomic_in_amount,
        toUInt256(0) as atomic_out_amount
    FROM raw_txs
    WHERE chain_id = @chain_id
      AND block_number >= @from_block
      AND block_number <= @to_block

    UNION ALL

    -- ========================================================================
    -- C-CHAIN ATOMIC TXS from raw_atomic_transfers
    -- ========================================================================
    -- ImportTx credits and ExportTx debits, in nAVAX. Kept apart from the
    -- trace columns so atomic-backfill can set them on old rows.
    SELECT
        address as wallet,
        toUInt256(0) as deposit_amount,
        toUInt256(0) as withdrawal_amount,
        toUInt256(0) as gas_amount,
        if(kind = 'import', toUInt256(amount) * 1000000000, toUInt256(0)) as atomic_in_amount,
        if(kind = 'export', toUInt256(amount) * 1000000000, toUInt256(0)) as atomic_out_amount
    FROM raw_atomic_transfers FINAL
    WHERE chain_id = @chain_id
      AND block_number >= @from_block
      AND block_number <= @to_block
) transfers
WHERE wallet != unhex('0000000000000000000000000000000000000000')
GROUP BY wallet
HAVING deposits > 0 OR withdrawals > 0 OR gas_spent > 0 OR atomic_in > 0 OR atomic_out > 0;
