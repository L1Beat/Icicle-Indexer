package cmd

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/ava-labs/libevm/crypto"
	"github.com/ava-labs/libevm/rlp"

	"icicle/pkg/chwrapper"
	"icicle/pkg/evmsyncer"
)

// AtomicBackfillOptions configures the one-time import of C-Chain atomic txs
// into native balances for history ingested before raw_atomic_transfers existed.
type AtomicBackfillOptions struct {
	From, To   uint32 // block range [From, To)
	DecodeStep uint32 // blocks read from raw_blocks per step
	Apply      bool   // phase 2: set atomic_in/atomic_out on native_balance_changes
	ApplyStep  uint32 // blocks per apply step
}

// RunAtomicBackfill runs one of two resumable phases on the C-Chain.
//
// Phase 1 (default) decodes raw_blocks.block_extra_data for [From, To) into
// raw_atomic_transfers and c_chain_atomic_fees. It needs no RPC and can be
// re-run: both tables deduplicate.
//
// Phase 2 (--apply, after phase 1 finished) sets atomic_in/atomic_out on the
// native_balance_changes rows of [From, To). Each atomic transfer goes to the
// wallet's row whose block range holds it, or to a new one-block row when the
// wallet has none there. The trace columns are copied unchanged and the atomic
// columns are set (not added) from raw_atomic_transfers, so a re-run or a
// crash mid-step cannot double count. To must not pass the native_balances
// watermark, so the live indexer never writes the same rows.
func RunAtomicBackfill(ctx context.Context, opts AtomicBackfillOptions) {
	if opts.To <= opts.From {
		log.Fatalf("atomic-backfill: --to (%d) must be above --from (%d)", opts.To, opts.From)
	}
	if os.Getenv("CH_READ_TIMEOUT_SEC") == "" {
		os.Setenv("CH_READ_TIMEOUT_SEC", "3600")
	}
	conn, err := chwrapper.Connect()
	if err != nil {
		log.Fatalf("Failed to connect to ClickHouse: %v", err)
	}
	defer conn.Close()
	if err := chwrapper.CreateTables(conn); err != nil {
		log.Fatalf("Failed to create tables: %v", err)
	}
	if opts.Apply {
		err = applyAtomic(ctx, conn, opts)
	} else {
		err = decodeAtomic(ctx, conn, opts)
	}
	if err != nil {
		log.Fatalf("atomic-backfill: %v", err)
	}
}

// decodePhase names the decode phase's saved progress. Progress saved as
// "decode" is from before fees were stored: those ranges must decode again.
const decodePhase = "decode-fees"

func atomicStateKey(phase string, opts AtomicBackfillOptions) string {
	return fmt.Sprintf("atomic-%s:%d:%d-%d", phase, evmsyncer.CChainID, opts.From, opts.To)
}

func decodeAtomic(ctx context.Context, conn driver.Conn, opts AtomicBackfillOptions) error {
	key := atomicStateKey(decodePhase, opts)
	_, next, found, err := loadBackfillState(ctx, conn, key)
	if err != nil {
		return err
	}
	if !found || next < opts.From {
		next = opts.From
	}
	if next >= opts.To {
		slog.Info("atomic-backfill: decode phase already complete", "from", opts.From, "to", opts.To)
		return nil
	}
	slog.Info("atomic-backfill: decoding raw_blocks", "from", next, "to", opts.To)
	start := time.Now()
	var total, txBlocks int
	for next < opts.To {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := next + opts.DecodeStep
		if end > opts.To || end < next {
			end = opts.To
		}
		rows, fees, blocks, err := decodeAtomicRange(ctx, conn, next, end)
		if err != nil {
			return err
		}
		writeCtx := context.WithoutCancel(ctx)
		if err := evmsyncer.WriteAtomic(writeCtx, conn, evmsyncer.CChainID, rows, fees); err != nil {
			return fmt.Errorf("insert %d-%d: %w", next, end-1, err)
		}
		if err := saveBackfillState(writeCtx, conn, key, opts.To, end); err != nil {
			return err
		}
		total += len(rows)
		txBlocks += blocks
		slog.Info("atomic-backfill: decoded", "blocks", fmt.Sprintf("%d-%d", next, end-1), "atomic_blocks", blocks,
			"transfers", len(rows), "fees", len(fees), "total_transfers", total,
			"progress", fmt.Sprintf("%.2f%%", 100*float64(end-opts.From)/float64(opts.To-opts.From)))
		next = end
	}
	slog.Info("atomic-backfill: decode phase complete", "atomic_blocks", txBlocks, "transfers", total, "took", time.Since(start).Round(time.Second))
	return nil
}

