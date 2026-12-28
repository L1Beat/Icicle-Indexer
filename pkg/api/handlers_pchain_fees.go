package api

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"time"
)

// PChainFeeBurnPoint is the P-Chain transaction-fee burn of one period.
type PChainFeeBurnPoint struct {
	Period      time.Time `json:"period"`
	TotalBurned string    `json:"total_burned" example:"123456789"` // nAVAX
	TxCount     uint64    `json:"tx_count" example:"2500"`          // Transactions that paid a fee
}

// PChainFeeBurnResponse is the payload for the P-Chain fee-burn endpoint.
type PChainFeeBurnResponse struct {
	Granularity string               `json:"granularity" example:"day"`
	Unit        string               `json:"unit" example:"nAVAX"`
	TotalBurned string               `json:"total_burned" example:"12345678900000"` // All-time, nAVAX
	Series      []PChainFeeBurnPoint `json:"series"`
}

// handlePChainFeeBurn returns the transaction fees burned on the P-Chain.
// @Summary Get P-Chain transaction fee burn
// @Description Transaction fees burned on the P-Chain, per period and all-time, in nAVAX. All of a P-Chain fee is burned. AVAX a transaction moves into an L1 validator's balance is not a fee and is left out; validators use it up over time, see /metrics/fees/daily. Periods without fees are omitted.
// @Tags Metrics - Fees
// @Produce json
// @Param granularity query string false "hour, day, week, or month" default(day)
// @Param from query string false "Start time (date, RFC3339, or unix timestamp)"
// @Param to query string false "End time (date, RFC3339, or unix timestamp)"
// @Param limit query int false "Number of latest periods (max 1000)" default(20)
// @Success 200 {object} Response{data=PChainFeeBurnResponse}
// @Failure 400 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Router /api/v1/metrics/pchain/fees/burned [get]
func (s *Server) handlePChainFeeBurn(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	granularity := r.URL.Query().Get("granularity")
	if granularity == "" {
		granularity = "day"
	}
	periodFuncs := map[string]string{"hour": "toStartOfHour", "day": "toStartOfDay", "week": "toStartOfWeek", "month": "toStartOfMonth"}
	periodFunc, ok := periodFuncs[granularity]
	if !ok {
		writeAPIError(w, http.StatusBadRequest, ErrInvalidParameter, "Invalid granularity (use: hour, day, week, month)")
		return
	}
	limit, _ := getPaginationWithCap(r, 1000)

	query := `
		SELECT toDateTime(` + periodFunc + `(block_time), 'UTC') AS period, sum(fee) AS burned, count() AS txs
		FROM p_chain_tx_fees FINAL
		WHERE p_chain_id = 0`
	var having string
	var args []interface{}
	for _, b := range []struct{ param, op string }{{"from", ">="}, {"to", "<="}} {
		v := r.URL.Query().Get(b.param)
		if v == "" {
			continue
		}
		t := parseFlexibleTime(v)
		if t.IsZero() {
			writeAPIError(w, http.StatusBadRequest, ErrInvalidParameter, "Invalid "+b.param+" time")
			return
		}
		if having != "" {
			having += " AND "
		}
		having += "period " + b.op + " ?"
		args = append(args, t)
	}
	query += " GROUP BY period"
	if having != "" {
		query += " HAVING " + having
	}
	query += " ORDER BY period DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.conn.Query(ctx, query, args...)
	if err != nil {
		writeInternalError(w, err.Error())
		return
	}
	defer rows.Close()
	series := []PChainFeeBurnPoint{}
	for rows.Next() {
		var p PChainFeeBurnPoint
		var burned uint64
		if err := rows.Scan(&p.Period, &burned, &p.TxCount); err != nil {
			writeInternalError(w, err.Error())
			return
		}
		p.TotalBurned = strconv.FormatUint(burned, 10)
		series = append(series, p)
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, err.Error())
		return
	}
	slices.Reverse(series) // oldest first

	total, err := s.pchainTxFeesBurned(ctx)
	if err != nil {
		writeInternalError(w, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, Response{Data: PChainFeeBurnResponse{
		Granularity: granularity,
		Unit:        "nAVAX",
		TotalBurned: strconv.FormatUint(total, 10),
		Series:      series,
	}})
}

// pchainTxFeesBurned is the all-time P-Chain transaction-fee burn in nAVAX.
func (s *Server) pchainTxFeesBurned(ctx context.Context) (uint64, error) {
	var total uint64
	err := s.conn.QueryRow(ctx, `SELECT sum(fee) FROM p_chain_tx_fees FINAL WHERE p_chain_id = 0`).Scan(&total)
	return total, err
}

// l1ValidatorFeesBurned is the all-time L1 validator fee burn in nAVAX, the
// same figure as total_l1_fees_paid.
func (s *Server) l1ValidatorFeesBurned(ctx context.Context) (uint64, error) {
	var total uint64
	err := s.conn.QueryRow(ctx, `SELECT toUInt64(sum(total_fees_paid)) FROM l1_fee_stats FINAL WHERE p_chain_id = 0`).Scan(&total)
	return total, err
}
