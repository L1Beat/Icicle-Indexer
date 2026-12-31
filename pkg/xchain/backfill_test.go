package xchain

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ava-labs/avalanchego/ids"
	"github.com/ava-labs/avalanchego/snow/engine/avalanche/vertex"
	"github.com/ava-labs/avalanchego/vms/avm/fxs"
	"github.com/ava-labs/avalanchego/vms/avm/txs"
	"github.com/ava-labs/avalanchego/vms/components/avax"
	"github.com/ava-labs/avalanchego/vms/secp256k1fx"
	"github.com/stretchr/testify/require"

	"icicle/pkg/atomictx"
)

// fakeDAG serves vertices like a node, three to an answer.
type fakeDAG struct {
	t     *testing.T
	codec txs.Parser
	vtxs  map[ids.ID]vertex.StatelessVertex
	nonce uint64
	// extra is added to every answer.
	extra []byte
}

var testChain = ids.ID{'x'}

func newFakeDAG(t *testing.T) *fakeDAG {
	p, err := txs.NewParser([]fxs.Fx{&secp256k1fx.Fx{}})
	require.NoError(t, err)
	return &fakeDAG{t: t, codec: p, vtxs: map[ids.ID]vertex.StatelessVertex{}}
}

// tx makes a transaction that burns fee. It imports from the given tx, if any.
func (d *fakeDAG) tx(fee uint64, from ids.ID) *txs.Tx {
	d.nonce++
	asset := avax.Asset{ID: atomictx.MainnetAVAXAssetID}
	in := &avax.TransferableInput{
		UTXOID: avax.UTXOID{TxID: from, OutputIndex: uint32(d.nonce)}, Asset: asset,
		In: &secp256k1fx.TransferInput{Amt: 1000 + fee, Input: secp256k1fx.Input{SigIndices: []uint32{0}}},
	}
	base := txs.BaseTx{BaseTx: avax.BaseTx{NetworkID: 1, BlockchainID: testChain, Outs: []*avax.TransferableOutput{
		{Asset: asset, Out: &secp256k1fx.TransferOutput{Amt: 1000}},
		{Asset: avax.Asset{ID: ids.ID{'j'}}, Out: &secp256k1fx.TransferOutput{Amt: 5000}},
	}}}
	tx := &txs.Tx{}
	if from == ids.Empty {
		base.Ins = []*avax.TransferableInput{in}
		tx.Unsigned = &base
	} else {
		tx.Unsigned = &txs.ImportTx{BaseTx: base, SourceChain: ids.ID{'c'}, ImportedIns: []*avax.TransferableInput{in}}
	}
	require.NoError(d.t, tx.Initialize(d.codec.Codec()))
	return tx
}

func (d *fakeDAG) vertex(height uint64, parents []ids.ID, list ...*txs.Tx) ids.ID {
	raw := make([][]byte, len(list))
	for i, tx := range list {
		raw[i] = tx.Bytes()
	}
	var v vertex.StatelessVertex
	var err error
	if len(list) == 0 {
		v, err = vertex.BuildStopVertex(testChain, height, parents)
	} else {
		v, err = vertex.Build(testChain, height, parents, raw)
	}
	require.NoError(d.t, err)
	d.vtxs[v.ID()] = v
	return v.ID()
}

func (d *fakeDAG) get(_ context.Context, id ids.ID) ([][]byte, error) {
	var out [][]byte
	queue := []ids.ID{id}
	for len(queue) > 0 && len(out) < 3 {
		v, ok := d.vtxs[queue[0]]
		if !ok {
			return nil, fmt.Errorf("no vertex %s", queue[0])
		}
		out = append(out, v.Bytes())
		queue = append(queue[1:], v.ParentIDs()...)
	}
	if d.extra != nil {
		out = append(out, d.extra)
	}
	return out, nil
}

