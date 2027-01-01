package pchainsyncer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"icicle/pkg/chwrapper"
	"icicle/pkg/l1fees"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// L1FeeStats represents fee statistics for an L1 subnet
type L1FeeStats struct {
	SubnetID        string
	TotalDeposited  uint64
	InitialDeposits uint64
	TopUpDeposits   uint64
	TotalRefunded   uint64
	CurrentBalance  uint64
	TotalFeesPaid   uint64
	DepositTxCount  uint32
	ValidatorCount  uint32
	PChainID        uint32
}

// updateL1Fees refreshes the fee statistics per L1 and per validator.
func updateL1Fees(ctx context.Context, conn clickhouse.Conn, pchainID uint32) error {
	rctx, cancel := chwrapper.ReadContext(ctx)
	defer cancel()
	validators, err := l1fees.Load(rctx, conn, pchainID)
	if err != nil {
		return err
	}
	stats, err := CalculateL1FeeStats(ctx, conn, pchainID, validators)
	if err == nil {
		err = InsertL1FeeStats(ctx, conn, stats)
	}
	return errors.Join(err, UpdatePerValidatorFeeStats(ctx, conn, pchainID, validators))
}

// CalculateL1FeeStats sums the validators of every L1 subnet. L1s without a
// validator get a row with zeros.
func CalculateL1FeeStats(ctx context.Context, conn clickhouse.Conn, pchainID uint32, validators []l1fees.Validator) ([]L1FeeStats, error) {
	ctx, cancel := chwrapper.ReadContext(ctx)
	defer cancel()
	rows, err := conn.Query(ctx, `
		SELECT subnet_id FROM subnets FINAL
		WHERE p_chain_id = ? AND subnet_type = 'l1'
	`, pchainID)
	if err != nil {
		return nil, fmt.Errorf("failed to query L1 subnets: %w", err)
	}
	defer rows.Close()

	var stats []L1FeeStats
	bySubnet := map[string]int{}
	for rows.Next() {
		s := L1FeeStats{PChainID: pchainID}
		if err := rows.Scan(&s.SubnetID); err != nil {
			return nil, fmt.Errorf("failed to scan L1 subnet: %w", err)
		}
		bySubnet[s.SubnetID] = len(stats)
		stats = append(stats, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("L1 subnets rows error: %w", err)
	}

	unknown := 0
	for _, v := range validators {
		i, ok := bySubnet[v.SubnetID]
		if !ok {
			unknown++
			continue
		}
		s := &stats[i]
		s.InitialDeposits += v.InitialDeposit
		s.TopUpDeposits += v.TopUps
		s.TotalDeposited += v.InitialDeposit + v.TopUps
		s.TotalRefunded += v.Refunded
		s.CurrentBalance += v.Balance
		s.TotalFeesPaid += v.Fees()
		s.DepositTxCount += v.Deposits
		s.ValidatorCount++
	}
	if unknown > 0 {
		slog.Warn("L1 validators without a known L1 are missing from the fee stats", "count", unknown)
	}
	return stats, nil
}

// InsertL1FeeStats inserts or updates L1 fee statistics
func InsertL1FeeStats(ctx context.Context, conn clickhouse.Conn, stats []L1FeeStats) error {
	ctx, cancel := chwrapper.WriteContext(ctx)
	defer cancel()
	if len(stats) == 0 {
		return nil
	}

	batch, err := conn.PrepareBatch(ctx, `INSERT INTO l1_fee_stats (
		subnet_id, total_deposited, initial_deposits, top_up_deposits, total_refunded,
		current_balance, total_fees_paid, deposit_tx_count, validator_count,
		p_chain_id, last_updated
	)`)
	if err != nil {
		return fmt.Errorf("failed to prepare batch: %w", err)
	}
	defer func() { _ = batch.Abort() }()

	now := time.Now()
	for _, s := range stats {
		err = batch.Append(
			s.SubnetID,
			s.TotalDeposited,
			s.InitialDeposits,
			s.TopUpDeposits,
			s.TotalRefunded,
			s.CurrentBalance,
			s.TotalFeesPaid,
			s.DepositTxCount,
			s.ValidatorCount,
			s.PChainID,
			now,
		)
		if err != nil {
			return fmt.Errorf("failed to append fee stats for %s: %w", s.SubnetID, err)
		}
	}

	return chwrapper.RetryableBatchSend(batch)
}