// emptyExtDataHash is the header ext_data_hash of a block without atomic txs,
// keccak256(rlp("")).
var emptyExtDataHash = extDataHash(nil)

// extDataHash is coreth's CalcExtDataHash: keccak256 of the RLP-encoded bytes.
func extDataHash(extData []byte) [32]byte {
	enc, err := rlp.EncodeToBytes(extData)
	if err != nil {
		panic(err) // a byte string always encodes
	}
	return crypto.Keccak256Hash(enc)
}

// decodeAtomicRange decodes the atomic txs of blocks [from, to). It reads
// every block whose ExtData is stored or whose header says it has some, checks
// the stored bytes against the header hash, and fails on a mismatch or a
// decode error, since either would leave balances wrong.
func decodeAtomicRange(ctx context.Context, conn driver.Conn, from, to uint32) ([]evmsyncer.AtomicTransferRow, []evmsyncer.AtomicFeeRow, int, error) {
	rows, err := conn.Query(ctx, `
		SELECT block_number, block_time, block_extra_data, ext_data_hash
		FROM raw_blocks
		WHERE chain_id = ? AND block_number >= ? AND block_number < ?
		  AND (length(block_extra_data) > 0 OR ext_data_hash NOT IN (unhex(?), toFixedString('', 32)))
		ORDER BY block_number`, evmsyncer.CChainID, from, to, hex.EncodeToString(emptyExtDataHash[:]))
	if err != nil {
		return nil, nil, 0, fmt.Errorf("read raw_blocks %d-%d: %w", from, to-1, err)
	}
	defer rows.Close()
	var out []evmsyncer.AtomicTransferRow
	var fees []evmsyncer.AtomicFeeRow
	blocks := 0
	for rows.Next() {
		var (
			num      uint32
			t        time.Time
			extData  string
			wantHash string
		)
		if err := rows.Scan(&num, &t, &extData, &wantHash); err != nil {
			return nil, nil, 0, err
		}
		// A zero hash means the header field was not stored: nothing to check.
		if got := extDataHash([]byte(extData)); wantHash != string(make([]byte, 32)) && string(got[:]) != wantHash {
			return nil, nil, 0, fmt.Errorf("block %d: stored block_extra_data (%d bytes) does not match the header ext_data_hash %x",
				num, len(extData), wantHash)
		}
		r, f, err := evmsyncer.DecodeBlockAtomic(num, t.UTC(), []byte(extData))
		if err != nil {
			return nil, nil, 0, err
		}
		out = append(out, r...)
		fees = append(fees, f...)
		blocks++
	}
	return out, fees, blocks, rows.Err()
}

// nbRow is a native_balance_changes row, keyed by (wallet, from, to).
type nbRow struct {
	Wallet                     string
	From, To                   uint32
	Deposits, Withdrawals, Gas *big.Int
	AtomicIn, AtomicOut        *big.Int
}

// atomicMove is one wallet's atomic transfer in wei: positive in, negative out.
type atomicMove struct {
	Wallet string
	Block  uint32
	In     bool
	Wei    *big.Int
}

