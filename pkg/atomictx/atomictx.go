// Package atomictx decodes C-Chain atomic transactions (ImportTx/ExportTx)
// from a block's ExtData (raw_blocks.block_extra_data).
//
// Atomic txs move AVAX between the C-Chain and the P/X-Chains. They are not
// EVM transactions and leave no trace, so native balances built from traces
// miss them: an ImportTx credits C-Chain addresses (its EVMOutputs) and an
// ExportTx debits them (its EVMInputs, fee included).
//
// The types below mirror coreth's plugin/evm/atomic types field for field and
// are registered at the same codec type IDs, so the wire format matches without
// pulling in the coreth module.
package atomictx

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"math/big"

	"github.com/ava-labs/avalanchego/codec"
	"github.com/ava-labs/avalanchego/codec/linearcodec"
	"github.com/ava-labs/avalanchego/ids"
	"github.com/ava-labs/avalanchego/snow"
	"github.com/ava-labs/avalanchego/vms/components/avax"
	"github.com/ava-labs/avalanchego/vms/components/verify"
	"github.com/ava-labs/avalanchego/vms/secp256k1fx"
)

// MainnetAVAXAssetID is the AVAX asset on mainnet
// (FvwEAhmxKfeiG8SnEvq42hc6whRyY3EFYAvebMqDNDGCgxN5Z).
var MainnetAVAXAssetID = ids.ID{
	0x21, 0xe6, 0x73, 0x17, 0xcb, 0xc4, 0xbe, 0x2a, 0xeb, 0x00, 0x67, 0x7a, 0xd6, 0x46, 0x27, 0x78,
	0xa8, 0xf5, 0x22, 0x74, 0xb9, 0xd6, 0x05, 0xdf, 0x25, 0x91, 0xb2, 0x30, 0x27, 0xa8, 0x7d, 0xff,
}

// MainnetApricotPhase5Time is when mainnet blocks switched from one atomic tx
// (a bare Tx) to a batch ([]*Tx) in ExtData.
const MainnetApricotPhase5Time = 1638468000 // 2021-12-02 18:00 UTC

// X2CRate converts nAVAX (atomic amounts) to wei (C-Chain balances).
var X2CRate = big.NewInt(1_000_000_000)

// EVMOutput is an ImportTx credit to a C-Chain address.
type EVMOutput struct {
	Address [20]byte `serialize:"true"`
	Amount  uint64   `serialize:"true"`
	AssetID ids.ID   `serialize:"true"`
}

// EVMInput is an ExportTx debit from a C-Chain address.
type EVMInput struct {
	Address [20]byte `serialize:"true"`
	Amount  uint64   `serialize:"true"`
	AssetID ids.ID   `serialize:"true"`
	Nonce   uint64   `serialize:"true"`
}

// unsignedAtomicTx is the interface field the codec resolves by type ID.
type unsignedAtomicTx interface{ atomicTx() }

// UnsignedImportTx mirrors coreth's atomic.UnsignedImportTx.
type UnsignedImportTx struct {
	NetworkID      uint32                    `serialize:"true"`
	BlockchainID   ids.ID                    `serialize:"true"`
	SourceChain    ids.ID                    `serialize:"true"`
	ImportedInputs []*avax.TransferableInput `serialize:"true"`
	Outs           []EVMOutput               `serialize:"true"`
}

// UnsignedExportTx mirrors coreth's atomic.UnsignedExportTx.
type UnsignedExportTx struct {
	NetworkID        uint32                     `serialize:"true"`
	BlockchainID     ids.ID                     `serialize:"true"`
	DestinationChain ids.ID                     `serialize:"true"`
	Ins              []EVMInput                 `serialize:"true"`
	ExportedOutputs  []*avax.TransferableOutput `serialize:"true"`
}

func (*UnsignedImportTx) atomicTx() {}
func (*UnsignedExportTx) atomicTx() {}

// signedTx mirrors coreth's atomic.Tx.
type signedTx struct {
	Unsigned unsignedAtomicTx    `serialize:"true"`
	Creds    []verify.Verifiable `serialize:"true"`
}

const codecVersion = 0

var atomicCodec codec.Manager

func init() {
	c := linearcodec.NewDefault()
	errs := []error{
		c.RegisterType(&UnsignedImportTx{}), // 0
		c.RegisterType(&UnsignedExportTx{}), // 1
	}
	c.SkipRegistrations(3)
	errs = append(errs,
		c.RegisterType(&secp256k1fx.TransferInput{}),  // 5
		c.RegisterType(&secp256k1fx.MintOutput{}),     // 6
		c.RegisterType(&secp256k1fx.TransferOutput{}), // 7
		c.RegisterType(&secp256k1fx.MintOperation{}),  // 8
		c.RegisterType(&secp256k1fx.Credential{}),     // 9
		c.RegisterType(&secp256k1fx.Input{}),          // 10
		c.RegisterType(&secp256k1fx.OutputOwners{}),   // 11
	)
	m := codec.NewManager(math.MaxInt32)
	errs = append(errs, m.RegisterCodec(codecVersion, c))
	if err := errors.Join(errs...); err != nil {
		panic(err)
	}
	atomicCodec = m
}

// Kind of an atomic transfer.
const (
	KindImport = "import"
	KindExport = "export"
)

