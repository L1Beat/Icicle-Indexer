package api

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"time"

	"icicle/pkg/l1fees"
)

// BurnedPoint is all the AVAX burned in one period, nAVAX strings.
type BurnedPoint struct {
	Period      time.Time      `json:"period"`
	TotalBurned string         `json:"total_burned" example:"1218473025519"`
	BySource    BurnedBySource `json:"by_source"`
}

// BurnedSeries is the payload for the network burn series.
type BurnedSeries struct {
	Granularity string        `json:"granularity" example:"day"`
	Unit        string        `json:"unit" example:"nAVAX"`
	Through     string        `json:"through" example:"2026-12-29"` // Last day included
	Series      []BurnedPoint `json:"series"`
}

const (
	burnCTx = iota
	burnCAtomic
	burnXTx
	burnPTx
	burnL1Validators
	burnSources
)

// dayBurn is the nAVAX burned on one UTC day, by source.
type dayBurn struct {
	Day    time.Time
	Burned [burnSources]uint64
}

type dailyBurnResult struct {
	days   []dayBurn
	xFirst time.Time
}

// dailyBurn returns every day with a burn, oldest first, through the last day
// the C-Chain metric covers. The other sources already have part of the days
// after it, which would show as a drop. xFirst is the first day with X-Chain
// fees, see xChainFees.
func (s *Server) dailyBurn(ctx context.Context) (days []dayBurn, xFirst time.Time, err error) {
	v, err := s.burnCache.get(ctx, "daily", func(ctx context.Context) (interface{}, error) {
		rows, err := s.conn.Query(ctx, `
			SELECT toDateTime(toStartOfDay(period), 'UTC') AS day, toUInt8(?) AS source, sum(value) AS burned
			FROM metrics FINAL
			WHERE chain_id = ? AND granularity = 'day' AND metric_name = 'fees_burned_total'
			GROUP BY day
			UNION ALL
			SELECT toDateTime(toStartOfDay(block_time), 'UTC') AS day, toUInt8(?), sum(fee)
			FROM c_chain_atomic_fees FINAL WHERE chain_id = ? GROUP BY day
			UNION ALL
			SELECT toDateTime(toStartOfDay(block_time), 'UTC') AS day, toUInt8(?), sum(fee)
			FROM x_chain_tx_fees FINAL GROUP BY day
			UNION ALL
			SELECT toDateTime(toStartOfDay(block_time), 'UTC') AS day, toUInt8(?), sum(fee)
			FROM p_chain_tx_fees FINAL WHERE p_chain_id = 0 GROUP BY day`,
			burnCTx, cChainID, burnCAtomic, cChainID, burnXTx, burnPTx)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		byDay := map[time.Time]*dayBurn{}
		add := func(day time.Time, source int, burned uint64) {
			if byDay[day] == nil {
				byDay[day] = &dayBurn{Day: day}
			}
			byDay[day].Burned[source] += burned
		}
		var last, xFirst time.Time
		for rows.Next() {
			var day time.Time
			var source uint8
			var burned uint64
			if err := rows.Scan(&day, &source, &burned); err != nil {
				return nil, err
			}
			day = day.UTC()
			add(day, int(source), burned)
			if source == burnXTx && (xFirst.IsZero() || day.Before(xFirst)) {
				xFirst = day
			}
			if source == burnCTx && day.After(last) {
				last = day
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		validators, err := s.l1Validators(ctx)
		if err != nil {
			return nil, err
		}
		for _, v := range validators {
			for _, span := range v.Spans {
				span.EachDay(func(day time.Time, seconds uint64) { add(day, burnL1Validators, seconds*l1fees.Rate) })
			}
		}
		complete := xChainFees(xFirst, 0) != nil
		days := []dayBurn{}
		for day, b := range byDay {
			if !complete {
				b.Burned[burnXTx] = 0
			}
			if !day.After(last) && b.Burned != [burnSources]uint64{} {
				days = append(days, *b)
			}
		}
		slices.SortFunc(days, func(a, b dayBurn) int { return a.Day.Compare(b.Day) })
		return dailyBurnResult{days, xFirst}, nil
	})
	if err != nil {
		return nil, time.Time{}, err
	}
	res := v.(dailyBurnResult)
	return res.days, res.xFirst, nil
}

// burnPeriodStart returns the start of the day, week (Sunday, like the other
// metrics) or month that day is in.
func burnPeriodStart(day time.Time, granularity string) time.Time {
	switch granularity {
	case "week":
		return day.AddDate(0, 0, -int(day.Weekday()))
	case "month":
		return day.AddDate(0, 0, 1-day.Day())
	}
	return day
}

// handleBurnedSeries returns all AVAX burned on Avalanche per period.
// @Summary Get network AVAX burned over time
// @Description All AVAX burned across Avalanche per day, week or month, split by source like /metrics/burned/total: C-Chain transactions, C-Chain imports and exports, X-Chain transactions, P-Chain transactions and L1 validator fees. Amounts are nAVAX (1 nAVAX = 1e9 wei). Days are UTC, weeks start on Sunday. The series ends with the last complete day (through), so the latest week or month can be partial and the all-time total is slightly higher than the sum. X-Chain fees are null and not in the totals until their whole history is stored. Before 25 April 2023 the X-Chain recorded no times: its totals are exact, but the days are worked out from transfers to and from the other chains. Oldest first, periods without a burn are omitted. Cached for 5 minutes.
// @Tags Metrics - Fees
// @Produce json
// @Param granularity query string false "day, week, or month" default(day)
// @Param from query string false "First period start (date, RFC3339, or unix timestamp)"
// @Param to query string false "Last period start (date, RFC3339, or unix timestamp)"
// @Param limit query int false "Number of latest periods (max 5000)" default(100)
// @Success 200 {object} Response{data=BurnedSeries}
// @Failure 400 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Router /api/v1/metrics/burned/timeseries [get]
func (s *Server) handleBurnedSeries(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	granularity := q.Get("granularity")
	if granularity == "" {
		granularity = "day"
	}
	if !slices.Contains([]string{"day", "week", "month"}, granularity) {
		writeAPIError(w, http.StatusBadRequest, ErrInvalidParameter, "Invalid granularity (use: day, week, month)")
		return
	}
	var from, to time.Time
	for param, t := range map[string]*time.Time{"from": &from, "to": &to} {
		if v := q.Get(param); v != "" {
			if *t = parseFlexibleTime(v); t.IsZero() {
				writeAPIError(w, http.StatusBadRequest, ErrInvalidParameter, "Invalid "+param+" time")
				return
			}
		}
	}
	limit := 100
	if q.Get("limit") != "" {
		limit, _ = getPaginationWithCap(r, 5000)
	}

	days, xFirst, err := s.dailyBurn(r.Context())
	if err != nil {
		writeInternalError(w, err.Error())
		return
	}
	var periods []dayBurn
	for _, d := range days {
		p := burnPeriodStart(d.Day, granularity)
		if p.Before(from) || (!to.IsZero() && p.After(to)) {
			continue
		}
		if n := len(periods); n == 0 || !periods[n-1].Day.Equal(p) {
			periods = append(periods, dayBurn{Day: p})
		}
		for i, v := range d.Burned {
			periods[len(periods)-1].Burned[i] += v
		}
	}
	periods = periods[max(0, len(periods)-limit):]

	resp := BurnedSeries{Granularity: granularity, Unit: "nAVAX", Series: make([]BurnedPoint, 0, len(periods))}
	if len(days) > 0 {
		resp.Through = days[len(days)-1].Day.Format(time.DateOnly)
	}
	for _, p := range periods {
		var total uint64
		for _, v := range p.Burned {
			total += v
		}
		str := func(source int) string { return strconv.FormatUint(p.Burned[source], 10) }
		resp.Series = append(resp.Series, BurnedPoint{
			Period:      p.Day,
			TotalBurned: strconv.FormatUint(total, 10),
			BySource: BurnedBySource{
				CChainTxFees:           str(burnCTx),
				CChainImportExportFees: str(burnCAtomic),
				XChainTxFees:           xChainFees(xFirst, p.Burned[burnXTx]),
				PChainTxFees:           str(burnPTx),
				L1ValidatorFees:        str(burnL1Validators),
			},
		})
	}
	writeJSON(w, http.StatusOK, Response{Data: resp})
}