// planAtomicRows returns the rows to write so that every move in
// [stepFrom, stepTo] is counted once. existing holds the wallets' rows that
// overlap the step; moves holds every move of those wallets in the blocks the
// returned rows span (so a row's atomic totals include moves outside the step).
// A move with no row of its wallet holding its block gets a new one-block row,
// a key no existing row of that wallet can have. Rows whose atomic totals are
// already right are left out.
func planAtomicRows(existing []nbRow, moves []atomicMove, stepFrom, stepTo uint32) []nbRow {
	byWallet := map[string][]*nbRow{}
	for i := range existing {
		r := &existing[i]
		byWallet[r.Wallet] = append(byWallet[r.Wallet], r)
	}
	for _, rs := range byWallet {
		sort.Slice(rs, func(i, j int) bool { return rs[i].From < rs[j].From })
	}
	find := func(w string, b uint32) *nbRow {
		for _, r := range byWallet[w] {
			if r.From <= b && b <= r.To {
				return r
			}
		}
		return nil
	}

	// Pass 1: make sure every in-step move has a row.
	for _, m := range moves {
		if m.Block < stepFrom || m.Block > stepTo || find(m.Wallet, m.Block) != nil {
			continue
		}
		r := &nbRow{Wallet: m.Wallet, From: m.Block, To: m.Block,
			Deposits: new(big.Int), Withdrawals: new(big.Int), Gas: new(big.Int),
			AtomicIn: new(big.Int), AtomicOut: new(big.Int)}
		byWallet[m.Wallet] = append(byWallet[m.Wallet], r)
	}

	// Pass 2: total the moves of each row that holds an in-step move.
	type sums struct{ in, out *big.Int }
	touched := map[*nbRow]*sums{}
	for _, m := range moves {
		r := find(m.Wallet, m.Block)
		if r == nil {
			continue // outside the step and outside every row of interest
		}
		s := touched[r]
		if s == nil {
			s = &sums{new(big.Int), new(big.Int)}
			touched[r] = s
		}
		if m.In {
			s.in.Add(s.in, m.Wei)
		} else {
			s.out.Add(s.out, m.Wei)
		}
	}
	var out []nbRow
	for r, s := range touched {
		if r.To < stepFrom || r.From > stepTo {
			continue // only moves outside the step: another step owns it
		}
		if r.AtomicIn.Cmp(s.in) == 0 && r.AtomicOut.Cmp(s.out) == 0 {
			continue
		}
		nr := *r
		nr.AtomicIn, nr.AtomicOut = s.in, s.out
		out = append(out, nr)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Wallet != out[j].Wallet {
			return out[i].Wallet < out[j].Wallet
		}
		return out[i].From < out[j].From
	})
	return out
}

