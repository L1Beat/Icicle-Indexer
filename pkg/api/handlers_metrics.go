package api

import (
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"icicle/pkg/metriccatalog"
)

// MetricDataPoint represents a single metric value at a point in time
type MetricDataPoint struct {
	Period time.Time `json:"period"`
	Value  uint64    `json:"value" example:"1234567"`
}

// MetricSeries represents a time series for a specific metric
type MetricSeries struct {
	ChainID     uint32            `json:"chain_id" example:"43114"`
	MetricName  string            `json:"metric_name" example:"tx_count"`
	Granularity string            `json:"granularity" example:"day"`
	Data        []MetricDataPoint `json:"data"`
}

// AvailableMetric represents a metric that has data
type AvailableMetric struct {
	MetricName    string    `json:"metric_name" example:"tx_count"`
	Granularities []string  `json:"granularities" example:"hour,day,week"`
	LatestPeriod  time.Time `json:"latest_period"`
	DataPoints    uint64    `json:"data_points" example:"365"`
	// What the metric measures.
	Description string `json:"description" example:"Top-level transactions."`
	// Unit of each value: txs, gas, gas_per_second, txs_per_second, wei, nAVAX,
	// USDC, addresses, contracts, messages, signers, bytes, blocks.
	Unit string `json:"unit" example:"txs"`
	// How values combine across periods. sum: add them up. running_total: total
	// from genesis through the end of each period, read the last one.
	// distinct_count: distinct items per period, not additive. average: a mean
	// within the period (a per-second rate or a per-transaction mean), not
	// additive. min, median, max: within the period, not additive.
	Aggregation string `json:"aggregation" enums:"sum,running_total,distinct_count,average,min,median,max" example:"sum"`
	// First UTC date with meaningful values, when later than the chain's genesis.
	Since string `json:"since,omitempty" example:"2026-12-14"`
	// Known caveat or defect, if any.
	Note string `json:"note,omitempty"`
}

// FeeStats represents L1 validation fee statistics
type FeeStats struct {
	SubnetID        string `json:"subnet_id" example:"2XDnKyAEr..."`
	TotalDeposited  uint64 `json:"total_deposited" example:"100000000000"`
	InitialDeposits uint64 `json:"initial_deposits" example:"80000000000"`
	TopUpDeposits   uint64 `json:"top_up_deposits" example:"20000000000"`
	TotalRefunded   uint64 `json:"total_refunded" example:"10000000000"`
	CurrentBalance  uint64 `json:"current_balance" example:"85000000000"`
	TotalFeesPaid   uint64 `json:"total_fees_paid" example:"5000000000"`
	DepositTxCount  uint32 `json:"deposit_tx_count" example:"15"`
	ValidatorCount  uint32 `json:"validator_count" example:"5"`
}

// FeeSummary represents aggregated totals across all L1 subnets
type FeeSummary struct {
	TotalDeposited uint64 `json:"total_deposited"`
	TotalRefunded  uint64 `json:"total_refunded"`
	TotalFeesPaid  uint64 `json:"total_fees_paid"`
	CurrentBalance uint64 `json:"current_balance"`
	SubnetCount    uint32 `json:"subnet_count"`
	ValidatorCount uint32 `json:"validator_count"`
}

// ChainMetrics represents aggregate statistics for a chain
type ChainMetrics struct {
	ChainID       uint32    `json:"chain_id" example:"43114"`
	ChainName     string    `json:"chain_name" example:"C-Chain"`
	LatestBlock   uint64    `json:"latest_block" example:"12345678"`
	TotalBlocks   uint64    `json:"total_blocks" example:"12345678"`
	TotalTxs      uint64    `json:"total_txs" example:"100000000"`
	LastBlockTime time.Time `json:"last_block_time"`
	AvgBlockTime  float64   `json:"avg_block_time_seconds" example:"2.0"`
	AvgGasUsed    float64   `json:"avg_gas_used" example:"500000"`
	TotalGasUsed  uint64    `json:"total_gas_used" example:"50000000000000"`
}

