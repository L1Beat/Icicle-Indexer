package cmd

import (
	"encoding/hex"
	"math/big"
	"os"
	"strings"
	"testing"
)

func row(w string, from, to uint32, dep, aIn, aOut int64) nbRow {
	return nbRow{Wallet: w, From: from, To: to, Deposits: big.NewInt(dep), Withdrawals: new(big.Int), Gas: big.NewInt(7),
		AtomicIn: big.NewInt(aIn), AtomicOut: big.NewInt(aOut)}
}

func mv(w string, b uint32, in bool, wei int64) atomicMove {
	return atomicMove{Wallet: w, Block: b, In: in, Wei: big.NewInt(wei)}
}

func TestPlanAtomicRows(t *testing.T) {
	existing := []nbRow{
		row("a", 100, 199, 5, 0, 0),
		row("a", 200, 299, 0, 0, 0),  // straddles the step end (250)
		row("c", 100, 199, 1, 30, 0), // already right
	}
	moves := []atomicMove{
		mv("a", 150, true, 10),
		mv("a", 160, false, 4),
		mv("a", 240, true, 1),
		mv("a", 290, true, 2),  // outside the step, inside a row the step touches
		mv("b", 120, true, 50), // no row: gets a one-block row
		mv("b", 120, true, 5),
		mv("c", 110, true, 30),
	}
	got := planAtomicRows(existing, moves, 100, 250)
	want := []struct {
		w            string
		from, to     uint32
		dep, in, out int64
	}{
		{"a", 100, 199, 5, 10, 4},
		{"a", 200, 299, 0, 3, 0},
		{"b", 120, 120, 0, 55, 0},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d rows: %+v", len(got), got)
	}
	for i, w := range want {
		g := got[i]
		if g.Wallet != w.w || g.From != w.from || g.To != w.to || g.Deposits.Int64() != w.dep ||
			g.AtomicIn.Int64() != w.in || g.AtomicOut.Int64() != w.out {
			t.Errorf("row %d: got %s %d-%d dep=%s in=%s out=%s, want %+v", i, g.Wallet, g.From, g.To, g.Deposits, g.AtomicIn, g.AtomicOut, w)
		}
		if g.Wallet == "a" && g.Gas.Int64() != 7 {
			t.Errorf("row %d: trace columns not kept", i)
		}
	}

	// Re-running on the written state changes nothing.
	after := append([]nbRow{existing[2]}, got...)
	if again := planAtomicRows(after, moves, 100, 250); len(again) != 0 {
		t.Fatalf("re-run wrote %d rows: %+v", len(again), again)
	}
}

func TestExtDataHash(t *testing.T) {
	// Header extDataHash of a block without atomic txs (mainnet block 102,771,204).
	if got := hex.EncodeToString(emptyExtDataHash[:]); got != "56e81f171bcc55a6ff8345e692c0f86e5b48e01b996cadc001622fb5e363b421" {
		t.Fatalf("empty hash %s", got)
	}
}

func TestExtDataHashMatchesHeaders(t *testing.T) {
	for fixture, want := range map[string]string{
		"export_batch":  "60f678ef37cd7ec9adade6570d08e590b4b13542a59eb0b11f6b1dca80114cf2", // block 102,769,151
		"export_single": "66b4453894e1ebc53911908093671ebd808a56aad721b175ed0898ee7ef34a68", // block 5,000,013
	} {
		b, err := os.ReadFile("../pkg/atomictx/testdata/" + fixture + ".hex")
		if err != nil {
			t.Fatal(err)
		}
		raw, err := hex.DecodeString(strings.TrimSpace(string(b)))
		if err != nil {
			t.Fatal(err)
		}
		if got := extDataHash(raw); hex.EncodeToString(got[:]) != want {
			t.Errorf("%s: got %x, want %s", fixture, got, want)
		}
	}
}
