package xchain

import (
	"bufio"
	"cmp"
	"container/heap"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/ava-labs/avalanchego/ids"
	"github.com/ava-labs/avalanchego/snow/engine/avalanche/vertex"
	"github.com/ava-labs/avalanchego/upgrade"
	"github.com/ava-labs/avalanchego/utils/constants"
	"github.com/ava-labs/avalanchego/vms/avm/fxs"
	"github.com/ava-labs/avalanchego/vms/avm/txs"
	"github.com/ava-labs/avalanchego/vms/components/avax"
	"github.com/ava-labs/avalanchego/vms/nftfx"
	"github.com/ava-labs/avalanchego/vms/propertyfx"
	"github.com/ava-labs/avalanchego/vms/secp256k1fx"

	"icicle/pkg/atomictx"
)

var (
	// firstVertexTime is when the X-Chain's first vertex was accepted.
	firstVertexTime = time.Date(2020, 9, 22, 2, 9, 5, 0, time.UTC).Unix()
	// cortinaTime is when the DAG ended.
	cortinaTime = upgrade.Mainnet.CortinaTime.Unix()
)

// dagTx is a transaction from a vertex.
type dagTx struct {
	id   ids.ID
	kind string
	fee  uint64
	from []ids.ID // txs on other chains whose outputs it imports
}

// dagVertex is a vertex. Parents are positions in the same slice.
type dagVertex struct {
	height  uint64
	parents []int32
	txs     []dagTx
}

type wanted struct {
	id    ids.ID
	child uint64 // claimed height of the vertex that names it as a parent
}

// wantedHeap returns the vertex closest to the end of the DAG first. Answers
// then overlap least.
type wantedHeap []wanted

