package api

import (
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// BlockBurn is the per-block fee burn, all amounts in nAVAX (1 nAVAX = 1e9 wei)
// as strings. On the C-Chain 100% of the tx fee is burned, so Total is the real
// burn for the block (base fee + priority tip). Only populated on the block
// websocket feed; omitted on the REST block endpoints.
type BlockBurn struct {
	Total       string `json:"total" example:"123456789"`       // sum(gas_used * gas_price)
	BaseFee     string `json:"base_fee" example:"100000000"`    // sum(gas_used * min(base_fee_per_gas, gas_price))
	PriorityFee string `json:"priority_fee" example:"23456789"` // total - base
}

// Block represents an EVM block
type Block struct {
	ChainID     uint32     `json:"chain_id" example:"43114"`
	BlockNumber uint32     `json:"block_number" example:"12345678"`
	Hash        string     `json:"hash" example:"0x1234..."`
	ParentHash  string     `json:"parent_hash" example:"0xabcd..."`
	BlockTime   time.Time  `json:"block_time"`
	Miner       string     `json:"miner" example:"0x742d35Cc6634C0532925a3b844Bc9e7595f..."`
	Size        uint32     `json:"size" example:"1024"`
	GasLimit    uint32     `json:"gas_limit" example:"8000000"`
	GasUsed     uint32     `json:"gas_used" example:"500000"`
	BaseFee     uint64     `json:"base_fee_per_gas" example:"25000000000"`
	TxCount     uint32     `json:"tx_count" example:"150"`
	Burned      *BlockBurn `json:"burned,omitempty"`
}

// handleListBlocks returns a paginated list of blocks
// @Summary List blocks
// @Description Get a paginated list of blocks for a specific chain
// @Tags Data - EVM
// @Produce json
// @Param chainId path int true "Chain ID (e.g., 43114 for C-Chain)"
// @Param limit query int false "Number of results (max 100)" default(20)
// @Param offset query int false "Pagination offset" default(0)
// @Success 200 {object} Response{data=[]Block,meta=Meta}
// @Failure 400 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Router /api/v1/data/evm/{chainId}/blocks [get]
func (s *Server) handleListBlocks(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	limit, offset := getPagination(r)
	cursor := getCursor(r)
	wantCount := getCountParam(r)

	chainID, err := getChainIDFromPath(r)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, ErrInvalidParameter, "Invalid chain_id")
		return
	}

	fetchLimit := limit + 1

	var query string
	var args []interface{}
	if cursor != nil {
		query = `
			SELECT
				chain_id, block_number, hash, parent_hash, block_time,
				miner, size, gas_limit, gas_used, base_fee_per_gas, tx_count
			FROM raw_blocks
			WHERE chain_id = ? AND block_number < ?
			ORDER BY block_number DESC
			LIMIT ?
		`
		args = []interface{}{chainID, cursor.BlockNumber, fetchLimit}
	} else {
		query = `
			SELECT
				chain_id, block_number, hash, parent_hash, block_time,
				miner, size, gas_limit, gas_used, base_fee_per_gas, tx_count
			FROM raw_blocks
			WHERE chain_id = ?
			ORDER BY block_number DESC
			LIMIT ? OFFSET ?
		`
		args = []interface{}{chainID, fetchLimit, offset}
	}

	rows, err := s.conn.Query(ctx, query, args...)
	if err != nil {
		writeInternalError(w, err.Error())
		return
	}
	defer rows.Close()

	var blocks []Block
	for rows.Next() {
		var b Block
		var hashBytes, parentHashBytes [32]byte
		var minerAddr [20]byte

		if err := rows.Scan(
			&b.ChainID, &b.BlockNumber, &hashBytes, &parentHashBytes, &b.BlockTime,
			&minerAddr, &b.Size, &b.GasLimit, &b.GasUsed, &b.BaseFee, &b.TxCount,
		); err != nil {
			writeInternalError(w, err.Error())
			return
		}

		b.Hash = "0x" + hex.EncodeToString(hashBytes[:])
		b.ParentHash = "0x" + hex.EncodeToString(parentHashBytes[:])
		b.Miner = "0x" + hex.EncodeToString(minerAddr[:])
		blocks = append(blocks, b)
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, err.Error())
		return
	}

	blocks, hasMore := trimResults(blocks, limit)

	meta := &Meta{Limit: limit, Offset: offset, HasMore: hasMore}
	if hasMore && len(blocks) > 0 {
		meta.NextCursor = fmt.Sprintf("%d", blocks[len(blocks)-1].BlockNumber)
	}

	if wantCount {
		var total int64
		_ = s.conn.QueryRow(ctx, `SELECT toInt64(count()) FROM raw_blocks WHERE chain_id = ?`, chainID).Scan(&total)
		meta.Total = total
	}

	writeJSON(w, http.StatusOK, Response{
		Data: blocks,
		Meta: meta,
	})
}

// handleGetBlock returns a single block by number
// @Summary Get block by number
// @Description Get details for a specific block including transaction count
// @Tags Data - EVM
// @Produce json
// @Param chainId path int true "Chain ID"
// @Param number path int true "Block number"
// @Success 200 {object} Response{data=Block}
// @Failure 400 {object} ErrorResponse
// @Failure 404 {object} ErrorResponse
// @Router /api/v1/data/evm/{chainId}/blocks/{number} [get]
func (s *Server) handleGetBlock(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	chainID, err := getChainIDFromPath(r)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, ErrInvalidParameter, "Invalid chain_id")
		return
	}

	numberStr := r.PathValue("number")
	blockNumber, err := strconv.ParseUint(numberStr, 10, 32)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, ErrInvalidParameter, "Invalid block number")
		return
	}
	// The EVM syncer starts at block 1. C-Chain genesis is served from the
	// genesis config; other chains' genesis is not available.
	if blockNumber == 0 {
		if chainID == cChainID {
			s.writeCChainGenesisBlock(w, r)
			return
		}
		writeAPIError(w, http.StatusNotFound, ErrNotFound, "Block 0 (genesis) is not indexed; indexing starts at block 1")
		return
	}

	var b Block
	var hashBytes, parentHashBytes [32]byte
	var minerAddr [20]byte

	err = s.conn.QueryRow(ctx, `
		SELECT
			chain_id, block_number, hash, parent_hash, block_time,
			miner, size, gas_limit, gas_used, base_fee_per_gas, tx_count
		FROM raw_blocks
		WHERE chain_id = ? AND block_number = ?
	`, chainID, blockNumber).Scan(
		&b.ChainID, &b.BlockNumber, &hashBytes, &parentHashBytes, &b.BlockTime,
		&minerAddr, &b.Size, &b.GasLimit, &b.GasUsed, &b.BaseFee, &b.TxCount,
	)

	if err != nil {
		writeNotFoundError(w, "Block")
		return
	}

	b.Hash = "0x" + hex.EncodeToString(hashBytes[:])
	b.ParentHash = "0x" + hex.EncodeToString(parentHashBytes[:])
	b.Miner = "0x" + hex.EncodeToString(minerAddr[:])

	writeJSON(w, http.StatusOK, Response{Data: b})
}