func TestWalk(t *testing.T) {
	ctx := context.Background()
	d := newFakeDAG(t)
	first, shared := d.tx(1, ids.Empty), d.tx(2, ids.Empty)
	a := d.vertex(0, nil, first)
	parents := []ids.ID{a}
	for h := uint64(1); h <= 5; h++ { // two branches that keep crossing
		l := d.vertex(h, parents, d.tx(10, ids.Empty))
		r := d.vertex(h, parents, d.tx(10, ids.Empty), shared)
		parents = []ids.ID{l, r}
	}
	last := d.vertex(6, parents)

	dag, err := walk(ctx, d.get, testChain, last, "")
	require.NoError(t, err)
	require.Len(t, dag, 12)
	require.Equal(t, first.ID(), dag[0].txs[0].id)
	require.EqualValues(t, 1, dag[0].txs[0].fee)
	require.Equal(t, "BaseTx", dag[0].txs[0].kind)
	require.Empty(t, dag[0].parents)
	for i, v := range dag[1:] {
		require.NotEmpty(t, v.parents)
		for _, p := range v.parents {
			require.Equal(t, v.height-1, dag[p].height, i)
		}
	}

	_, err = walk(ctx, d.get, ids.ID{'y'}, last, "")
	require.ErrorContains(t, err, "is of chain")
	other, err := vertex.Build(testChain, 3, nil, [][]byte{d.tx(1, ids.Empty).Bytes()})
	require.NoError(t, err)
	d.extra = other.Bytes()
	_, err = walk(ctx, d.get, testChain, last, "")
	require.ErrorContains(t, err, "nothing refers to")
	_, err = walk(ctx, func(context.Context, ids.ID) ([][]byte, error) { return nil, nil }, testChain, last, "")
	require.ErrorContains(t, err, "does not have it")
	d.extra = nil
	delete(d.vtxs, a)
	_, err = walk(ctx, d.get, testChain, last, "")
	require.ErrorContains(t, err, "no vertex")
}

// Vertex yZkMmUv7XboktWBbHBkWLHMCQuWWcTxPVquySGrADmz9uqnA6 claims the height of
// one of its parents.
func TestWalkWrongHeight(t *testing.T) {
	d := newFakeDAG(t)
	a := d.vertex(0, nil, d.tx(1, ids.Empty))
	b := d.vertex(1, []ids.ID{a}, d.tx(2, ids.Empty))
	c := d.vertex(1, []ids.ID{a, b}, d.tx(3, ids.Empty))
	e := d.vertex(0, []ids.ID{c}, d.tx(4, ids.Empty))
	dag, err := walk(context.Background(), d.get, testChain, d.vertex(9, []ids.ID{e}), "")
	require.NoError(t, err)
	require.Len(t, dag, 5)
	for i, v := range dag {
		require.EqualValues(t, i, v.height)
		for _, p := range v.parents {
			require.Less(t, int(p), i)
		}
	}
}

func TestWalkContinues(t *testing.T) {
	ctx := context.Background()
	d := newFakeDAG(t)
	var last ids.ID
	var parents []ids.ID
	for h := range uint64(20) {
		last = d.vertex(h, parents, d.tx(h, ids.Empty))
		parents = []ids.ID{last}
	}
	want, err := walk(ctx, d.get, testChain, last, "")
	require.NoError(t, err)

	file := filepath.Join(t.TempDir(), "vertices")
	requests := 0
	get := func(limit int) ancestry {
		requests = 0
		return func(ctx context.Context, id ids.ID) ([][]byte, error) {
			if requests == limit {
				return nil, errors.New("node is gone")
			}
			requests++
			return d.get(ctx, id)
		}
	}
	_, err = walk(ctx, get(3), testChain, last, file) // 9 vertices
	require.ErrorContains(t, err, "node is gone")
	info, err := os.Stat(file)
	require.NoError(t, err)
	require.NoError(t, os.Truncate(file, info.Size()-5)) // the 9th is cut off

	for _, n := range []int{4, 0} { // the other 12, then nothing
		dag, err := walk(ctx, get(99), testChain, last, file)
		require.NoError(t, err)
		require.Equal(t, want, dag)
		require.Equal(t, n, requests)
	}

	b, err := os.ReadFile(file)
	require.NoError(t, err)
	b[len(b)-1] ^= 1
	require.NoError(t, os.WriteFile(file, b, 0o644))
	_, err = walk(ctx, get(99), testChain, last, file)
	require.Error(t, err, "changed content has another ID")
}

func TestDate(t *testing.T) {
	at := func(s int64) int64 { return firstVertexTime + s }
	x := func(b byte) ids.ID { return ids.ID{b} }
	chain := func(txs ...dagTx) (dag []dagVertex) {
		for i, tx := range txs {
			v := dagVertex{height: uint64(i), txs: []dagTx{tx}}
			if i > 0 {
				v.parents = []int32{int32(i - 1)}
			}
			dag = append(dag, v)
		}
		return dag
	}
	l := links{
		exported: map[ids.ID]int64{x('e'): at(100), x('f'): at(300)},
		spent:    map[ids.ID]int64{x(3): at(150), x(9): at(1)},
	}
	dag := chain(dagTx{id: x(1)}, dagTx{id: x(2), from: []ids.ID{x('e')}}, dagTx{id: x(3)}, dagTx{id: x(4)}, dagTx{id: x(5), from: []ids.ID{x('f')}})
	require.Equal(t, []span{
		{at(0), at(150), at(0)},
		{at(100), at(150), at(100)},
		{at(100), at(150), at(150)}, // evenly spread it would be 166, but the C-Chain had it at 150
		{at(100), cortinaTime, at(233)},
		{at(300), cortinaTime, at(300)},
	}, date(dag, l))

	// In two vertices: the import proves nothing about either one.
	s := date(chain(dagTx{id: x(9)}, dagTx{id: x(9)}), l)
	require.Equal(t, cortinaTime, s[0].to)
}