// handleFeeMetrics returns L1 validation fee statistics
// @Summary Get L1 fee statistics
// @Description Get aggregated fee statistics for L1 validators
// @Tags Metrics - Fees
// @Produce json
// @Param subnet_id query string false "Filter by subnet ID"
// @Param limit query int false "Number of results (max 100)" default(20)
// @Param offset query int false "Pagination offset" default(0)
// @Success 200 {object} Response{data=[]FeeStats,meta=Meta}
// @Failure 500 {object} ErrorResponse
// @Router /api/v1/metrics/fees [get]
func (s *Server) handleFeeMetrics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	limit, offset := getPagination(r)
	wantCount := getCountParam(r)

	subnetID := r.URL.Query().Get("subnet_id")

	fetchLimit := limit + 1

	var query string
	var args []interface{}

	if subnetID != "" {
		query = `
			SELECT
				subnet_id, total_deposited, initial_deposits, top_up_deposits,
				total_refunded, current_balance, total_fees_paid,
				deposit_tx_count, validator_count
			FROM l1_fee_stats FINAL
			WHERE subnet_id = ?
		`
		args = []interface{}{subnetID}
	} else {
		query = `
			SELECT
				subnet_id, total_deposited, initial_deposits, top_up_deposits,
				total_refunded, current_balance, total_fees_paid,
				deposit_tx_count, validator_count
			FROM l1_fee_stats FINAL
			ORDER BY total_fees_paid DESC, subnet_id
			LIMIT ? OFFSET ?
		`
		args = []interface{}{fetchLimit, offset}
	}

	rows, err := s.conn.Query(ctx, query, args...)
	if err != nil {
		writeInternalError(w, err.Error())
		return
	}
	defer rows.Close()

	stats := []FeeStats{}
	for rows.Next() {
		var f FeeStats
		if err := rows.Scan(
			&f.SubnetID, &f.TotalDeposited, &f.InitialDeposits, &f.TopUpDeposits,
			&f.TotalRefunded, &f.CurrentBalance, &f.TotalFeesPaid,
			&f.DepositTxCount, &f.ValidatorCount,
		); err != nil {
			writeInternalError(w, err.Error())
			return
		}
		stats = append(stats, f)
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, err.Error())
		return
	}

	stats, hasMore := trimResults(stats, limit)

	meta := &Meta{Limit: limit, Offset: offset, HasMore: hasMore}

	if wantCount && subnetID == "" {
		var total int64
		_ = s.conn.QueryRow(ctx, `SELECT toInt64(count()) FROM l1_fee_stats FINAL`).Scan(&total)
		meta.Total = total
	}

	// Always include summary totals across all subnets
	var summary FeeSummary
	_ = s.conn.QueryRow(ctx, `
		SELECT
			sum(total_deposited),
			sum(total_refunded),
			sum(total_fees_paid),
			sum(current_balance),
			toUInt32(count()),
			toUInt32(sum(validator_count))
		FROM l1_fee_stats FINAL
	`).Scan(
		&summary.TotalDeposited, &summary.TotalRefunded,
		&summary.TotalFeesPaid, &summary.CurrentBalance,
		&summary.SubnetCount, &summary.ValidatorCount,
	)

	writeJSON(w, http.StatusOK, struct {
		Data    interface{} `json:"data,omitempty"`
		Meta    *Meta       `json:"meta,omitempty"`
		Summary *FeeSummary `json:"summary,omitempty"`
	}{
		Data:    stats,
		Meta:    meta,
		Summary: &summary,
	})
}

