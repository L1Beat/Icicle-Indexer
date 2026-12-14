-- Warp signer metrics - signers per Warp message delivered to this chain
-- Parameters: chain_id, first_period, last_period, granularity
--
-- A delivered Warp message rides in its transaction's access list: every entry
-- for the Warp precompile (0x0200000000000000000000000000000000000005) holds one
-- signed message, packed into 32-byte storage keys. Its layout (codec v0):
--   bytes 1-2 codec version, 3-6 network ID, 7-38 source chain ID,
--   39-42 payload length P, then P payload bytes,
--   then 4 bytes signature type, 4 bytes bitset length N, N bytes signer bitset,
--   then the 96-byte BLS aggregate signature.
-- The signer count is the number of bits set in the bitset. Only successful
-- transactions count: a message that fails verification makes the receive revert.
--
-- Series, per source group (primary = source is the P-, X- or C-Chain of the
-- Primary Network, l1 = any other chain):
--   icm_signed_received_{group}   messages delivered
--   icm_signers_min_{group}       fewest signers on one message
--   icm_signers_median_{group}    median signers per message
--   icm_signers_max_{group}       most signers on one message
-- Messages sent FROM this chain are signed off-chain and only land on the
-- destination chain, so they are not covered here.

INSERT INTO metrics (chain_id, metric_name, granularity, period, value)
SELECT
    {chain_id} AS chain_id,
    concat(m.1, '_', grp) AS metric_name,
    '{granularity}' AS granularity,
    period,
    m.2 AS value
FROM (
    SELECT
        toStartOf{granularityCamelCase}(block_time) AS period,
        if(source_chain IN (
            unhex('0000000000000000000000000000000000000000000000000000000000000000'),
            unhex('ed5f38341e436e5d46e2bb00b45d62ae97d1b050c64bc634ae10626739e35c4b'),
            unhex('0427d4b22a2a78bcddd456742caf91b56badbff985ee19aef14573e7343fd652')
        ), 'primary', 'l1') AS grp,
        count() AS messages,
        min(signers) AS signers_min,
        toUInt64(quantileExactLow(0.5)(signers)) AS signers_median,
        max(signers) AS signers_max
    FROM (
        SELECT
            block_time,
            substring(msg, 7, 32) AS source_chain,
            reinterpretAsUInt32(reverse(substring(msg, 39, 4))) AS payload_len,
            reinterpretAsUInt32(reverse(substring(msg, 43 + payload_len + 4, 4))) AS bitset_len,
            substring(msg, 43 + payload_len + 8, bitset_len) AS bitset,
            toUInt64(arraySum(arrayMap(i -> bitCount(reinterpretAsUInt8(substring(bitset, i, 1))), range(1, length(bitset) + 1)))) AS signers
        FROM (
            SELECT
                block_time,
                -- via hex: casting a FixedString key to String drops its trailing zero bytes
                unhex(arrayStringConcat(arrayMap(k -> hex(k), entry.2))) AS msg
            FROM raw_txs
            ARRAY JOIN access_list AS entry
            WHERE chain_id = @chain_id
              AND block_time >= @first_period
              AND block_time < @last_period
              AND success
              AND entry.1 = unhex('0200000000000000000000000000000000000005')
        ) AS predicates
    ) AS decoded
    GROUP BY period, grp
) AS per_group
ARRAY JOIN [
    ('icm_signed_received', messages),
    ('icm_signers_min', signers_min),
    ('icm_signers_median', signers_median),
    ('icm_signers_max', signers_max)
] AS m
ORDER BY period;