func TestBackfill(t *testing.T) {
	conn := testDB(t)
	ctx := context.Background()
	d := newFakeDAG(t)
	// Real C-Chain blocks: an export, and an import from the X-Chain.
	cBlock := func(name string) []byte {
		b, err := os.ReadFile("../atomictx/testdata/" + name + ".hex")
		require.NoError(t, err)
		raw, err := hex.DecodeString(strings.TrimSpace(string(b)))
		require.NoError(t, err)
		return raw
	}
	cExport := ids.FromStringOrPanic("2fXHyPJDtMrzGNNtsQcCxL3ef5XPQaqzWnU3Vi2t735A37Ms2B")
	pExport, t0 := ids.ID{'p'}, time.Unix(firstVertexTime, 0).UTC()

	first, onP, onC, repeated, known, free := d.tx(1, ids.Empty), d.tx(20, pExport), d.tx(300, cExport), d.tx(4000, ids.Empty), d.tx(50000, ids.Empty), d.tx(0, ids.Empty)
	v := d.vertex(0, nil, first)
	v = d.vertex(1, []ids.ID{v}, onP)
	v = d.vertex(2, []ids.ID{v}, onC, repeated)
	v = d.vertex(3, []ids.ID{v}, repeated, free)
	v = d.vertex(4, []ids.ID{v}, known)
	v = d.vertex(5, []ids.ID{v})

	run := func(dry bool) error { return backfill(ctx, conn, d.get, testChain, v, "", dry) }
	require.ErrorContains(t, run(false), "transfers of another chain are missing")

	insert := `INSERT INTO raw_blocks (chain_id, block_number, block_time, block_extra_data) VALUES (43114, ?, ?, ?)`
	require.NoError(t, conn.Exec(ctx, insert, uint32(1), t0.Add(100*time.Hour), string(cBlock("export_single"))))
	require.NoError(t, conn.Exec(ctx, insert, uint32(2), t0.Add(200*time.Hour), string(cBlock("import_single"))))
	require.NoError(t, conn.Exec(ctx, `INSERT INTO p_chain_txs (tx_id, tx_type, block_number, block_time, p_chain_id) VALUES (?, 'Export', 1, ?, 0)`, pExport.String(), t0.Add(50*time.Hour)))
	exact := func(fee uint64) {
		require.NoError(t, conn.Exec(ctx, `INSERT INTO x_chain_tx_fees (block_number, block_time, tx_id, tx_type, fee) VALUES (0, ?, ?, 'BaseTx', ?)`, t0.Add(300*time.Hour), known.ID().String(), fee))
	}
	exact(1)
	require.ErrorContains(t, run(false), "but 1 is stored")
	exact(50000)

	sums := func() (n, fees uint64) {
		require.NoError(t, conn.QueryRow(ctx, `SELECT count(), sum(fee) FROM x_chain_tx_fees FINAL`).Scan(&n, &fees))
		return n, fees
	}
	require.NoError(t, run(true))
	n, _ := sums()
	require.EqualValues(t, 1, n, "a dry run stores nothing")
	for range 2 { // a second run changes nothing
		require.NoError(t, run(false))
		n, fees := sums()
		require.EqualValues(t, 5, n)
		require.EqualValues(t, 54321, fees)
		for _, c := range []struct {
			tx        *txs.Tx
			at        time.Duration
			estimated bool
		}{{first, 0, true}, {onP, 50 * time.Hour, true}, {onC, 100 * time.Hour, true}, {repeated, 100 * time.Hour, true}, {known, 300 * time.Hour, false}} {
			var at time.Time
			var estimated bool
			require.NoError(t, conn.QueryRow(ctx, `SELECT block_time, time_estimated FROM x_chain_tx_fees FINAL WHERE tx_id = ?`, c.tx.ID().String()).Scan(&at, &estimated))
			require.Equal(t, t0.Add(c.at), at.UTC())
			require.Equal(t, c.estimated, estimated)
		}
	}

	stray := ids.GenerateTestID().String()
	require.NoError(t, conn.Exec(ctx, `INSERT INTO x_chain_tx_fees (block_number, tx_id, fee) VALUES (0, ?, 1)`, stray))
	require.ErrorContains(t, run(false), "1 stored transactions are not in the DAG")
}