// handleChainMetrics returns aggregate statistics for a chain
// @Summary Get chain statistics
// @Description Get aggregate statistics (block count, tx count, gas usage) for a chain
// @Tags Metrics - Chain
// @Produce json
// @Param chainId path int true "Chain ID"
// @Success 200 {object} Response{data=ChainMetrics}
// @Failure 400 {object} ErrorResponse
// @Failure 404 {object} ErrorResponse
// @Router /api/v1/metrics/evm/{chainId}/stats [get]
func (s *Server) handleChainMetrics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	chainID, err := getChainIDFromPath(r)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, ErrInvalidParameter, "Invalid chain_id")
		return
	}

	var m ChainMetrics
	m.ChainID = chainID

	// Get chain name from chain_status
	s.conn.QueryRow(ctx, `
		SELECT name FROM chain_status FINAL WHERE chain_id = ?
	`, chainID).Scan(&m.ChainName)

	// Get block stats
	err = s.conn.QueryRow(ctx, `
		SELECT
			toUInt64(max(block_number)) as latest_block,
			toUInt64(count()) as total_blocks,
			max(block_time) as last_block_time,
			ifNotFinite(avg(gas_used), 0) as avg_gas_used,
			toUInt64(sum(gas_used)) as total_gas_used
		FROM raw_blocks
		WHERE chain_id = ?
	`, chainID).Scan(&m.LatestBlock, &m.TotalBlocks, &m.LastBlockTime, &m.AvgGasUsed, &m.TotalGasUsed)

	if err != nil {
		slog.Error("Chain stats query failed", "chain_id", chainID, "error", err)
		writeNotFoundError(w, "Chain")
		return
	}
	// Aggregates over no rows still return one row of zeros, so an unindexed
	// chain id lands here rather than in the error branch above.
	if m.TotalBlocks == 0 {
		writeAPIError(w, http.StatusNotFound, ErrNotFound, "Chain not indexed")
		return
	}

	// Get transaction count
	s.conn.QueryRow(ctx, `
		SELECT count() FROM raw_txs WHERE chain_id = ?
	`, chainID).Scan(&m.TotalTxs)

	// Calculate average block time (last 1000 blocks)
	var avgBlockTimeSec float64
	s.conn.QueryRow(ctx, `
		SELECT
			ifNotFinite(toFloat64(dateDiff('millisecond', min(block_time), max(block_time))) / 1000.0 / count(), 0) as avg_block_time
		FROM (
			SELECT block_time
			FROM raw_blocks
			WHERE chain_id = ?
			ORDER BY block_number DESC
			LIMIT 1000
		)
	`, chainID).Scan(&avgBlockTimeSec)
	// encoding/json rejects NaN and Inf, which would turn the response into a 500.
	if !math.IsNaN(avgBlockTimeSec) && !math.IsInf(avgBlockTimeSec, 0) {
		m.AvgBlockTime = avgBlockTimeSec
	}

	writeJSON(w, http.StatusOK, Response{Data: m})
}

// handleListMetrics lists available metrics for a chain
// @Summary List available metrics
// @Description Lists the time series metrics that have data for a chain, with each metric's definition: description, unit, aggregation (how values combine across periods), and since/note where they apply.
// @Tags Metrics - Chain
// @Produce json
// @Param chainId path int true "Chain ID"
// @Success 200 {object} Response{data=[]AvailableMetric}
// @Failure 400 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Router /api/v1/metrics/evm/{chainId}/timeseries [get]
func (s *Server) handleListMetrics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	chainID, err := getChainIDFromPath(r)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, ErrInvalidParameter, "Invalid chain_id")
		return
	}

	query := `
		SELECT
			metric_name,
			groupArray(DISTINCT granularity) as granularities,
			max(period) as latest_period,
			count() as data_points
		FROM metrics FINAL
		WHERE chain_id = ?
		GROUP BY metric_name
		ORDER BY metric_name
	`

	rows, err := s.conn.Query(ctx, query, chainID)
	if err != nil {
		writeInternalError(w, err.Error())
		return
	}
	defer rows.Close()

	metrics := []AvailableMetric{}
	for rows.Next() {
		var m AvailableMetric
		if err := rows.Scan(&m.MetricName, &m.Granularities, &m.LatestPeriod, &m.DataPoints); err != nil {
			writeInternalError(w, err.Error())
			return
		}
		if info, ok := metriccatalog.Metrics[m.MetricName]; ok {
			m.Description, m.Unit, m.Aggregation = info.Description, info.Unit, info.Aggregation
			m.Since, m.Note = info.Since, info.Note
		}
		metrics = append(metrics, m)
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, Response{Data: metrics})
}