func (h wantedHeap) Len() int           { return len(h) }
func (h wantedHeap) Less(i, j int) bool { return h[i].child > h[j].child }
func (h wantedHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *wantedHeap) Push(x any)        { *h = append(*h, x.(wanted)) }
func (h *wantedHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

// walk reads the whole DAG below the vertex that ended it, oldest vertex first.
// A vertex's ID is the hash of its content, which has its parents' IDs, so the
// ID it starts from proves that everything it returns is genuine and complete.
// It saves what it reads in file, if given, and continues from there next time.
func walk(ctx context.Context, get ancestry, chainID, last ids.ID, file string) ([]dagVertex, error) {
	parser, err := txs.NewParser([]fxs.Fx{&secp256k1fx.Fx{}, &nftfx.Fx{}, &propertyfx.Fx{}})
	if err != nil {
		return nil, err
	}
	type read struct {
		dagVertex
		id        ids.ID
		parentIDs []ids.ID
	}
	var all []read
	have := map[ids.ID]int32{} // position, or -1 while only named as a parent
	want := &wantedHeap{{id: last}}
	have[last] = -1
	requests, nTxs, start, logged := 0, 0, time.Now(), 0
	progress := func() {
		if len(all)-logged >= 100_000 {
			logged = len(all)
			slog.Info("x-chain-backfill: reading", "vertices", len(all), "txs", nTxs, "requests", requests, "took", time.Since(start).Round(time.Second))
		}
	}
	// add keeps a vertex, unless it already has it.
	add := func(b []byte) (bool, error) {
		v, err := vertex.Parse(b)
		if err != nil {
			return false, err
		}
		at, named := have[v.ID()]
		if !named {
			return false, fmt.Errorf("vertex %s, which nothing refers to", v.ID())
		}
		if at >= 0 {
			return false, nil
		}
		if v.ChainID() != chainID {
			return false, fmt.Errorf("vertex %s is of chain %s", v.ID(), v.ChainID())
		}
		r := read{id: v.ID(), parentIDs: v.ParentIDs()}
		for _, raw := range v.Txs() {
			tx, err := parser.ParseTx(raw)
			if err != nil {
				return false, fmt.Errorf("vertex %s: %w", v.ID(), err)
			}
			t, err := newDagTx(tx)
			if err != nil {
				return false, err
			}
			r.txs = append(r.txs, t)
		}
		nTxs += len(r.txs)
		have[r.id] = int32(len(all))
		all = append(all, r)
		for _, p := range r.parentIDs {
			if _, ok := have[p]; !ok {
				have[p] = -1
				heap.Push(want, wanted{p, v.Height()})
			}
		}
		progress()
		return true, nil
	}

	var saved *os.File
	if file != "" {
		if saved, err = os.OpenFile(file, os.O_RDWR|os.O_CREATE, 0o644); err != nil {
			return nil, err
		}
		defer saved.Close()
		if err := readSaved(ctx, saved, add); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		slog.Info("x-chain-backfill: read saved vertices", "file", file, "vertices", len(all))
	}
	for want.Len() > 0 {
		next := heap.Pop(want).(wanted)
		if have[next.id] >= 0 {
			continue
		}
		containers, err := get(ctx, next.id)
		if err != nil {
			return nil, err
		}
		requests++
		var added []byte
		for _, b := range containers {
			ok, err := add(b)
			if err != nil {
				return nil, fmt.Errorf("answer for %s: %w", next.id, err)
			}
			if ok {
				added = append(binary.BigEndian.AppendUint32(added, uint32(len(b))), b...)
			}
		}
		if have[next.id] < 0 {
			return nil, fmt.Errorf("answer for %s does not have it", next.id)
		}
		if saved != nil {
			if _, err := saved.Write(added); err != nil {
				return nil, err
			}
		}
	}

	// The height in a vertex is only what its creator claimed, and some are
	// wrong. Work it out from the parents.
	known := make([]bool, len(all))
	for i := range all {
		for stack := []int32{int32(i)}; len(stack) > 0; {
			at := stack[len(stack)-1]
			var height uint64
			ready := true
			for _, id := range all[at].parentIDs {
				if p := have[id]; known[p] {
					height = max(height, all[p].height+1)
				} else {
					ready = false
					stack = append(stack, p)
				}
			}
			if ready {
				all[at].height, known[at] = height, true
				stack = stack[:len(stack)-1]
			}
		}
	}

	// Oldest first.
	order := make([]int32, len(all))
	for i := range order {
		order[i] = int32(i)
	}
	slices.SortFunc(order, func(a, b int32) int {
		return cmp.Or(cmp.Compare(all[a].height, all[b].height), all[a].id.Compare(all[b].id))
	})
	for pos, i := range order {
		have[all[i].id] = int32(pos)
	}
	dag := make([]dagVertex, len(all))
	for pos, i := range order {
		dag[pos] = all[i].dagVertex
		for _, p := range all[i].parentIDs {
			dag[pos].parents = append(dag[pos].parents, have[p])
		}
	}
	slog.Info("x-chain-backfill: read the whole DAG", "vertices", len(dag), "txs", nTxs, "requests", requests, "took", time.Since(start).Round(time.Second))
	return dag, nil
}

// readSaved adds the vertices in f, each after its length, and leaves f ready
// for more. It drops a last one that was not written completely.
func readSaved(ctx context.Context, f *os.File, add func([]byte) (bool, error)) error {
	in := bufio.NewReaderSize(f, 1<<20)
	var end int64
	for ctx.Err() == nil {
		var size [4]byte
		_, err := io.ReadFull(in, size[:])
		var b []byte
		if err == nil {
			n := binary.BigEndian.Uint32(size[:])
			if n > constants.DefaultMaxMessageSize {
				return fmt.Errorf("damaged at byte %d", end)
			}
			b = make([]byte, n)
			_, err = io.ReadFull(in, b)
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			if err := f.Truncate(end); err != nil {
				return err
			}
			_, err := f.Seek(end, io.SeekStart)
			return err
		}
		if err != nil {
			return err
		}
		if _, err := add(b); err != nil {
			return err
		}
		end += int64(len(size) + len(b))
	}
	return ctx.Err()
}

func newDagTx(tx *txs.Tx) (dagTx, error) {
	t := dagTx{id: tx.ID()}
	var in [][]*avax.TransferableInput
	var out [][]*avax.TransferableOutput
	switch u := tx.Unsigned.(type) {
	case *txs.BaseTx:
		t.kind, in, out = "BaseTx", append(in, u.Ins), append(out, u.Outs)
	case *txs.CreateAssetTx:
		t.kind, in, out = "CreateAssetTx", append(in, u.Ins), append(out, u.Outs)
	case *txs.OperationTx:
		t.kind, in, out = "OperationTx", append(in, u.Ins), append(out, u.Outs)
	case *txs.ImportTx:
		t.kind, in, out = "ImportTx", append(in, u.Ins, u.ImportedIns), append(out, u.Outs)
		for _, i := range u.ImportedIns {
			t.from = append(t.from, i.TxID)
		}
	case *txs.ExportTx:
		t.kind, in, out = "ExportTx", append(in, u.Ins), append(out, u.Outs, u.ExportedOuts)
	default:
		return t, fmt.Errorf("tx %s has unknown type %T", t.id, tx.Unsigned)
	}
	var consumed, produced uint64
	for _, l := range in {
		for _, i := range l {
			if i.AssetID() == atomictx.MainnetAVAXAssetID {
				consumed += i.In.Amount()
			}
		}
	}
	for _, l := range out {
		for _, o := range l {
			if o.AssetID() == atomictx.MainnetAVAXAssetID {
				amounter, ok := o.Out.(avax.Amounter)
				if !ok {
					return t, fmt.Errorf("tx %s has an AVAX output of type %T", t.id, o.Out)
				}
				produced += amounter.Amount()
			}
		}
	}
	if consumed < produced {
		return t, fmt.Errorf("tx %s produces %d nAVAX from %d", t.id, produced, consumed)
	}
	t.fee = consumed - produced
	return t, nil
}

// links has the dated transfers between the X-Chain and the other chains.
type links struct {
	exported map[ids.ID]int64 // tx on another chain: its time. An X-Chain tx that imports from it is later.
	spent    map[ids.ID]int64 // X-Chain tx: when another chain first imported from it. The tx is earlier.
}

// readLinks reads the transfers stored by the C- and P-Chain indexers. Imports
// on the P-Chain are left out: until October 2022 its clock ran behind, so they
// do not prove that the X-Chain transaction was earlier.
func readLinks(ctx context.Context, conn driver.Conn) (links, error) {
	l := links{map[ids.ID]int64{}, map[ids.ID]int64{}}
	rows, err := conn.Query(ctx, `
		SELECT block_number, toInt64(toUnixTimestamp(block_time)), block_extra_data
		FROM raw_blocks
		WHERE chain_id = 43114 AND length(block_extra_data) > 0 AND toUnixTimestamp(block_time) < ?`, cortinaTime)
	if err != nil {
		return l, fmt.Errorf("read raw_blocks: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var num uint32
		var t int64
		var data string
		if err := rows.Scan(&num, &t, &data); err != nil {
			return l, err
		}
		exports, spent, err := atomictx.Links([]byte(data), t >= atomictx.MainnetApricotPhase5Time)
		if err != nil {
			return l, fmt.Errorf("C-Chain block %d: %w", num, err)
		}
		for _, id := range exports {
			l.exported[id] = t
		}
		for _, id := range spent {
			if old, ok := l.spent[id]; !ok || t < old {
				l.spent[id] = t
			}
		}
	}
	if err := rows.Err(); err != nil {
		return l, err
	}
	cExports := len(l.exported)

	pRows, err := conn.Query(ctx, `
		SELECT tx_id, toInt64(toUnixTimestamp(block_time))
		FROM p_chain_txs FINAL
		WHERE p_chain_id = 0 AND tx_type = 'Export' AND toUnixTimestamp(block_time) < ?`, cortinaTime)
	if err != nil {
		return l, fmt.Errorf("read p_chain_txs: %w", err)
	}
	defer pRows.Close()
	for pRows.Next() {
		var s string
		var t int64
		if err := pRows.Scan(&s, &t); err != nil {
			return l, err
		}
		id, err := ids.FromString(s)
		if err != nil {
			return l, fmt.Errorf("P-Chain tx %q: %w", s, err)
		}
		l.exported[id] = t
	}
	if err := pRows.Err(); err != nil {
		return l, err
	}
	pExports := len(l.exported) - cExports
	slog.Info("x-chain-backfill: read transfers of the other chains", "c_exports", cExports, "p_exports", pExports, "c_imports_from", len(l.spent))
	if cExports == 0 || pExports == 0 || len(l.spent) == 0 {
		return l, errors.New("transfers of another chain are missing, the times would be wrong")
	}
	return l, nil
}

// span is the time in which a vertex must have been accepted, and the best
// estimate inside it.
type span struct{ from, to, best int64 }

// date works out when each vertex was accepted. A vertex is not older than its
// parents nor than an export it imports from, and not younger than its children
// nor than another chain's import from it. Between two vertices with a known
// earliest time, the estimate moves evenly.
func date(dag []dagVertex, l links) []span {
	spans := make([]span, len(dag))
	seen := map[ids.ID]int{}
	for _, v := range dag {
		for _, t := range v.txs {
			seen[t.id]++
		}
	}
	for i, v := range dag {
		s := span{from: firstVertexTime, to: cortinaTime}
		for _, p := range v.parents {
			s.from = max(s.from, spans[p].from)
		}
		for _, t := range v.txs {
			for _, id := range t.from {
				s.from = max(s.from, l.exported[id])
			}
			// In several vertices, only one of them has to be older.
			if at, ok := l.spent[t.id]; ok && seen[t.id] == 1 {
				s.to = min(s.to, at)
			}
		}
		spans[i] = s
	}
	for i := len(dag) - 1; i >= 0; i-- {
		for _, p := range dag[i].parents {
			spans[p].to = min(spans[p].to, spans[i].to)
		}
	}
	for i := 0; i < len(spans); {
		next := i + 1
		for next < len(spans) && spans[next].from <= spans[i].from {
			next++
		}
		from, to := spans[i].from, cortinaTime
		if next < len(spans) {
			to = spans[next].from
		}
		for j := i; j < next; j++ {
			best := from + (to-from)*int64(j-i)/int64(next-i)
			spans[j].best = max(min(best, spans[j].to), spans[j].from)
		}
		i = next
	}
	return spans
}

func day(t int64) int64 { return t / 86400 }

type exactRow struct {
	fee  uint64
	time int64
}

// Backfill stores the fees from before the X-Chain had blocks. It reads them
// all before it stores any, newest first, so the API does not take a part for
// the whole. It can run again: rows replace each other.
func Backfill(ctx context.Context, conn driver.Conn, peerAddress, file string, dryRun bool) error {
	c, err := newPeerClient(peerAddress)
	if err != nil {
		return err
	}
	defer c.close()
	return backfill(ctx, conn, c.ancestors, mainnetXChainID, upgrade.Mainnet.CortinaXChainStopVertexID, file, dryRun)
}

func backfill(ctx context.Context, conn driver.Conn, get ancestry, chainID, last ids.ID, file string, dryRun bool) error {
	l, err := readLinks(ctx, conn)
	if err != nil {
		return err
	}
	exact, err := readExact(ctx, conn)
	if err != nil {
		return err
	}
	dag, err := walk(ctx, get, chainID, last, file)
	if err != nil {
		return err
	}
	spans := date(dag, l)

	var rows []feeRow
	var fees, sameDay, checked, rightDay uint64
	var widths, errs []int64
	done := map[ids.ID]bool{} // a tx counts in the oldest vertex that has it
	for i, v := range dag {
		for _, t := range v.txs {
			if done[t.id] {
				continue
			}
			done[t.id] = true
			if t.fee == 0 {
				continue
			}
			s := spans[i]
			fees += t.fee
			widths = append(widths, max(0, s.to-s.from))
			if day(s.from) == day(s.to) {
				sameDay++
			}
			if e, ok := exact[t.id]; ok {
				if e.fee != t.fee {
					return fmt.Errorf("tx %s: fee is %d, but %d is stored", t.id, t.fee, e.fee)
				}
				checked++
				errs = append(errs, max(e.time-s.best, s.best-e.time))
				if day(e.time) == day(s.best) {
					rightDay++
				}
				continue // keep the exact time
			}
			rows = append(rows, feeRow{Time: time.Unix(s.best, 0).UTC(), Estimated: true, ID: t.id.String(), Type: t.kind, Fee: t.fee})
		}
	}
	slog.Info("x-chain-backfill: total", "txs", len(done), "txs_with_fee", len(widths), "fees_navax", fees)
	slog.Info("x-chain-backfill: time ranges", "median", quantile(widths, 0.5), "p90", quantile(widths, 0.9),
		"p99", quantile(widths, 0.99), "max", quantile(widths, 1), "txs_with_certain_day", sameDay)
	slog.Info("x-chain-backfill: estimates against known times", "txs", checked, "known", len(exact), "right_day", rightDay,
		"median_error", quantile(errs, 0.5), "p90_error", quantile(errs, 0.9), "p99_error", quantile(errs, 0.99), "max_error", quantile(errs, 1))
	if int(checked) != len(exact) {
		return fmt.Errorf("%d stored transactions are not in the DAG", len(exact)-int(checked))
	}
	if dryRun {
		slog.Info("x-chain-backfill: dry run, nothing stored")
		return nil
	}
	slices.Reverse(rows)
	for part := range slices.Chunk(rows, 100_000) {
		if err := insertFees(ctx, conn, part); err != nil {
			return err
		}
	}
	slog.Info("x-chain-backfill: complete", "stored", len(rows))
	return nil
}

// readExact returns the stored transactions of the DAG whose time is known.
func readExact(ctx context.Context, conn driver.Conn) (map[ids.ID]exactRow, error) {
	rows, err := conn.Query(ctx, `
		SELECT tx_id, fee, toInt64(toUnixTimestamp(block_time)) FROM x_chain_tx_fees FINAL
		WHERE block_number = 0 AND NOT time_estimated`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	exact := map[ids.ID]exactRow{}
	for rows.Next() {
		var s string
		var e exactRow
		if err := rows.Scan(&s, &e.fee, &e.time); err != nil {
			return nil, err
		}
		id, err := ids.FromString(strings.TrimSpace(s))
		if err != nil {
			return nil, fmt.Errorf("stored X-Chain tx %q: %w", s, err)
		}
		exact[id] = e
	}
	return exact, rows.Err()
}

// quantile returns the q-quantile of v, which it sorts, as a duration.
func quantile(v []int64, q float64) time.Duration {
	if len(v) == 0 {
		return 0
	}
	slices.Sort(v)
	return time.Duration(v[int(q*float64(len(v)-1))]) * time.Second
}