func readNativeBalancesWatermark(ctx context.Context, conn driver.Conn) (uint64, error) {
	var wm uint64
	rows, err := conn.Query(ctx, `SELECT last_block_num FROM indexer_watermarks FINAL
		WHERE chain_id = ? AND indexer_name = 'incremental/native_balances'`, evmsyncer.CChainID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	for rows.Next() {
		if err := rows.Scan(&wm); err != nil {
			return 0, err
		}
	}
	return wm, rows.Err()
}

func applyAtomic(ctx context.Context, conn driver.Conn, opts AtomicBackfillOptions) error {
	// Balances need only the transfers, which the older "decode" phase stored too.
	var decoded uint32
	for _, phase := range []string{decodePhase, "decode"} {
		_, next, found, err := loadBackfillState(ctx, conn, atomicStateKey(phase, opts))
		if err != nil {
			return err
		}
		if found {
			decoded = max(decoded, next)
		}
	}
	if decoded < opts.To {
		return fmt.Errorf("decode phase for %d-%d is not complete (at %d), run it first", opts.From, opts.To, decoded)
	}
	wm, err := readNativeBalancesWatermark(ctx, conn)
	if err != nil {
		return err
	}
	if uint64(opts.To) > wm+1 {
		return fmt.Errorf("--to %d is past the native_balances watermark %d: the live indexer still owns those blocks", opts.To, wm)
	}

	key := atomicStateKey("apply", opts)
	_, next, found, err := loadBackfillState(ctx, conn, key)
	if err != nil {
		return err
	}
	if !found || next < opts.From {
		next = opts.From
	}
	slog.Info("atomic-backfill: applying to native_balance_changes", "from", next, "to", opts.To)
	start := time.Now()
	var total int
	for next < opts.To {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := next + opts.ApplyStep
		if end > opts.To || end < next {
			end = opts.To
		}
		n, err := applyAtomicStep(ctx, conn, next, end-1)
		if err != nil {
			return fmt.Errorf("apply %d-%d: %w", next, end-1, err)
		}
		if err := saveBackfillState(context.WithoutCancel(ctx), conn, key, opts.To, end); err != nil {
			return err
		}
		total += n
		slog.Info("atomic-backfill: applied", "blocks", fmt.Sprintf("%d-%d", next, end-1), "rows_written", n, "total", total,
			"progress", fmt.Sprintf("%.2f%%", 100*float64(end-opts.From)/float64(opts.To-opts.From)))
		next = end
	}
	slog.Info("atomic-backfill: apply complete", "rows_written", total, "took", time.Since(start).Round(time.Second))
	return nil
}

// stepWallets selects the wallets with an atomic transfer in the step; the
// set drives the primary-key lookup on native_balance_changes.
const stepWallets = `SELECT DISTINCT address FROM raw_atomic_transfers FINAL
	WHERE chain_id = @chain AND block_number >= @from AND block_number <= @to`

func applyAtomicStep(ctx context.Context, conn driver.Conn, from, to uint32) (int, error) {
	named := func(extra ...any) []any {
		return append([]any{clickhouse.Named("chain", uint32(evmsyncer.CChainID)), clickhouse.Named("from", from), clickhouse.Named("to", to)}, extra...)
	}
	rows, err := conn.Query(ctx, `
		SELECT wallet, from_block, to_block, deposits, withdrawals, gas_spent, atomic_in, atomic_out
		FROM native_balance_changes FINAL
		WHERE chain_id = @chain AND wallet IN (`+stepWallets+`)
		  AND from_block <= @to AND to_block >= @from`, named()...)
	if err != nil {
		return 0, err
	}
	var existing []nbRow
	lo, hi := from, to
	for rows.Next() {
		r := nbRow{Deposits: new(big.Int), Withdrawals: new(big.Int), Gas: new(big.Int), AtomicIn: new(big.Int), AtomicOut: new(big.Int)}
		if err := rows.Scan(&r.Wallet, &r.From, &r.To, r.Deposits, r.Withdrawals, r.Gas, r.AtomicIn, r.AtomicOut); err != nil {
			rows.Close()
			return 0, err
		}
		lo, hi = min(lo, r.From), max(hi, r.To)
		existing = append(existing, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	// Moves of the step's wallets over every block the rows span, so a row
	// that straddles the step gets its full total.
	rows, err = conn.Query(ctx, `
		SELECT address, block_number, toUInt8(kind = 'import'), toUInt256(amount) * 1000000000
		FROM raw_atomic_transfers FINAL
		WHERE chain_id = @chain AND block_number >= @lo AND block_number <= @hi
		  AND address IN (`+stepWallets+`)`, named(clickhouse.Named("lo", lo), clickhouse.Named("hi", hi))...)
	if err != nil {
		return 0, err
	}
	var moves []atomicMove
	for rows.Next() {
		m := atomicMove{Wei: new(big.Int)}
		var in uint8
		if err := rows.Scan(&m.Wallet, &m.Block, &in, m.Wei); err != nil {
			rows.Close()
			return 0, err
		}
		m.In = in == 1
		moves = append(moves, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	plan := planAtomicRows(existing, moves, from, to)
	if len(plan) == 0 {
		return 0, nil
	}
	batch, err := conn.PrepareBatch(context.WithoutCancel(ctx), `INSERT INTO native_balance_changes
		(chain_id, wallet, from_block, to_block, deposits, withdrawals, gas_spent, atomic_in, atomic_out)`)
	if err != nil {
		return 0, err
	}
	defer func() { _ = batch.Abort() }()
	for _, r := range plan {
		if err := batch.Append(uint32(evmsyncer.CChainID), r.Wallet, r.From, r.To, r.Deposits, r.Withdrawals, r.Gas, r.AtomicIn, r.AtomicOut); err != nil {
			return 0, err
		}
	}
	return len(plan), chwrapper.RetryableBatchSend(batch)
}

// AtomicVerifyOptions configures the check of native balances against the
// archive node.
type AtomicVerifyOptions struct {
	RPC       string
	Random    int      // wallets drawn at random from the atomic transfer recipients
	Top       int      // wallets with the most atomic transfers (exchanges, bridges)
	Addresses []string // extra 0x addresses
}

// RunAtomicVerify compares each wallet's balance from native_balance_changes,
// summed up to the native_balances watermark W, with eth_getBalance at block W.
func RunAtomicVerify(ctx context.Context, opts AtomicVerifyOptions) {
	conn, err := chwrapper.Connect()
	if err != nil {
		log.Fatalf("Failed to connect to ClickHouse: %v", err)
	}
	defer conn.Close()
	wm, err := readNativeBalancesWatermark(ctx, conn)
	if err != nil || wm == 0 {
		log.Fatalf("atomic-backfill verify: native_balances watermark: %v (%d)", err, wm)
	}
	wallets := append([]string{}, opts.Addresses...)
	pick := func(q string, n int) {
		if n <= 0 {
			return
		}
		rows, err := conn.Query(ctx, q, evmsyncer.CChainID, wm, n)
		if err != nil {
			log.Fatalf("atomic-backfill verify: %v", err)
		}
		defer rows.Close()
		for rows.Next() {
			var a string
			if err := rows.Scan(&a); err != nil {
				log.Fatalf("atomic-backfill verify: %v", err)
			}
			wallets = append(wallets, "0x"+a)
		}
	}
	pick(`SELECT lower(hex(address)) FROM raw_atomic_transfers
		WHERE chain_id = ? AND block_number <= ? GROUP BY address ORDER BY count() DESC LIMIT ?`, opts.Top)
	pick(`SELECT lower(hex(address)) FROM (SELECT DISTINCT address FROM raw_atomic_transfers
		WHERE chain_id = ? AND block_number <= ?) ORDER BY rand() LIMIT ?`, opts.Random)

	dust := big.NewInt(1e15) // 0.001 AVAX
	ok := 0
	fmt.Printf("block %d\n%-42s %22s %22s %22s\n", wm, "wallet", "icicle_avax", "chain_avax", "diff_avax")
	for _, w := range wallets {
		w = strings.ToLower(strings.TrimPrefix(w, "0x"))
		var s string
		if err := conn.QueryRow(ctx, `
			SELECT toString(toInt256(sum(deposits)) + toInt256(sum(atomic_in))
				- toInt256(sum(withdrawals)) - toInt256(sum(atomic_out)) - toInt256(sum(gas_spent)))
			FROM native_balance_changes FINAL
			WHERE chain_id = ? AND wallet = unhex(?) AND to_block <= ?`, evmsyncer.CChainID, w, wm).Scan(&s); err != nil {
			log.Fatalf("atomic-backfill verify %s: %v", w, err)
		}
		ours, _ := new(big.Int).SetString(s, 10)
		chain, err := ethGetBalance(ctx, opts.RPC, "0x"+w, wm)
		if err != nil {
			log.Fatalf("atomic-backfill verify %s: %v", w, err)
		}
		diff := new(big.Int).Sub(ours, chain)
		if new(big.Int).Abs(diff).Cmp(dust) <= 0 {
			ok++
		}
		fmt.Printf("0x%s %22s %22s %22s\n", w, weiToAVAX(ours), weiToAVAX(chain), weiToAVAX(diff))
	}
	fmt.Printf("%d of %d within 0.001 AVAX\n", ok, len(wallets))
}

func ethGetBalance(ctx context.Context, rpc, addr string, block uint64) (*big.Int, error) {
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":["%s","0x%x"]}`, addr, block)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rpc, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out struct {
		Result string `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	if out.Error != nil {
		return nil, fmt.Errorf("eth_getBalance: %s", out.Error.Message)
	}
	v, ok := new(big.Int).SetString(strings.TrimPrefix(out.Result, "0x"), 16)
	if !ok {
		return nil, fmt.Errorf("eth_getBalance: bad result %q", out.Result)
	}
	return v, nil
}

func weiToAVAX(wei *big.Int) string {
	f, _ := new(big.Float).Quo(new(big.Float).SetInt(wei), big.NewFloat(1e18)).Float64()
	return strconv.FormatFloat(f, 'f', 6, 64)
}