// handleGetMetric returns time series data for a specific metric
// @Summary Get metric time series
// @Description Get time series data for a specific metric with configurable granularity
// @Tags Metrics - Chain
// @Produce json
// @Param chainId path int true "Chain ID"
// @Param metric path string true "Metric name. The allowed names and their definitions are listed by /api/v1/metrics/evm/{chainId}/timeseries."
// @Param granularity query string false "Time granularity (hour, day, week, month)" default(day)
// @Param from query string false "Start time (date, RFC3339, or unix timestamp)"
// @Param to query string false "End time (date, RFC3339, or unix timestamp)"
// @Param limit query int false "Number of data points (max 1000)" default(100)
// @Success 200 {object} Response{data=MetricSeries}
// @Failure 400 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Router /api/v1/metrics/evm/{chainId}/timeseries/{metric} [get]
func (s *Server) handleGetMetric(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	chainID, err := getChainIDFromPath(r)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, ErrInvalidParameter, "Invalid chain_id")
		return
	}

	metricName := r.PathValue("metric")
	if metricName == "" {
		writeAPIError(w, http.StatusBadRequest, ErrInvalidParameter, "Metric name required")
		return
	}

	// Get granularity from query params (default: day)
	granularity := r.URL.Query().Get("granularity")
	if granularity == "" {
		granularity = "day"
	}

	// Validate granularity
	validGranularities := map[string]bool{"hour": true, "day": true, "week": true, "month": true}
	if !validGranularities[granularity] {
		writeAPIError(w, http.StatusBadRequest, ErrInvalidParameter, "Invalid granularity (use: hour, day, week, month)")
		return
	}

	// Optional time range filters (accepts: 2025-01-01, 2025-01-01T00:00:00Z, or unix timestamp)
	var fromTime, toTime time.Time
	if from := r.URL.Query().Get("from"); from != "" {
		fromTime = parseFlexibleTime(from)
	}
	if to := r.URL.Query().Get("to"); to != "" {
		toTime = parseFlexibleTime(to)
	}

	limit, _ := getPagination(r)
	if limit > 1000 {
		limit = 1000
	}

	// Build query
	query := `
		SELECT period, value
		FROM metrics FINAL
		WHERE chain_id = ?
		  AND metric_name = ?
		  AND granularity = ?
	`
	args := []interface{}{chainID, metricName, granularity}

	if !fromTime.IsZero() {
		query += " AND period >= ?"
		args = append(args, fromTime)
	}
	if !toTime.IsZero() {
		query += " AND period <= ?"
		args = append(args, toTime)
	}

	query += " ORDER BY period DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.conn.Query(ctx, query, args...)
	if err != nil {
		writeInternalError(w, err.Error())
		return
	}
	defer rows.Close()

	data := []MetricDataPoint{}
	for rows.Next() {
		var dp MetricDataPoint
		if err := rows.Scan(&dp.Period, &dp.Value); err != nil {
			writeInternalError(w, err.Error())
			return
		}
		data = append(data, dp)
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, err.Error())
		return
	}

	// Reverse to get chronological order
	for i, j := 0, len(data)-1; i < j; i, j = i+1, j-1 {
		data[i], data[j] = data[j], data[i]
	}

	result := MetricSeries{
		ChainID:     chainID,
		MetricName:  metricName,
		Granularity: granularity,
		Data:        data,
	}

	writeJSON(w, http.StatusOK, Response{Data: result})
}

// DailyFeeBurn represents the total fee burn for a single day
type DailyFeeBurn struct {
	Date             string                  `json:"date" example:"2025-01-15"`
	TotalFeesBurned  uint64                  `json:"total_fees_burned" example:"44236800"`
	ActiveValidators uint32                  `json:"active_validators" example:"5"`
	Validators       []ValidatorDailyFeeBurn `json:"validators,omitempty"`
}

// ValidatorDailyFeeBurn represents a single validator's fee burn for a day
type ValidatorDailyFeeBurn struct {
	ValidationID string `json:"validation_id" example:"2ZW6HUePB..."`
	NodeID       string `json:"node_id" example:"NodeID-P7oB2McjBGgW..."`
	FeesBurned   uint64 `json:"fees_burned" example:"44236800"`
	ActiveSecs   uint64 `json:"active_seconds" example:"86400"`
}

