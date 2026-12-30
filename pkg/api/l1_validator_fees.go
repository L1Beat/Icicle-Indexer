package api

import (
	"context"
	"time"
)

// l1FeeRate is what an active L1 validator burns, in nAVAX per second. It is
// the protocol minimum and rises only above 10,000 active L1 validators.
const l1FeeRate = 512

const secondsPerDay = 24 * 60 * 60

// l1FeeSpan is a time range, in unix seconds, in which a validator was active
// and paid the fee.
type l1FeeSpan struct {
	SubnetID, ValidationID, NodeID string
	From, To                       int64
}

// l1FeeEvent changes a validator's balance: a deposit, or a removal, which
// refunds what is left.
type l1FeeEvent struct {
	SubnetID, ValidationID, NodeID string
	Time                           int64
	Removal                        bool
	Amount                         uint64
}

// replayL1Fees returns when each validator paid fees. A validator stops when its
// balance is used up, for which there is no transaction, and starts again with
// the next deposit. Events must be ordered by validator, then as they happened.
func replayL1Fees(events []l1FeeEvent, now int64) []l1FeeSpan {
	var spans []l1FeeSpan
	var balance uint64
	for i, e := range events {
		if i == 0 || events[i-1].ValidationID != e.ValidationID {
			balance = 0
		}
		if e.Removal {
			balance = 0
		} else {
			balance += e.Amount
		}
		until := now
		if i+1 < len(events) && events[i+1].ValidationID == e.ValidationID {
			until = events[i+1].Time
		}
		paid := min(int64(balance/l1FeeRate), until-e.Time)
		if paid <= 0 {
			continue
		}
		balance -= uint64(paid) * l1FeeRate
		if n := len(spans); n > 0 && spans[n-1].ValidationID == e.ValidationID && spans[n-1].To == e.Time {
			spans[n-1].To += paid
			continue
		}
		spans = append(spans, l1FeeSpan{e.SubnetID, e.ValidationID, e.NodeID, e.Time, e.Time + paid})
	}
	return spans
}

// eachDay calls f with the start of every UTC day the span touches and the
// seconds paid on it.
func (s l1FeeSpan) eachDay(f func(day time.Time, seconds uint64)) {
	for from := s.From; from < s.To; {
		day := from - from%secondsPerDay
		to := min(s.To, day+secondsPerDay)
		f(time.Unix(day, 0).UTC(), uint64(to-from))
		from = to
	}
}

// l1FeeSpans replays all L1 validators of the primary P-Chain. Neither
// l1_validator_history nor l1_validator_balance_txs has every initial deposit,
// so both are read. The latter can miss top-ups too, those come from the
// transactions. Blocks can share a second, so events are ordered by block, and a
// removal comes last in its block.
func (s *Server) l1FeeSpans(ctx context.Context) ([]l1FeeSpan, error) {
	v, err := s.burnCache.get(ctx, "l1-fee-spans", func(ctx context.Context) (interface{}, error) {
		rows, err := s.conn.Query(ctx, `
			SELECT v.subnet_id, e.id, v.node_id, e.t, e.removal, e.amount
			FROM (
				SELECT validation_id AS id, created_block AS block, toInt64(toUnixTimestamp(created_time)) AS t, false AS removal, initial_balance AS amount
				FROM (
					SELECT validation_id, created_block, created_time, initial_balance FROM l1_validator_history WHERE p_chain_id = 0
					UNION ALL
					SELECT validation_id, block_number, block_time, amount FROM l1_validator_balance_txs
					WHERE p_chain_id = 0 AND tx_type IN ('ConvertSubnetToL1', 'RegisterL1Validator')
				)
				LIMIT 1 BY validation_id
				UNION ALL
				SELECT toString(tx_data.validationID), block_number, toInt64(toUnixTimestamp(block_time)), tx_type = 'DisableL1Validator', toUInt64OrZero(toString(tx_data.balance))
				FROM p_chain_txs
				WHERE p_chain_id = 0 AND tx_type IN ('IncreaseL1ValidatorBalance', 'DisableL1Validator')
				LIMIT 1 BY tx_id
				UNION ALL
				SELECT validation_id, block_number, toInt64(toUnixTimestamp(block_time)), true, 0
				FROM l1_validator_weight_txs FINAL
				WHERE p_chain_id = 0 AND weight = 0
			) e
			LEFT JOIN (
				SELECT validation_id, any(subnet_id) AS subnet_id, any(node_id) AS node_id
				FROM (
					SELECT validation_id, subnet_id, node_id FROM l1_validator_history WHERE p_chain_id = 0
					UNION ALL
					SELECT validation_id, subnet_id, node_id FROM l1_validator_state WHERE p_chain_id = 0
				)
				GROUP BY validation_id
			) v ON v.validation_id = e.id
			WHERE e.id != ''
			ORDER BY e.id, e.block, e.removal`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var events []l1FeeEvent
		for rows.Next() {
			var e l1FeeEvent
			if err := rows.Scan(&e.SubnetID, &e.ValidationID, &e.NodeID, &e.Time, &e.Removal, &e.Amount); err != nil {
				return nil, err
			}
			events = append(events, e)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return replayL1Fees(events, time.Now().Unix()), nil
	})
	if err != nil {
		return nil, err
	}
	return v.([]l1FeeSpan), nil
}

// l1ValidatorFeesBurned is the all-time L1 validator fee burn in nAVAX.
func (s *Server) l1ValidatorFeesBurned(ctx context.Context) (uint64, error) {
	spans, err := s.l1FeeSpans(ctx)
	var total uint64
	for _, span := range spans {
		total += uint64(span.To-span.From) * l1FeeRate
	}
	return total, err
}
