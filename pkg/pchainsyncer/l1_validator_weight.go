package pchainsyncer

import (
	"context"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"icicle/pkg/chwrapper"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ava-labs/avalanchego/vms/platformvm/warp/message"
	"github.com/ava-labs/avalanchego/vms/platformvm/warp/payload"
)

// parseWarpPayload extracts the inner payload from a Warp message hex string.
// It trims the 0x prefix, hex decodes, skips the 42-byte unsigned warp header,
// reads the payload length, parses the AddressedCall, and returns the inner Payload bytes.
func parseWarpPayload(messageHex string) ([]byte, error) {
	messageHex = strings.TrimPrefix(messageHex, "0x")
	messageBytes, err := hex.DecodeString(messageHex)
	if err != nil {
		return nil, fmt.Errorf("failed to decode hex: %w", err)
	}

	if len(messageBytes) < 42 { // 2 + 4 + 32 + 4 minimum
		return nil, fmt.Errorf("message too short: %d bytes", len(messageBytes))
	}

	// Skip codec version (2 bytes), network ID (4 bytes), source chain ID (32 bytes)
	payloadLenOffset := 2 + 4 + 32
	if len(messageBytes) < payloadLenOffset+4 {
		return nil, fmt.Errorf("message too short for payload length")
	}

	// Read payload length (big endian uint32)
	payloadLen := uint32(messageBytes[payloadLenOffset])<<24 |
		uint32(messageBytes[payloadLenOffset+1])<<16 |
		uint32(messageBytes[payloadLenOffset+2])<<8 |
		uint32(messageBytes[payloadLenOffset+3])

	payloadStart := payloadLenOffset + 4
	payloadEnd := payloadStart + int(payloadLen)

	if payloadEnd > len(messageBytes) {
		return nil, fmt.Errorf("payload extends beyond message: need %d, have %d", payloadEnd, len(messageBytes))
	}

	warpPayload := messageBytes[payloadStart:payloadEnd]

	addressedCall, err := payload.ParseAddressedCall(warpPayload)
	if err != nil {
		return nil, fmt.Errorf("failed to parse AddressedCall: %w", err)
	}

	return addressedCall.Payload, nil
}

// SyncL1ValidatorWeightTxs decodes every SetL1ValidatorWeight transaction's signed
// Warp message (an L1ValidatorWeightMessage carried in tx_data.message) and persists
// the extracted validationID, nonce, and new weight into l1_validator_weight_txs.
// The validationID isn't a top-level JSON field, so this decode is the only way to
// resolve these txs to a validator (and thus a subnet). Incremental: txs already
// mapped are skipped, so the first run backfills all history.
func SyncL1ValidatorWeightTxs(ctx context.Context, conn clickhouse.Conn, pchainID uint32) error {
	ctx, cancel := chwrapper.ReadContext(ctx)
	defer cancel()
	rows, err := conn.Query(ctx, `
		SELECT tx_id, toString(tx_data.message) AS message, block_number, block_time
		FROM p_chain_txs
		WHERE p_chain_id = ?
		  AND tx_type = 'SetL1ValidatorWeight'
		  AND tx_id NOT IN (SELECT tx_id FROM l1_validator_weight_txs WHERE p_chain_id = ?)
		ORDER BY block_number ASC
	`, pchainID, pchainID)
	if err != nil {
		return fmt.Errorf("failed to query SetL1ValidatorWeight txs: %w", err)
	}
	defer rows.Close()

	type weightTx struct {
		txID         string
		validationID string
		nonce        uint64
		weight       uint64
		blockNumber  uint64
		blockTime    time.Time
	}

	var wtxs []weightTx
	for rows.Next() {
		var txID, messageHex string
		var blockNumber uint64
		var blockTime time.Time
		if err := rows.Scan(&txID, &messageHex, &blockNumber, &blockTime); err != nil {
			slog.Warn("Failed to scan SetL1ValidatorWeight row", "error", err)
			continue
		}
		innerPayload, err := parseWarpPayload(messageHex)
		if err != nil {
			slog.Warn("Failed to parse Warp message for SetL1ValidatorWeight", "tx_id", txID, "error", err)
			continue
		}
		weightMsg, err := message.ParseL1ValidatorWeight(innerPayload)
		if err != nil {
			slog.Warn("Failed to parse L1ValidatorWeight payload", "tx_id", txID, "error", err)
			continue
		}
		wtxs = append(wtxs, weightTx{
			txID:         txID,
			validationID: weightMsg.ValidationID.String(),
			nonce:        weightMsg.Nonce,
			weight:       weightMsg.Weight,
			blockNumber:  blockNumber,
			blockTime:    blockTime,
		})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("SetL1ValidatorWeight rows error: %w", err)
	}

	if len(wtxs) == 0 {
		return nil
	}

	batch, err := conn.PrepareBatch(ctx, `INSERT INTO l1_validator_weight_txs (
		tx_id, validation_id, nonce, weight, block_number, block_time, p_chain_id
	)`)
	if err != nil {
		return fmt.Errorf("failed to prepare weight-txs batch: %w", err)
	}
	defer func() { _ = batch.Abort() }()
	for _, w := range wtxs {
		if err := batch.Append(w.txID, w.validationID, w.nonce, w.weight, w.blockNumber, w.blockTime, pchainID); err != nil {
			return fmt.Errorf("failed to append weight tx %s: %w", w.txID, err)
		}
	}
	if err := chwrapper.RetryableBatchSend(batch); err != nil {
		return fmt.Errorf("failed to send weight-txs batch: %w", err)
	}
	slog.Info("Synced SetL1ValidatorWeight validations", "count", len(wtxs))
	return nil
}
