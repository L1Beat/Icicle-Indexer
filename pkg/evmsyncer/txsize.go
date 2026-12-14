package evmsyncer

import (
	"encoding/json"
	"fmt"
	"math/big"

	"github.com/ava-labs/libevm/rlp"

	"icicle/pkg/evmrpc"
)

// Transaction encodings, field order as in the Ethereum spec. They are spelled
// out here instead of using libevm core/types, which would pull the blob-tx
// KZG crypto libraries into the indexer for a byte count.
type legacyTxRLP struct {
	Nonce    uint64
	GasPrice *big.Int
	Gas      uint64
	To       []byte // empty for contract creation
	Value    *big.Int
	Data     []byte
	V, R, S  *big.Int
}

type accessListTxRLP struct {
	ChainID    *big.Int
	Nonce      uint64
	GasPrice   *big.Int
	Gas        uint64
	To         []byte
	Value      *big.Int
	Data       []byte
	AccessList []accessTupleRLP
	V, R, S    *big.Int
}

type dynamicFeeTxRLP struct {
	ChainID    *big.Int
	Nonce      uint64
	GasTipCap  *big.Int
	GasFeeCap  *big.Int
	Gas        uint64
	To         []byte
	Value      *big.Int
	Data       []byte
	AccessList []accessTupleRLP
	V, R, S    *big.Int
}

type accessTupleRLP struct {
	Address     []byte
	StorageKeys [][]byte
}

// txEncodedSize returns the canonical encoded size of an RPC transaction in
// bytes: the length eth_getRawTransactionByHash would return (RLP for legacy
// transactions, type byte + RLP for typed ones). It returns 0 with no error for
// transaction types it does not encode (blob and newer types, none of which the
// C-Chain accepts today), so callers store 0 as "size unknown".
func txEncodedSize(tx evmrpc.Transaction) (uint32, error) {
	raw, err := txEncoding(tx)
	if err != nil || raw == nil {
		return 0, err
	}
	return uint32(len(raw)), nil
}

// txEncoding rebuilds the signed transaction bytes from the RPC fields. It
// returns nil, nil for types it does not encode.
func txEncoding(tx evmrpc.Transaction) ([]byte, error) {
	txType := uint64(0)
	if tx.Type != "" {
		t, err := hexToUint64(tx.Type)
		if err != nil {
			return nil, fmt.Errorf("parse type: %w", err)
		}
		txType = t
	}
	if txType > 2 {
		return nil, nil
	}

	nonce, err := hexToUint64(tx.Nonce)
	if err != nil {
		return nil, fmt.Errorf("parse nonce: %w", err)
	}
	gas, err := hexToUint64(tx.Gas)
	if err != nil {
		return nil, fmt.Errorf("parse gas: %w", err)
	}
	ints := map[string]*big.Int{}
	for name, hex := range map[string]string{
		"value": tx.Value, "gasPrice": tx.GasPrice, "v": tx.V, "r": tx.R, "s": tx.S,
		"chainId": tx.ChainId, "maxPriorityFeePerGas": tx.MaxPriorityFeePerGas, "maxFeePerGas": tx.MaxFeePerGas,
	} {
		n, err := hexToBigInt(hex)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		ints[name] = n
	}
	data, err := hexToBytes(tx.Input)
	if err != nil {
		return nil, fmt.Errorf("parse input: %w", err)
	}
	to := []byte{}
	if tx.To != "" && tx.To != "0x" {
		if to, err = hexToBytes(tx.To); err != nil {
			return nil, fmt.Errorf("parse to: %w", err)
		}
	}

	if txType == 0 {
		return rlp.EncodeToBytes(&legacyTxRLP{
			Nonce: nonce, GasPrice: ints["gasPrice"], Gas: gas, To: to, Value: ints["value"], Data: data,
			V: ints["v"], R: ints["r"], S: ints["s"],
		})
	}

	accessList := []accessTupleRLP{}
	if len(tx.AccessList) > 0 {
		var entries []AccessListEntry
		if err := json.Unmarshal(tx.AccessList, &entries); err != nil {
			return nil, fmt.Errorf("parse access list: %w", err)
		}
		for _, e := range entries {
			addr, err := hexToBytes(e.Address)
			if err != nil {
				return nil, fmt.Errorf("parse access list address: %w", err)
			}
			keys := make([][]byte, len(e.StorageKeys))
			for i, k := range e.StorageKeys {
				if keys[i], err = hexToBytes(k); err != nil {
					return nil, fmt.Errorf("parse storage key: %w", err)
				}
			}
			accessList = append(accessList, accessTupleRLP{Address: addr, StorageKeys: keys})
		}
	}

	var payload interface{}
	if txType == 1 {
		payload = &accessListTxRLP{
			ChainID: ints["chainId"], Nonce: nonce, GasPrice: ints["gasPrice"], Gas: gas, To: to,
			Value: ints["value"], Data: data, AccessList: accessList, V: ints["v"], R: ints["r"], S: ints["s"],
		}
	} else {
		payload = &dynamicFeeTxRLP{
			ChainID: ints["chainId"], Nonce: nonce, GasTipCap: ints["maxPriorityFeePerGas"], GasFeeCap: ints["maxFeePerGas"],
			Gas: gas, To: to, Value: ints["value"], Data: data, AccessList: accessList, V: ints["v"], R: ints["r"], S: ints["s"],
		}
	}
	body, err := rlp.EncodeToBytes(payload)
	if err != nil {
		return nil, err
	}
	return append([]byte{byte(txType)}, body...), nil
}