// handleDailyFeeBurn returns daily fee burn data for an L1 subnet, or summed
// across all L1s when subnet_id is omitted.
// @Summary Get daily fee burn
// @Description Get daily L1 validation fee burn computed from validator active periods (512 nAVAX/sec per validator). Omit subnet_id for network-wide totals.
// @Tags Metrics - Fees
// @Produce json
// @Param subnet_id query string false "Subnet ID (omit for all L1s)"
// @Param days query int false "Number of days (max 365)" default(90)
// @Param validators query string false "Include per-validator breakdown (true/false, requires subnet_id)"
// @Success 200 {object} Response{data=[]DailyFeeBurn}
// @Failure 400 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Router /api/v1/metrics/fees/daily [get]
func (s *Server) handleDailyFeeBurn(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	subnetID := r.URL.Query().Get("subnet_id")
	includeValidators := r.URL.Query().Get("validators") == "true"
	if subnetID == "" && includeValidators {
		writeAPIError(w, http.StatusBadRequest, ErrInvalidParameter, "validators=true requires subnet_id")
		return
	}

	// Without subnet_id, sum every L1 on the primary P-Chain (p_chain_id = 0),
	// like the other network-wide P-Chain stats.
	subnetFilter, filterArgs := "WHERE subnet_id = ?", []any{subnetID}
	if subnetID == "" {
		subnetFilter, filterArgs = "WHERE p_chain_id = 0", nil
	}

	days := 0 // 0 means "all" — computed from earliest validator
	if d := r.URL.Query().Get("days"); d != "" {
		if parsed, err := strconv.Atoi(d); err == nil && parsed > 0 {
			days = parsed
		}
	}
	if days > 365 {
		days = 365
	}

	// If no days specified (or 0), compute from earliest validator start
	if days == 0 {
		var earliest time.Time
		_ = s.conn.QueryRow(ctx, `
			SELECT min(start_time) FROM l1_validator_state FINAL `+subnetFilter+`
		`, filterArgs...).Scan(&earliest)
		if earliest.IsZero() {
			writeJSON(w, http.StatusOK, Response{Data: []DailyFeeBurn{}})
			return
		}
		days = int(time.Since(earliest).Hours()/24) + 1
	}
	// The per-validator breakdown returns one row per (day, validator), so it
	// keeps the 365-day cap even when the window defaults to full history.
	if includeValidators && days > 365 {
		days = 365
	}

	// Query: for each day, for each validator, compute active seconds on that day.
	// A validator is active from start_time until it gets disabled (refund block_time) or until now if still active.
	// Fee burn = active_seconds * 512 nAVAX/sec
	query := `
		WITH
		dates AS (
			SELECT toDate(now()) - number AS day
			FROM numbers(?)
		),
		refunds AS (
			SELECT validation_id, subnet_id, max(block_time) AS disable_time
			FROM l1_validator_refunds FINAL
			GROUP BY validation_id, subnet_id
		),
		validators AS (
			SELECT
				v.validation_id,
				v.node_id,
				v.start_time,
				if(v.active = true,
					now(),
					coalesce(r.disable_time, v.start_time)
				) AS end_time
			FROM (SELECT * FROM l1_validator_state FINAL ` + subnetFilter + `) v
			LEFT JOIN refunds r ON r.validation_id = v.validation_id AND r.subnet_id = v.subnet_id
		)
		SELECT
			d.day,
			v.validation_id,
			v.node_id,
			toUInt64(greatest(0,
				dateDiff('second',
					greatest(v.start_time, toDateTime64(d.day, 3, 'UTC')),
					least(v.end_time, toDateTime64(d.day + 1, 3, 'UTC'))
				)
			)) AS active_seconds
		FROM dates d
		CROSS JOIN validators v
		WHERE v.start_time < toDateTime64(d.day + 1, 3, 'UTC')
		  AND v.end_time > toDateTime64(d.day, 3, 'UTC')
		ORDER BY d.day ASC, active_seconds DESC
	`

	if !includeValidators {
		// No per-validator breakdown (always true network-wide): sum in
		// ClickHouse, one row per day rather than one per (day, validator).
		agg := `SELECT day, toUInt32(count()) AS validators, sum(active_seconds) AS secs
			FROM (` + query + `) GROUP BY day ORDER BY day ASC`
		rows, err := s.conn.Query(ctx, agg, append([]any{days}, filterArgs...)...)
		if err != nil {
			slog.Error("Daily fee burn query failed", "subnet_id", subnetID, "error", err)
			writeInternalError(w, err.Error())
			return
		}
		defer rows.Close()

		result := []DailyFeeBurn{}
		for rows.Next() {
			var day time.Time
			var validators uint32
			var activeSecs uint64
			if err := rows.Scan(&day, &validators, &activeSecs); err != nil {
				writeInternalError(w, err.Error())
				return
			}
			result = append(result, DailyFeeBurn{
				Date:             day.Format("2006-01-02"),
				TotalFeesBurned:  activeSecs * 512, // 512 nAVAX/sec
				ActiveValidators: validators,
			})
		}
		if err := rows.Err(); err != nil {
			writeInternalError(w, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, Response{Data: result})
		return
	}

	rows, err := s.conn.Query(ctx, query, append([]any{days}, filterArgs...)...)
	if err != nil {
		slog.Error("Daily fee burn query failed", "subnet_id", subnetID, "error", err)
		writeInternalError(w, err.Error())
		return
	}
	defer rows.Close()

	// Aggregate results by day
	type dayKey = string
	dayMap := make(map[dayKey]*DailyFeeBurn)
	dayOrder := []dayKey{}

	for rows.Next() {
		var day time.Time
		var validationID, nodeID string
		var activeSecs uint64

		if err := rows.Scan(&day, &validationID, &nodeID, &activeSecs); err != nil {
			writeInternalError(w, err.Error())
			return
		}

		dateStr := day.Format("2006-01-02")
		feesBurned := activeSecs * 512 // 512 nAVAX/sec

		entry, ok := dayMap[dateStr]
		if !ok {
			entry = &DailyFeeBurn{Date: dateStr}
			dayMap[dateStr] = entry
			dayOrder = append(dayOrder, dateStr)
		}

		entry.TotalFeesBurned += feesBurned
		entry.ActiveValidators++

		if includeValidators {
			entry.Validators = append(entry.Validators, ValidatorDailyFeeBurn{
				ValidationID: validationID,
				NodeID:       nodeID,
				FeesBurned:   feesBurned,
				ActiveSecs:   activeSecs,
			})
		}
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, err.Error())
		return
	}

	// Build ordered result
	result := make([]DailyFeeBurn, 0, len(dayOrder))
	for _, d := range dayOrder {
		result = append(result, *dayMap[d])
	}

	writeJSON(w, http.StatusOK, Response{Data: result})
}

