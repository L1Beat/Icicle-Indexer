package evmsyncer

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"golang.org/x/crypto/sha3"

	"icicle/pkg/evmrpc"
)

// testdata/txsize_cchain.json holds real C-Chain transactions as the RPC returns
// them (blocks 64,000,000 and 102,772,736, legacy and EIP-1559, plus two Warp
// receives with large access lists) and, for the Warp ones, the byte length of
// eth_getRawTransactionByHash.
func TestTxEncodedSizeMatchesChain(t *testing.T) {
	data, err := os.ReadFile("testdata/txsize_cchain.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Transactions []evmrpc.Transaction `json:"transactions"`
		RawSizes     map[string]uint32    `json:"raw_sizes"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Transactions) == 0 {
		t.Fatal("no transactions in fixture")
	}
	for _, tx := range fixture.Transactions {
		raw, err := txEncoding(tx)
		if err != nil || raw == nil {
			t.Fatalf("encode %s: %v", tx.Hash, err)
		}
		// The tx hash is keccak256 of its encoding, so a matching hash proves the
		// rebuilt bytes are exactly the on-chain bytes.
		h := sha3.NewLegacyKeccak256()
		h.Write(raw)
		if got := "0x" + hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, tx.Hash) {
			t.Errorf("tx %s (type %s) rebuilt with hash %s", tx.Hash, tx.Type, got)
		}
		size, err := txEncodedSize(tx)
		if err != nil || size == 0 {
			t.Fatalf("size %s: %d %v", tx.Hash, size, err)
		}
		if want, ok := fixture.RawSizes[tx.Hash]; ok && size != want {
			t.Errorf("tx %s size %d, raw tx is %d bytes", tx.Hash, size, want)
		}
	}
}

func TestTxEncodedSizeUnknownType(t *testing.T) {
	size, err := txEncodedSize(evmrpc.Transaction{Type: "0x3"})
	if err != nil || size != 0 {
		t.Fatalf("blob tx: got %d, %v, want 0, nil", size, err)
	}
}