// Transfer is one AVAX movement between a C-Chain address and shared memory.
// Import credits Address, Export debits it. Amount is in nAVAX.
type Transfer struct {
	TxID       ids.ID
	TxIndex    uint16 // position of the atomic tx in the block
	Index      uint16 // position of the output (import) or input (export) in the tx
	Kind       string
	Address    [20]byte
	Amount     uint64
	OtherChain ids.ID // source chain (import) or destination chain (export)
}

// Fee is the AVAX one atomic tx burned: what it consumed less what it produced.
type Fee struct {
	TxID    ids.ID
	TxIndex uint16 // position of the atomic tx in the block
	Kind    string
	Amount  uint64 // nAVAX
}

// AmountWei is the transfer amount in wei.
func (t Transfer) AmountWei() *big.Int {
	return new(big.Int).Mul(new(big.Int).SetUint64(t.Amount), X2CRate)
}

// ErrDecode wraps every ExtData decoding failure.
var ErrDecode = errors.New("atomictx: decode ExtData")

// Decode parses a block's ExtData and returns its AVAX transfers and the fee of
// each tx that paid one. Non-AVAX assets are skipped. batch selects the post-ApricotPhase5 format; if the
// bytes do not parse in that format the other one is tried, since the codec
// rejects trailing bytes and the two cannot both parse.
func Decode(extData []byte, batch bool, avaxAssetID ids.ID) ([]Transfer, []Fee, error) {
	if len(extData) == 0 {
		return nil, nil, nil
	}
	txs, err := unmarshalAny(extData, batch)
	if err != nil {
		return nil, nil, err
	}
	var out []Transfer
	var fees []Fee
	for i, tx := range txs {
		txID, err := tx.id()
		if err != nil {
			return nil, nil, err
		}
		var kind string
		var consumed, produced uint64
		switch u := tx.Unsigned.(type) {
		case *UnsignedImportTx:
			kind = KindImport
			for _, in := range u.ImportedInputs {
				if in.AssetID() == avaxAssetID {
					consumed += in.Input().Amount()
				}
			}
			for j, o := range u.Outs {
				if o.AssetID != avaxAssetID {
					continue
				}
				produced += o.Amount
				out = append(out, Transfer{TxID: txID, TxIndex: uint16(i), Index: uint16(j), Kind: KindImport,
					Address: o.Address, Amount: o.Amount, OtherChain: u.SourceChain})
			}
		case *UnsignedExportTx:
			kind = KindExport
			for _, o := range u.ExportedOutputs {
				if o.AssetID() == avaxAssetID {
					produced += o.Output().Amount()
				}
			}
			for j, in := range u.Ins {
				if in.AssetID != avaxAssetID {
					continue
				}
				consumed += in.Amount
				out = append(out, Transfer{TxID: txID, TxIndex: uint16(i), Index: uint16(j), Kind: KindExport,
					Address: in.Address, Amount: in.Amount, OtherChain: u.DestinationChain})
			}
		default:
			return nil, nil, fmt.Errorf("%w: tx %d has unknown type %T", ErrDecode, i, tx.Unsigned)
		}
		if consumed < produced {
			return nil, nil, fmt.Errorf("%w: tx %d produces %d nAVAX from %d", ErrDecode, i, produced, consumed)
		}
		if consumed > produced {
			fees = append(fees, Fee{TxID: txID, TxIndex: uint16(i), Kind: kind, Amount: consumed - produced})
		}
	}
	return out, fees, nil
}

// Links returns the IDs of the block's export txs, and of the txs on other
// chains whose outputs its import txs spend.
func Links(extData []byte, batch bool) (exports, spent []ids.ID, err error) {
	txs, err := unmarshalAny(extData, batch)
	if err != nil {
		return nil, nil, err
	}
	for _, tx := range txs {
		switch u := tx.Unsigned.(type) {
		case *UnsignedExportTx:
			id, err := tx.id()
			if err != nil {
				return nil, nil, err
			}
			exports = append(exports, id)
		case *UnsignedImportTx:
			for _, in := range u.ImportedInputs {
				spent = append(spent, in.TxID)
			}
		}
	}
	return exports, spent, nil
}

func (tx *signedTx) id() (ids.ID, error) {
	raw, err := atomicCodec.Marshal(codecVersion, tx)
	if err != nil {
		return ids.Empty, fmt.Errorf("%w: re-marshal tx: %v", ErrDecode, err)
	}
	return sha256.Sum256(raw), nil
}

// unmarshalAny tries the expected format, then the other one.
func unmarshalAny(b []byte, batch bool) ([]*signedTx, error) {
	txs, err := unmarshal(b, batch)
	if err != nil {
		var err2 error
		if txs, err2 = unmarshal(b, !batch); err2 != nil {
			return nil, fmt.Errorf("%w: %v", ErrDecode, err)
		}
	}
	return txs, nil
}

func unmarshal(b []byte, batch bool) ([]*signedTx, error) {
	if batch {
		var txs []*signedTx
		if _, err := atomicCodec.Unmarshal(b, &txs); err != nil {
			return nil, err
		}
		return txs, nil
	}
	tx := &signedTx{}
	if _, err := atomicCodec.Unmarshal(b, tx); err != nil {
		return nil, err
	}
	return []*signedTx{tx}, nil
}

// Interface checks: the codec only accepts registered types that implement
// the field's interface.
var (
	_ avax.TransferableIn       = (*secp256k1fx.TransferInput)(nil)
	_ avax.TransferableOut      = (*secp256k1fx.TransferOutput)(nil)
	_ verify.Verifiable         = (*secp256k1fx.Credential)(nil)
	_ snow.ContextInitializable = (*secp256k1fx.TransferOutput)(nil)
)
