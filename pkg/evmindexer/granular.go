package evmindexer

import (
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

var epoch = time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)

// processGranularMetrics checks and runs all granular metrics
func (r *IndexRunner) processGranularMetrics(latestBlockTime time.Time) {
	for _, metricFile := range r.granularMetrics {
		for _, granularity := range []string{"hour", "day", "week", "month"} {
			if strings.Contains(metricFile, "_snapshot") && granularity != "day" {
				continue
			}
			// Use just the metric filename for indexer name, granularity tracked separately
			indexerName := fmt.Sprintf("evm_metrics/%s", metricFile)

			watermark := r.getWatermarkWithGranularity(indexerName, granularity)

			// Initialize to epoch if never run
			lastPeriod := watermark.LastPeriod
			if lastPeriod.IsZero() {
				lastPeriod = epoch
			}

			// Calculate periods to process (cap batch size to avoid query timeouts)
			periods := getPeriodsToProcess(lastPeriod, latestBlockTime, granularity)
			if len(periods) == 0 {
				continue
			}
			const maxPeriodsPerBatch = 6
			if len(periods) > maxPeriodsPerBatch {
				periods = periods[:maxPeriodsPerBatch]
			}

			// Run metric
			start := time.Now()
			if err := r.runGranularMetric(metricFile, granularity, periods); err != nil {
				slog.Error("Failed to run granular metric, will retry next cycle", "chain_id", r.chainId, "indexer", indexerName, "granularity", granularity, "error", err)
				continue // Skip to next granularity, watermark not updated so will retry
			}
			elapsed := time.Since(start)
			slog.Info("Granular metric processed", "chain_id", r.chainId, "indexer", indexerName, "granularity", granularity, "periods", len(periods), "elapsed", elapsed)

			watermarkToSave := *watermark
			watermarkToSave.LastPeriod = periods[len(periods)-1]
			if err := r.saveWatermarkWithGranularity(indexerName, granularity, &watermarkToSave); err != nil {
				slog.Error("Failed to save watermark, will retry next cycle", "chain_id", r.chainId, "indexer", indexerName, "granularity", granularity, "error", err)
				// Leave in-memory watermark unchanged so the next cycle retries the range.
				continue
			}
			watermark.LastPeriod = watermarkToSave.LastPeriod
		}
	}
}

// RebuildGranularMetric recomputes a metric for every period from the one that
// holds since up to its watermark. Later periods are left to the live indexer, so
// it can run alongside. Each query covers a week or one period, whichever is
// longer, to stay inside the connection's time and memory limits.
func RebuildGranularMetric(conn driver.Conn, sqlDir string, chainID uint32, metricFile string, since time.Time) error {
	r := &IndexRunner{chainId: chainID, conn: conn, sqlDir: sqlDir, watermarks: make(map[string]*Watermark)}
	if err := r.loadWatermarks(); err != nil {
		return err
	}
	for _, granularity := range []string{"hour", "day", "week", "month"} {
		last := r.getWatermarkWithGranularity("evm_metrics/"+metricFile, granularity).LastPeriod
		first := toStartOfPeriod(since.UTC(), granularity)
		if last.IsZero() || last.Before(first) {
			slog.Info("Metric rebuild: nothing processed in range", "metric", metricFile, "granularity", granularity)
			continue
		}
		start := time.Now()
		for _, periods := range rebuildBatches(first, last, granularity) {
			if err := r.runGranularMetric(metricFile, granularity, periods); err != nil {
				return fmt.Errorf("%s %s from %s: %w", metricFile, granularity, periods[0].Format(time.RFC3339), err)
			}
		}
		slog.Info("Metric rebuilt", "metric", metricFile, "granularity", granularity, "from", first, "through", last, "elapsed", time.Since(start).Round(time.Second))
	}
	return nil
}

// rebuildBatches splits the periods first..last (inclusive) into runs of at most
// a week, or one period if that is longer.
func rebuildBatches(first, last time.Time, granularity string) [][]time.Time {
	size := max(1, int(7*24*time.Hour/getPeriodDuration(granularity)))
	var out [][]time.Time
	for p := first; !p.After(last); p = nextPeriod(p, granularity) {
		if n := len(out); n > 0 && len(out[n-1]) < size {
			out[n-1] = append(out[n-1], p)
		} else {
			out = append(out, []time.Time{p})
		}
	}
	return out
}

// runGranularMetric executes a single granular metric for given periods
func (r *IndexRunner) runGranularMetric(metricFile string, granularity string, periods []time.Time) error {
	firstPeriod := periods[0]
	lastPeriod := nextPeriod(periods[len(periods)-1], granularity) // exclusive end

	// Template parameters (string replacement)
	templateParams := []struct{ key, value string }{
		{"{chain_id}", fmt.Sprintf("%d", r.chainId)},
		{"{granularity}", granularity},
		{"{granularityCamelCase}", capitalize(granularity)},
	}

	// Bind parameters (native ClickHouse parameter binding for WHERE clauses)
	bindParams := map[string]interface{}{
		"chain_id":     r.chainId,
		"first_period": firstPeriod,
		"last_period":  lastPeriod,
	}

	filename := fmt.Sprintf("evm_metrics/%s.sql", metricFile)
	return executeSQLFile(r.conn, r.sqlDir, filename, templateParams, bindParams)
}