// FeeBurnPoint is the transaction-fee burn for a single period.
// All amounts are nAVAX (1 nAVAX = 1e9 wei), returned as strings.
type FeeBurnPoint struct {
	Period            time.Time `json:"period"`
	TotalBurned       string    `json:"total_burned" example:"123456789"`       // nAVAX
	BaseFeeBurned     string    `json:"base_fee_burned" example:"100000000"`    // nAVAX
	PriorityFeeBurned string    `json:"priority_fee_burned" example:"23456789"` // nAVAX
}

// FeeBurnTotals is the all-time cumulative burn, nAVAX as strings.
type FeeBurnTotals struct {
	TotalBurned       string `json:"total_burned"`        // nAVAX
	BaseFeeBurned     string `json:"base_fee_burned"`     // nAVAX
	PriorityFeeBurned string `json:"priority_fee_burned"` // nAVAX
}

// FeeBurnResponse is the payload for the fee-burn endpoint.
type FeeBurnResponse struct {
	ChainID     uint32         `json:"chain_id" example:"43114"`
	Granularity string         `json:"granularity" example:"day"`
	Unit        string         `json:"unit" example:"nAVAX"`
	Cumulative  FeeBurnTotals  `json:"cumulative"`
	Series      []FeeBurnPoint `json:"series"`
}

