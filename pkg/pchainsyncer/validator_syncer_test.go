package pchainsyncer

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ava-labs/avalanchego/ids"
	"github.com/stretchr/testify/require"

	"icicle/pkg/chwrapper"
	"icicle/pkg/pchainrpc"
)

// TestEndedValidatorsAgainstClickHouse checks that a subnet's last validator is
// marked as ended once the node returns an empty list, and that no other kind
// of answer ends validators. It needs a throwaway server:
//
//	ICICLE_TEST_CLICKHOUSE=127.0.0.1:19000 go test ./pkg/pchainsyncer -run AgainstClickHouse
func TestEndedValidatorsAgainstClickHouse(t *testing.T) {
	addr := os.Getenv("ICICLE_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("ICICLE_TEST_CLICKHOUSE not set")
	}
	ctx := context.Background()
	admin, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}})
	require.NoError(t, err)
	defer admin.Close()
	const db = "icicle_ended_validators_test"
	require.NoError(t, admin.Exec(ctx, "DROP DATABASE IF EXISTS "+db))
	require.NoError(t, admin.Exec(ctx, "CREATE DATABASE "+db))
	defer func() { _ = admin.Exec(ctx, "DROP DATABASE "+db) }()
	conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Database: db}})
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, chwrapper.CreateTables(conn))

	var result string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%s}`, result)
	}))
	defer srv.Close()
	vs := NewValidatorSyncer(ValidatorSyncerConfig{},
		pchainrpc.NewFetcher(pchainrpc.FetcherOptions{RpcURL: srv.URL}), conn)

	subnet, other := ids.GenerateTestID(), ids.GenerateTestID()
	primary, err := ids.FromString(primaryNetworkSubnetID)
	require.NoError(t, err)
	for _, id := range []ids.ID{subnet, other, primary} {
		require.NoError(t, InsertValidatorStates(ctx, conn, 0, []*pchainrpc.ValidatorState{{
			SubnetID: id, ValidationID: ids.GenerateTestID(), NodeID: ids.GenerateTestNodeID(),
			Weight: 1000, StartTime: time.Unix(1766520424, 0), EndTime: time.Unix(1796738400, 0), Active: true,
		}}))
	}
	active := func(id ids.ID) (n uint64) {
		t.Helper()
		require.NoError(t, conn.QueryRow(ctx,
			"SELECT countIf(active) FROM l1_validator_state FINAL WHERE subnet_id = ?", id.String()).Scan(&n))
		return n
	}

	// Answers that do not say the validators left.
	for _, r := range []string{`{}`, `{"validators":null}`, `{"validators":[{"nodeID":"bad"}]}`} {
		result = r
		_, err := vs.syncSubnetValidators(ctx, subnet)
		require.Error(t, err, r)
		require.EqualValues(t, 1, active(subnet), r)
	}

	result = `{"validators":[]}`
	_, err = vs.syncSubnetValidators(ctx, primary)
	require.Error(t, err)
	require.EqualValues(t, 1, active(primary))

	time.Sleep(5 * time.Millisecond) // last_updated picks the newer row
	n, err := vs.syncSubnetValidators(ctx, subnet)
	require.NoError(t, err)
	require.Zero(t, n)
	require.Zero(t, active(subnet))
	require.EqualValues(t, 1, active(other))
}
