package pchainrpc

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/ava-labs/avalanchego/ids"
	"github.com/ava-labs/avalanchego/utils/formatting"
	"github.com/ava-labs/avalanchego/vms/platformvm/block"
	"github.com/ava-labs/avalanchego/vms/platformvm/txs"
	"github.com/stretchr/testify/require"
)

// Pre-Banff blocks carry no time. They must get the time of the last
// AdvanceTimeTx, also when it is far below the fetched range, never a guess.
func TestFetchBlockRangeJSON_PreBanffTimes(t *testing.T) {
	const last = 306
	blocks := map[uint64][]byte{}
	add := func(blk block.Block, err error) {
		require.NoError(t, err)
		blocks[blk.Height()] = blk.Bytes()
	}
	newTx := func(utx txs.UnsignedTx) *txs.Tx {
		tx := &txs.Tx{Unsigned: utx}
		require.NoError(t, tx.Initialize(txs.Codec))
		return tx
	}
	advance := func(h uint64, at uint64) {
		blk, err := block.NewApricotProposalBlock(ids.Empty, h, newTx(&txs.AdvanceTimeTx{Time: at}))
		add(blk, err)
	}
	reward := func(h uint64) {
		blk, err := block.NewApricotProposalBlock(ids.Empty, h, newTx(&txs.RewardValidatorTx{TxID: ids.GenerateTestID()}))
		add(blk, err)
	}
	for h := uint64(1); h <= last; h++ {
		blk, err := block.NewApricotCommitBlock(ids.Empty, h)
		add(blk, err)
	}
	reward(2)
	advance(3, 1600740000)
	reward(300) // the clock last moved 297 blocks below
	advance(302, 1600750000)
	reward(304)
	// Proposed but rejected by the next block, so the clock does not move.
	advance(200, 1600745000)
	blk, err := block.NewApricotAbortBlock(ids.Empty, 201)
	add(blk, err)
	banff, err := block.NewBanffCommitBlock(time.Unix(1666108804, 0), ids.Empty, 306)
	add(banff, err)

	failAt := uint64(0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Params struct {
				Height json.RawMessage `json:"height"`
			} `json:"params"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		raw := string(req.Params.Height)
		if s, err := strconv.Unquote(raw); err == nil {
			raw = s
		}
		h, err := strconv.ParseUint(raw, 10, 64)
		require.NoError(t, err)
		if h == failAt {
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"unavailable"}}`))
			return
		}
		enc, err := formatting.Encode(formatting.Hex, blocks[h])
		require.NoError(t, err)
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1,
			"result": map[string]any{"block": enc, "encoding": "hex"}})
	}))
	defer srv.Close()
	f := NewFetcher(FetcherOptions{RpcURL: srv.URL, MaxRetries: 1, RetryDelay: time.Millisecond})
	defer f.Close()

	// The proposal itself (302) still has the old time, as in Avalanche's Data API.
	want := map[uint64]int64{299: 1600740000, 300: 1600740000, 301: 1600740000, 302: 1600740000,
		303: 1600750000, 304: 1600750000, 305: 1600750000, 306: 1666108804}
	got, err := f.FetchBlockRangeJSON(299, last)
	require.NoError(t, err)
	require.Len(t, got, len(want))
	for _, b := range got {
		require.Equal(t, want[b.Height], b.Timestamp.Unix(), "block %d", b.Height)
		for _, tx := range b.Transactions {
			require.Equal(t, want[b.Height], tx.BlockTime.Unix(), "tx in block %d", b.Height)
		}
	}

	// Before the first AdvanceTimeTx the clock stood at genesis.
	got, err = f.FetchBlockRangeJSON(1, 3)
	require.NoError(t, err)
	require.Equal(t, mainnetGenesisTime.Unix(), got[1].Transactions[0].BlockTime.Unix())
	require.Equal(t, mainnetGenesisTime.Unix(), got[2].Transactions[0].BlockTime.Unix())

	// The rejected proposal inside the range, and right before it.
	for _, from := range []int64{199, 200, 201, 202} {
		got, err = f.FetchBlockRangeJSON(from, 203)
		require.NoError(t, err)
		for _, b := range got {
			require.Equal(t, int64(1600740000), b.Timestamp.Unix(), "block %d from %d", b.Height, from)
		}
	}
	// The commit right after the range start decides too.
	got, err = f.FetchBlockRangeJSON(303, 303)
	require.NoError(t, err)
	require.Equal(t, int64(1600750000), got[0].Timestamp.Unix())

	single, err := f.FetchBlockRange(300, 300)
	require.NoError(t, err)
	require.Equal(t, int64(1600740000), single[0].Transactions[0].BlockTime.Unix())

	// A block that can't be read could hold the AdvanceTimeTx, so no time is stored.
	failAt = 150
	_, err = f.FetchBlockRangeJSON(299, last)
	require.ErrorContains(t, err, "block 150")
}
