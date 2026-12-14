package cmd

import (
	"os"
	"strings"
	"testing"
)

// The recompute must use the live job's INSERT with the anti-join added to both
// trace branches and nothing else changed.
func TestRecomputeInsertSQLFromIndexerFile(t *testing.T) {
	b, err := os.ReadFile("../sql/evm_incremental/native_balances.sql")
	if err != nil {
		t.Fatal(err)
	}
	q, err := recomputeInsertSQL(string(b))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(q, "INSERT INTO native_balance_changes") || strings.Contains(q, ";") || strings.Contains(q, "--") {
		t.Fatalf("not a single clean INSERT:\n%s", q)
	}
	if n := strings.Count(q, "NOT IN (\n        SELECT tx_hash, trace_address FROM raw_trace_reverts"); n != 2 {
		t.Fatalf("anti-join applied %d times, want 2", n)
	}
	if !strings.Contains(q, "FROM raw_txs") {
		t.Fatal("gas branch missing")
	}
	if _, err := recomputeInsertSQL("INSERT INTO native_balance_changes SELECT 1"); err == nil {
		t.Fatal("a file without the reverted filters must be rejected")
	}
}

// Both trace branches count SELFDESTRUCT transfers, and the recompute keeps
// that filter: the beneficiary is credited and the destructed contract debited.
func TestNativeBalancesCountSelfdestruct(t *testing.T) {
	b, err := os.ReadFile("../sql/evm_incremental/native_balances.sql")
	if err != nil {
		t.Fatal(err)
	}
	q, err := recomputeInsertSQL(string(b))
	if err != nil {
		t.Fatal(err)
	}
	want := "call_type IN ('CALL', 'CREATE', 'CREATE2', 'SELFDESTRUCT')"
	if n := strings.Count(q, want); n != 2 {
		t.Fatalf("%s appears %d times in the INSERT, want 2 (deposit and withdrawal branches)", want, n)
	}
}

func TestBlockRuns(t *testing.T) {
	cases := []struct {
		in   []uint32
		want [][2]uint32
	}{
		{nil, nil},
		{[]uint32{7}, [][2]uint32{{7, 7}}},
		{[]uint32{1, 2, 3}, [][2]uint32{{1, 3}}},
		{[]uint32{1, 2, 4, 5, 9}, [][2]uint32{{1, 2}, {4, 5}, {9, 9}}},
		{[]uint32{0, 46385860, 46386228, 46386229}, [][2]uint32{{0, 0}, {46385860, 46385860}, {46386228, 46386229}}},
	}
	for _, c := range cases {
		got := blockRuns(c.in)
		if len(got) != len(c.want) {
			t.Fatalf("blockRuns(%v) = %v, want %v", c.in, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("blockRuns(%v) = %v, want %v", c.in, got, c.want)
			}
		}
	}
}

// The list query must match the sizing in L1B-53 (nested value frames sent by
// a currently negative address in a successful tx) plus every value-moving
// SELFDESTRUCT, both bounded to [from, to).
func TestNegativeSenderBlocksSQL(t *testing.T) {
	for _, want := range []string{
		"INSERT INTO revert_block_lists (list, block_number)",
		"SELECT wallet FROM native_balances WHERE chain_id = ? AND balance < 0",
		"AND from = address",
		"AND block_number >= ? AND block_number < ?",
		"AND value > 0",
		"AND length(trace_address) > 0",
		"AND tx_success",
		"AND call_type = 'SELFDESTRUCT'",
	} {
		if !strings.Contains(negativeSenderBlocksSQL, want) {
			t.Errorf("list query is missing %q", want)
		}
	}
	if n := strings.Count(negativeSenderBlocksSQL, "?"); n != 8 {
		t.Errorf("list query has %d placeholders, snapshotBlockList passes 8", n)
	}
	if n := strings.Count(negativeSenderBlocksSQL, "AND block_number >= ? AND block_number < ?"); n != 2 {
		t.Errorf("both branches must be bounded to [from, to), found %d bounds", n)
	}
	if strings.Contains(negativeSenderBlocksSQL, ";") {
		t.Error("list query must be a single statement")
	}
}

func TestFetchWorkers(t *testing.T) {
	for _, c := range []struct {
		opts RevertBackfillOptions
		want int
	}{
		{RevertBackfillOptions{Concurrency: 32}, 128},
		{RevertBackfillOptions{Concurrency: 32, FetchWorkers: 50}, 50},
		{RevertBackfillOptions{}, 4},
	} {
		if got := fetchWorkers(c.opts); got != c.want {
			t.Errorf("fetchWorkers(%+v) = %d, want %d", c.opts, got, c.want)
		}
	}
}