// handleFeeBurn returns transaction-fee burn for a chain, split into total /
// base-fee / priority-tip, plus the all-time cumulative totals.
// @Summary Get transaction fee burn
// @Description Per-period (and cumulative) tx-fee burn. On the C-Chain 100% of the fee is burned. Amounts are nAVAX (1 nAVAX = 1e9 wei).
// @Tags Metrics - Fees
// @Produce json
// @Param chainId path int true "Chain ID (e.g. 43114 for C-Chain)"
// @Param granularity query string false "hour, day, week, or month" default(day)
// @Param from query string false "Start time (date, RFC3339, or unix timestamp)"
// @Param to query string false "End time (date, RFC3339, or unix timestamp)"
// @Param limit query int false "Number of periods (max 1000)" default(100)
// @Success 200 {object} Response{data=FeeBurnResponse}
// @Failure 400 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Router /api/v1/metrics/evm/{chainId}/fees/burned [get]
func (s *Server) handleFeeBurn(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	chainID, err := getChainIDFromPath(r)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, ErrInvalidParameter, "Invalid chain_id")
		return
	}

	granularity := r.URL.Query().Get("granularity")
	if granularity == "" {
		granularity = "day"
	}
	validGranularities := map[string]bool{"hour": true, "day": true, "week": true, "month": true}
	if !validGranularities[granularity] {
		writeAPIError(w, http.StatusBadRequest, ErrInvalidParameter, "Invalid granularity (use: hour, day, week, month)")
		return
	}

	var fromTime, toTime time.Time
	if from := r.URL.Query().Get("from"); from != "" {
		fromTime = parseFlexibleTime(from)
	}
	if to := r.URL.Query().Get("to"); to != "" {
		toTime = parseFlexibleTime(to)
	}

	limit, _ := getPagination(r)
	if limit > 1000 {
		limit = 1000
	}

	// One row per period; total and base summed from the two burn metrics.
	query := `
		SELECT
			period,
			sumIf(value, metric_name = 'fees_burned_total') AS total_navax,
			sumIf(value, metric_name = 'fees_burned_base')  AS base_navax
		FROM metrics FINAL
		WHERE chain_id = ?
		  AND granularity = ?
		  AND metric_name IN ('fees_burned_total', 'fees_burned_base')
	`
	args := []interface{}{chainID, granularity}
	if !fromTime.IsZero() {
		query += " AND period >= ?"
		args = append(args, fromTime)
	}
	if !toTime.IsZero() {
		query += " AND period <= ?"
		args = append(args, toTime)
	}
	query += " GROUP BY period ORDER BY period DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.conn.Query(ctx, query, args...)
	if err != nil {
		writeInternalError(w, err.Error())
		return
	}
	defer rows.Close()

	series := []FeeBurnPoint{}
	for rows.Next() {
		var period time.Time
		var total, base uint64
		if err := rows.Scan(&period, &total, &base); err != nil {
			writeInternalError(w, err.Error())
			return
		}
		var tip uint64
		if total > base {
			tip = total - base
		}
		series = append(series, FeeBurnPoint{
			Period:            period,
			TotalBurned:       strconv.FormatUint(total, 10),
			BaseFeeBurned:     strconv.FormatUint(base, 10),
			PriorityFeeBurned: strconv.FormatUint(tip, 10),
		})
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, err.Error())
		return
	}

	// Reverse to chronological order.
	for i, j := 0, len(series)-1; i < j; i, j = i+1, j-1 {
		series[i], series[j] = series[j], series[i]
	}

	// All-time cumulative from the day granularity (full coverage, fewest rows).
	var cumTotal, cumBase uint64
	cumQuery := `
		SELECT
			sumIf(value, metric_name = 'fees_burned_total') AS total_navax,
			sumIf(value, metric_name = 'fees_burned_base')  AS base_navax
		FROM metrics FINAL
		WHERE chain_id = ?
		  AND granularity = 'day'
		  AND metric_name IN ('fees_burned_total', 'fees_burned_base')
	`
	if err := s.conn.QueryRow(ctx, cumQuery, chainID).Scan(&cumTotal, &cumBase); err != nil {
		writeInternalError(w, err.Error())
		return
	}
	var cumTip uint64
	if cumTotal > cumBase {
		cumTip = cumTotal - cumBase
	}

	result := FeeBurnResponse{
		ChainID:     chainID,
		Granularity: granularity,
		Unit:        "nAVAX",
		Cumulative: FeeBurnTotals{
			TotalBurned:       strconv.FormatUint(cumTotal, 10),
			BaseFeeBurned:     strconv.FormatUint(cumBase, 10),
			PriorityFeeBurned: strconv.FormatUint(cumTip, 10),
		},
		Series: series,
	}

	writeJSON(w, http.StatusOK, Response{Data: result})
}

// cChainID is the Avalanche C-Chain EVM chain id.
const cChainID uint32 = 43114

// BurnedByChain holds the all-time burn per Avalanche chain, nAVAX strings.
// XChain is nil (null) until its fees are stored.
type BurnedByChain struct {
	PChain *string `json:"p_chain"`
	XChain *string `json:"x_chain"`
	CChain *string `json:"c_chain"`
}

