package atomictx

import (
	"encoding/hex"
	"math/big"
	"os"
	"strings"
	"testing"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name + ".hex")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// Each fixture is a real mainnet block's ExtData. Expected amounts were
// checked against eth_getBalance(N) - eth_getBalance(N-1) on the archive node.
func TestDecode(t *testing.T) {
	cases := []struct {
		fixture string
		batch   bool
		kind    string
		addr    string
		amount  uint64
		txID    string
		fee     uint64 // from Avalanche's Data API: consumed less produced
	}{
		// block 5,000,026 (pre-ApricotPhase5: one bare tx)
		{"import_single", false, KindImport, "32076728edbfa8c5667f42a4807877a1b59e7853", 1_504_000_000_000, "281cH31YyMVYNVYUwLfkVzFNAyyMVZJp9raTwGwtXyoRnLDy2Q", 1_000_000},
		// block 5,000,013
		{"export_single", false, KindExport, "62090986559042b4323850656becfd842180b8d5", 102_000_000, "2fXHyPJDtMrzGNNtsQcCxL3ef5XPQaqzWnU3Vi2t735A37Ms2B", 1_000_000},
		// block 102,700,788 (post-SAE, batch format)
		{"import_batch", true, KindImport, "a7eddcfb42a1ae98a512d0236430fbf3e9d079b9", 2_010_700_004_199, "rNW1iEkPjZBghJ5tfyazuQuB1EXn8kWHUWmXba8gAQLPTyfQh", 10_000_000},
		// block 102,769,151
		{"export_batch", true, KindExport, "aba80ee5ca072134919283e8b07985397dcbd147", 486_398_542, "2Hc7QVHnktuR3MCbXPPu7NbgVakpmT2eq15SxcoPESu3QdT98h", 168_450},
	}
	for _, c := range cases {
		t.Run(c.fixture, func(t *testing.T) {
			raw := fixture(t, c.fixture)
			for _, batch := range []bool{c.batch, !c.batch} { // a wrong format hint falls back
				got, fees, err := Decode(raw, batch, MainnetAVAXAssetID)
				if err != nil {
					t.Fatal(err)
				}
				if len(got) != 1 {
					t.Fatalf("got %d transfers, want 1", len(got))
				}
				g := got[0]
				if g.Kind != c.kind || hex.EncodeToString(g.Address[:]) != c.addr || g.Amount != c.amount || g.TxID.String() != c.txID {
					t.Fatalf("got %s %x %d %s", g.Kind, g.Address, g.Amount, g.TxID)
				}
				if len(fees) != 1 || fees[0] != (Fee{TxID: g.TxID, Kind: c.kind, Amount: c.fee}) {
					t.Fatalf("fees %+v, want %d", fees, c.fee)
				}
				if want := new(big.Int).Mul(new(big.Int).SetUint64(c.amount), big.NewInt(1e9)); g.AmountWei().Cmp(want) != 0 {
					t.Fatalf("wei %s", g.AmountWei())
				}
			}
		})
	}
}

func TestLinks(t *testing.T) {
	exports, spent, err := Links(fixture(t, "export_batch"), true)
	if err != nil || len(spent) != 0 || len(exports) != 1 || exports[0].String() != "2Hc7QVHnktuR3MCbXPPu7NbgVakpmT2eq15SxcoPESu3QdT98h" {
		t.Fatalf("export: %v %v %v", exports, spent, err)
	}
	exports, spent, err = Links(fixture(t, "import_single"), true)
	if err != nil || len(exports) != 0 || len(spent) == 0 || spent[0] == ([32]byte{}) {
		t.Fatalf("import: %v %v %v", exports, spent, err)
	}
	if _, _, err := Links([]byte{1, 2, 3}, true); err == nil {
		t.Fatal("garbage must fail")
	}
}

func TestDecodeSkipsOtherAssets(t *testing.T) {
	got, fees, err := Decode(fixture(t, "import_batch"), true, [32]byte{1})
	if err != nil || len(got) != 0 || len(fees) != 0 {
		t.Fatalf("got %v %v", got, err)
	}
}

func TestDecodeEmptyAndGarbage(t *testing.T) {
	if got, _, err := Decode(nil, true, MainnetAVAXAssetID); err != nil || got != nil {
		t.Fatalf("empty: %v %v", got, err)
	}
	raw := fixture(t, "import_batch")
	if _, _, err := Decode(append(raw, 0), true, MainnetAVAXAssetID); err == nil {
		t.Fatal("trailing byte accepted")
	}
}
