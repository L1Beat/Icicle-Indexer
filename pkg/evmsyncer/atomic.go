package evmsyncer

import (
	"context"
	"encoding/hex"
	"fmt"
	"log/slog"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"icicle/pkg/atomictx"
	"icicle/pkg/chwrapper"
	"icicle/pkg/evmrpc"
)

// CChainID is the Avalanche mainnet C-Chain, the only chain with atomic txs.
const CChainID = 43114

// AtomicTransferRow is one raw_atomic_transfers row.
type AtomicTransferRow struct {
	BlockNumber uint32
	BlockTime   time.Time
	atomictx.Transfer
}

// AtomicFeeRow is one c_chain_atomic_fees row.
type AtomicFeeRow struct {
	BlockNumber uint32
	BlockTime   time.Time
	atomictx.Fee
}

// DecodeBlockAtomic decodes the atomic txs in one block's ExtData. The batch
// format is chosen by block time (ApricotPhase5).
func DecodeBlockAtomic(blockNumber uint32, blockTime time.Time, extData []byte) ([]AtomicTransferRow, []AtomicFeeRow, error) {
	if len(extData) == 0 {
		return nil, nil, nil
	}
	batch := blockTime.Unix() >= atomictx.MainnetApricotPhase5Time
	ts, fs, err := atomictx.Decode(extData, batch, atomictx.MainnetAVAXAssetID)
	if err != nil {
		return nil, nil, fmt.Errorf("block %d: %w", blockNumber, err)
	}
	rows := make([]AtomicTransferRow, len(ts))
	for i, t := range ts {
		rows[i] = AtomicTransferRow{BlockNumber: blockNumber, BlockTime: blockTime, Transfer: t}
	}
	fees := make([]AtomicFeeRow, len(fs))
	for i, f := range fs {
		fees[i] = AtomicFeeRow{BlockNumber: blockNumber, BlockTime: blockTime, Fee: f}
	}
	return rows, fees, nil
}

// InsertAtomicTransfers decodes and stores the atomic txs of C-Chain blocks.
// Other chains have none and are skipped. A block that fails to decode is
// logged and skipped rather than stalling all ingest. native_balances then
// writes that block's range without its atomic amounts, so after fixing the
// decoder both atomic-backfill phases must run for the block: the decode fills
// raw_atomic_transfers and c_chain_atomic_fees, and --apply corrects the already written balance rows.
// The log line carries both commands. Rows are not filtered by a max block
// like the other tables because both tables deduplicate.
func InsertAtomicTransfers(ctx context.Context, conn driver.Conn, chainID uint32, blocks []*evmrpc.NormalizedBlock) error {
	if chainID != CChainID {
		return nil
	}
	var rows []AtomicTransferRow
	var fees []AtomicFeeRow
	for _, nb := range blocks {
		b := nb.Block
		if b.BlockExtraData == "" || b.BlockExtraData == "0x" {
			continue
		}
		num, err := hexToUint32(b.Number)
		if err != nil {
			return err
		}
		ts, err := hexToUint64(b.Timestamp)
		if err != nil {
			return err
		}
		extData, err := hexToBytes(b.BlockExtraData)
		if err != nil {
			return fmt.Errorf("block %d ExtData: %w", num, err)
		}
		blockTime := time.Unix(int64(ts), 0).UTC()
		if ms, err := hexToUint64(b.TimestampMilliseconds); err == nil && ms > 0 {
			blockTime = time.UnixMilli(int64(ms)).UTC() // same block_time as raw_blocks
		}
		r, f, err := DecodeBlockAtomic(num, blockTime, extData)
		if err != nil {
			slog.Error("Atomic tx decode failed, block skipped: native balances and burned fees miss it until both repair steps run",
				"chain_id", chainID, "block", num, "error", err, "ext_data", hex.EncodeToString(extData),
				"repair_decode", AtomicRepairCommand(num, false), "repair_apply", AtomicRepairCommand(num, true))
			continue
		}
		rows = append(rows, r...)
		fees = append(fees, f...)
	}
	return WriteAtomic(ctx, conn, chainID, rows, fees)
}

// AtomicRepairCommand is the atomic-backfill run that repairs one skipped
// block: the decode phase, or with apply the balance correction. --apply
// refuses to run until native_balances has passed the block.
func AtomicRepairCommand(block uint32, apply bool) string {
	cmd := fmt.Sprintf("./icicle atomic-backfill --from %d --to %d", block, block+1)
	if apply {
		cmd += " --apply"
	}
	return cmd
}

// WriteAtomic stores decoded transfers and fees.
func WriteAtomic(ctx context.Context, conn driver.Conn, chainID uint32, rows []AtomicTransferRow, fees []AtomicFeeRow) error {
	if err := writeAtomicFees(ctx, conn, chainID, fees); err != nil {
		return err
	}
	return writeAtomicTransfers(ctx, conn, chainID, rows)
}

func writeAtomicFees(ctx context.Context, conn driver.Conn, chainID uint32, fees []AtomicFeeRow) error {
	if len(fees) == 0 {
		return nil
	}
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO c_chain_atomic_fees
		(chain_id, block_number, block_time, tx_id, tx_index, kind, fee)`)
	if err != nil {
		return err
	}
	defer func() { _ = batch.Abort() }()
	for _, f := range fees {
		if err := batch.Append(chainID, f.BlockNumber, f.BlockTime, string(f.TxID[:]), f.TxIndex, f.Kind, f.Amount); err != nil {
			return err
		}
	}
	return chwrapper.RetryableBatchSend(batch)
}

func writeAtomicTransfers(ctx context.Context, conn driver.Conn, chainID uint32, rows []AtomicTransferRow) error {
	if len(rows) == 0 {
		return nil
	}
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO raw_atomic_transfers
		(chain_id, block_number, block_time, tx_id, tx_index, idx, kind, address, amount, other_chain)`)
	if err != nil {
		return err
	}
	defer func() { _ = batch.Abort() }()
	for _, r := range rows {
		if err := batch.Append(chainID, r.BlockNumber, r.BlockTime, string(r.TxID[:]), r.TxIndex, r.Index,
			r.Kind, string(r.Address[:]), r.Amount, string(r.OtherChain[:])); err != nil {
			return err
		}
	}
	return chwrapper.RetryableBatchSend(batch)
}