// BurnedBySource splits the same total by what the AVAX was paid for, nAVAX
// strings.
type BurnedBySource struct {
	CChainTxFees           string `json:"c_chain_tx_fees" example:"5240644480070622"`
	CChainImportExportFees string `json:"c_chain_import_export_fees" example:"500000000000"`
	XChainTxFees           string `json:"x_chain_tx_fees" example:"4600000000000"`
	PChainTxFees           string `json:"p_chain_tx_fees" example:"789085028792"`
	L1ValidatorFees        string `json:"l1_validator_fees" example:"20437305768278"`
}

// NetworkBurnedTotal is the network-wide all-time AVAX burned with a P/X/C split.
type NetworkBurnedTotal struct {
	Unit        string         `json:"unit" example:"nAVAX"`
	TotalBurned string         `json:"total_burned" example:"5013452000000000"` // nAVAX
	ByChain     BurnedByChain  `json:"by_chain"`
	BySource    BurnedBySource `json:"by_source"`
	UpdatedAt   time.Time      `json:"updated_at"`
}

// handleNetworkBurnedTotal returns the network-wide all-time AVAX burned, split
// by chain and by source.
// @Summary Get network total AVAX burned
// @Description All-time AVAX burned across Avalanche, split P/X/C. Amounts are nAVAX (1 nAVAX = 1e9 wei). The P-Chain figure is its transaction fees plus L1 validator fees. The C-Chain figure is its EVM transaction fees plus the fees of imports and exports to other chains. The X-Chain figure is its transaction fees, null until they are stored.
// @Tags Metrics - Fees
// @Produce json
// @Success 200 {object} Response{data=NetworkBurnedTotal}
// @Failure 500 {object} ErrorResponse
// @Router /api/v1/metrics/burned/total [get]
func (s *Server) handleNetworkBurnedTotal(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// C-Chain all-time burn = sum of the daily fees_burned_total metric (nAVAX).
	var cTotal uint64
	var updatedAt time.Time
	err := s.conn.QueryRow(ctx, `
		SELECT sum(value) AS total_navax, max(computed_at) AS updated_at
		FROM metrics FINAL
		WHERE chain_id = ?
		  AND granularity = 'day'
		  AND metric_name = 'fees_burned_total'
	`, cChainID).Scan(&cTotal, &updatedAt)
	if err != nil {
		writeInternalError(w, err.Error())
		return
	}

	var atomicFees uint64
	if err := s.conn.QueryRow(ctx, `SELECT sum(fee) FROM c_chain_atomic_fees FINAL WHERE chain_id = ?`, cChainID).Scan(&atomicFees); err != nil {
		writeInternalError(w, err.Error())
		return
	}
	txFees, err := s.pchainTxFeesBurned(ctx)
	if err != nil {
		writeInternalError(w, err.Error())
		return
	}
	var xFees uint64
	if err := s.conn.QueryRow(ctx, `SELECT sum(fee) FROM x_chain_tx_fees FINAL`).Scan(&xFees); err != nil {
		writeInternalError(w, err.Error())
		return
	}
	l1Fees, err := s.l1ValidatorFeesBurned(ctx)
	if err != nil {
		writeInternalError(w, err.Error())
		return
	}

	cStr := strconv.FormatUint(cTotal+atomicFees, 10)
	pStr := strconv.FormatUint(txFees+l1Fees, 10)
	var xStr *string
	if xFees > 0 {
		v := strconv.FormatUint(xFees, 10)
		xStr = &v
	}
	resp := NetworkBurnedTotal{
		Unit:        "nAVAX",
		TotalBurned: strconv.FormatUint(cTotal+atomicFees+xFees+txFees+l1Fees, 10),
		ByChain: BurnedByChain{
			PChain: &pStr,
			XChain: xStr,
			CChain: &cStr,
		},
		BySource: BurnedBySource{
			CChainTxFees:           strconv.FormatUint(cTotal, 10),
			CChainImportExportFees: strconv.FormatUint(atomicFees, 10),
			XChainTxFees:           strconv.FormatUint(xFees, 10),
			PChainTxFees:           strconv.FormatUint(txFees, 10),
			L1ValidatorFees:        strconv.FormatUint(l1Fees, 10),
		},
		UpdatedAt: updatedAt,
	}

	writeJSON(w, http.StatusOK, Response{Data: resp})
}
