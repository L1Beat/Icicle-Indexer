package metriccatalog

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	// 'tx_count' as metric_name
	namedRE = regexp.MustCompile(`(?i)'([a-z0-9_]+)'\s+as\s+metric_name`)
	// ('gas_limit', gl) inside an ARRAY JOIN list
	tupleRE = regexp.MustCompile(`\('([a-z0-9_]+)',\s*[a-z_]+\)`)
	// if(..., 'primary', 'l1') AS grp: the labels used by concat(m.1, '_', grp)
	groupRE = regexp.MustCompile(`'([a-z0-9]+)',\s*'([a-z0-9]+)'\)\s+AS\s+grp`)
)

// sqlMetricNames reads every metric name the indexer's SQL files write into
// the metrics table.
func sqlMetricNames(t *testing.T) map[string]string {
	t.Helper()
	files, err := filepath.Glob("../../sql/evm_metrics/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("no metric SQL files found: %v", err)
	}
	names := map[string]string{}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		sql := string(raw)
		if !strings.Contains(sql, "INSERT INTO metrics ") {
			continue // stablecoin_* files write stablecoin_metrics
		}
		file := filepath.Base(f)
		for _, m := range namedRE.FindAllStringSubmatch(sql, -1) {
			names[m[1]] = file
		}
		tuples := tupleRE.FindAllStringSubmatch(sql, -1)
		if strings.Contains(sql, "concat(m.1, '_', grp)") {
			var groups []string
			for _, g := range groupRE.FindAllStringSubmatch(sql, -1) {
				groups = append(groups, g[1], g[2])
			}
			if len(groups) == 0 {
				t.Fatalf("%s builds names with concat(m.1, '_', grp) but its group labels were not found", file)
			}
			for _, m := range tuples {
				for _, g := range groups {
					names[m[1]+"_"+g] = file
				}
			}
			continue
		}
		for _, m := range tuples {
			names[m[1]] = file
		}
	}
	return names
}

func TestEverySQLMetricIsCatalogued(t *testing.T) {
	names := sqlMetricNames(t)
	for name, file := range names {
		if _, ok := Metrics[name]; !ok {
			t.Errorf("%s writes metric %q, which has no entry in metriccatalog.Metrics", file, name)
		}
	}
	for name := range Metrics {
		if _, ok := names[name]; !ok {
			t.Errorf("metriccatalog has %q, but no sql/evm_metrics file writes it", name)
		}
	}
}

func TestEntriesComplete(t *testing.T) {
	valid := map[string]bool{Sum: true, RunningTotal: true, DistinctCount: true, Average: true, Min: true, Median: true, Max: true}
	date := regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	for name, m := range Metrics {
		if m.Description == "" || m.Unit == "" {
			t.Errorf("%s: description and unit are required", name)
		}
		if !valid[m.Aggregation] {
			t.Errorf("%s: unknown aggregation %q", name, m.Aggregation)
		}
		if m.Since != "" && !date.MatchString(m.Since) {
			t.Errorf("%s: since %q is not YYYY-MM-DD", name, m.Since)
		}
	}
}
