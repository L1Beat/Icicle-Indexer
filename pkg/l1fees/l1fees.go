// Package l1fees works out what every L1 validator deposited, got back and paid
// in fees. The API and the indexer both use it, so their totals agree.
package l1fees

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// Rate is what an active L1 validator burns, in nAVAX per second. It is the
// protocol minimum and rises only above 10,000 active L1 validators.
const Rate = 512

const secondsPerDay = 24 * 60 * 60

// Kind says how an event changes a validator's balance.
type Kind uint8

const (
	Initial Kind = iota // deposit that created the validator
	TopUp
	Removal // refunds what is left
)

// Event is a transaction that changes a validator's balance. For a removal,
// Replay works out the amount.
type Event struct {
	SubnetID, ValidationID, NodeID string
	TxID, TxType                   string
	Block                          uint64
	Time                           int64
	Kind                           Kind
	Amount                         uint64
}

// Span is a time range, in unix seconds, in which a validator was active and
// paid the fee.
type Span struct {
	From, To int64
}

// Validator is one validation with its totals, in nAVAX.
type Validator struct {
	SubnetID, ValidationID, NodeID string
	InitialDeposit, TopUps         uint64
	Refunded, Balance              uint64
	Deposits                       uint32 // number of deposits
	Spans                          []Span
	History                        []Event // without those of 0 AVAX
}

// Fees is everything the validator deposited that it neither got back nor still
// has. It can be up to 511 nAVAX more than its spans each time the balance ran
// out: a rest that is too small for a second is burned too.
func (v Validator) Fees() uint64 {
	return v.InitialDeposit + v.TopUps - v.Refunded - v.Balance
}

// Replay returns every validator with what it paid until now. A validator stops
// when its balance is used up, for which there is no transaction, and starts
// again with the next deposit. Events must be ordered by validator, then as they
// happened.
func Replay(events []Event, now int64) []Validator {
	var validators []Validator
	for i, e := range events {
		if i == 0 || events[i-1].ValidationID != e.ValidationID {
			validators = append(validators, Validator{SubnetID: e.SubnetID, ValidationID: e.ValidationID, NodeID: e.NodeID})
		}
		v := &validators[len(validators)-1]
		switch e.Kind {
		case Removal:
			if e.Amount = v.Balance; e.Amount > 0 {
				v.History = append(v.History, e)
			}
			v.Refunded += v.Balance
			v.Balance = 0
			continue
		case Initial:
			v.InitialDeposit += e.Amount
		case TopUp:
			v.TopUps += e.Amount
		}
		if e.Amount > 0 {
			v.History = append(v.History, e)
		}
		v.Deposits++
		v.Balance += e.Amount
		until := now
		if i+1 < len(events) && events[i+1].ValidationID == e.ValidationID {
			until = events[i+1].Time
		}
		active := max(0, until-e.Time)
		paid := min(int64(v.Balance/Rate), active)
		if paid < active {
			v.Balance = 0
		} else {
			v.Balance -= uint64(paid) * Rate
		}
		if paid == 0 {
			continue
		}
		if n := len(v.Spans); n > 0 && v.Spans[n-1].To == e.Time {
			v.Spans[n-1].To += paid
			continue
		}
		v.Spans = append(v.Spans, Span{e.Time, e.Time + paid})
	}
	return validators
}

// EachDay calls f with the start of every UTC day the span touches and the
// seconds paid on it.
func (s Span) EachDay(f func(day time.Time, seconds uint64)) {
	for from := s.From; from < s.To; {
		day := from - from%secondsPerDay
		to := min(s.To, day+secondsPerDay)
		f(time.Unix(day, 0).UTC(), uint64(to-from))
		from = to
	}
}

// Load replays all L1 validators of a P-Chain. Neither l1_validator_history nor
// l1_validator_balance_txs has every initial deposit, so both are read. The
// latter can miss top-ups too, those come from the transactions. Blocks can share
// a second, so events are ordered by block, and a removal comes last in its block.
func Load(ctx context.Context, conn driver.Conn, pchainID uint32) ([]Validator, error) {
	rows, err := conn.Query(ctx, `
		SELECT v.subnet_id, e.id, v.node_id, e.tx, e.type, e.block, e.t, e.kind, e.amount
		FROM (
			SELECT validation_id AS id, created_tx_id AS tx, toString(created_tx_type) AS type, created_block AS block, toInt64(toUnixTimestamp(created_time)) AS t, toUInt8(0) AS kind, initial_balance AS amount
			FROM (
				SELECT validation_id, created_tx_id, created_tx_type, created_block, created_time, initial_balance FROM l1_validator_history WHERE p_chain_id = @chain
				UNION ALL
				SELECT validation_id, tx_id, tx_type, block_number, block_time, amount FROM l1_validator_balance_txs
				WHERE p_chain_id = @chain AND tx_type IN ('ConvertSubnetToL1', 'RegisterL1Validator')
			)
			LIMIT 1 BY validation_id
			UNION ALL
			SELECT toString(tx_data.validationID), tx_id, toString(tx_type), block_number, toInt64(toUnixTimestamp(block_time)), if(tx_type = 'DisableL1Validator', 2, 1), toUInt64OrZero(toString(tx_data.balance))
			FROM p_chain_txs
			WHERE p_chain_id = @chain AND tx_type IN ('IncreaseL1ValidatorBalance', 'DisableL1Validator')
			LIMIT 1 BY tx_id
			UNION ALL
			SELECT validation_id, tx_id, 'SetL1ValidatorWeight', block_number, toInt64(toUnixTimestamp(block_time)), 2, 0
			FROM l1_validator_weight_txs FINAL
			WHERE p_chain_id = @chain AND weight = 0
		) e
		LEFT JOIN (
			SELECT validation_id, anyIf(subnet_id, subnet_id != '') AS subnet_id, anyIf(node_id, node_id != '') AS node_id
			FROM (
				SELECT validation_id, subnet_id, node_id FROM l1_validator_history WHERE p_chain_id = @chain
				UNION ALL
				SELECT validation_id, subnet_id, node_id FROM l1_validator_state WHERE p_chain_id = @chain
				UNION ALL
				SELECT validation_id, subnet_id, node_id FROM l1_validator_balance_txs WHERE p_chain_id = @chain
			)
			GROUP BY validation_id
		) v ON v.validation_id = e.id
		WHERE e.id != ''
		ORDER BY e.id, e.block, e.kind`, clickhouse.Named("chain", pchainID))
	if err != nil {
		return nil, fmt.Errorf("query L1 validator deposits: %w", err)
	}
	defer rows.Close()
	var events []Event
	for rows.Next() {
		var e Event
		var kind uint8
		if err := rows.Scan(&e.SubnetID, &e.ValidationID, &e.NodeID, &e.TxID, &e.TxType, &e.Block, &e.Time, &kind, &e.Amount); err != nil {
			return nil, fmt.Errorf("scan L1 validator deposit: %w", err)
		}
		e.Kind = Kind(kind)
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read L1 validator deposits: %w", err)
	}
	return Replay(events, time.Now().Unix()), nil
}
