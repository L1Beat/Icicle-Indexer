package api

import (
	"context"
	"math/big"
	"net/http"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandleListTxs_Success(t *testing.T) {
	mock := &MockConn{
		QueryFunc: func(ctx context.Context, query string, args ...interface{}) (driver.Rows, error) {
			return NewMockRows(
				[]string{"chain_id", "hash", "block_number", "block_time", "transaction_index", "from", "to", "value", "gas_limit", "gas_price", "gas_used", "success", "type"},
				[][]interface{}{
					{uint32(43114), [32]byte{0x12}, uint32(12345678), time.Now(), uint16(0), [20]byte{0x74}, []byte{0x75}, *big.NewInt(1000000), uint32(21000), uint64(25000000000), uint32(21000), true, uint8(2)},
				},
			), nil
		},
	}

	server := NewTestServer(mock)
	w := MakeRequest(t, server, "GET", "/api/v1/data/evm/43114/txs")

	AssertJSONResponse(t, w, http.StatusOK)
	AssertCORSHeaders(t, w)

	resp := ParseResponse[Response](t, w)
	require.NotNil(t, resp.Data)
	require.NotNil(t, resp.Meta)
}

func TestHandleListTxs_InvalidChainID(t *testing.T) {
	mock := &MockConn{}
	server := NewTestServer(mock)
	w := MakeRequest(t, server, "GET", "/api/v1/data/evm/invalid/txs")

	AssertErrorResponse(t, w, http.StatusBadRequest, ErrInvalidParameter)
}

func TestHandleListTxs_DatabaseError(t *testing.T) {
	mock := &MockConn{
		QueryFunc: func(ctx context.Context, query string, args ...interface{}) (driver.Rows, error) {
			return nil, ErrMockDB
		},
	}

	server := NewTestServer(mock)
	w := MakeRequest(t, server, "GET", "/api/v1/data/evm/43114/txs")

	AssertErrorResponse(t, w, http.StatusInternalServerError, ErrInternalError)
}

func TestHandleListTxs_Pagination(t *testing.T) {
	mock := &MockConn{
		QueryFunc: func(ctx context.Context, query string, args ...interface{}) (driver.Rows, error) {
			// chain, chain and limit+1+offset for the block range, then limit+1 and offset
			assert.Equal(t, []interface{}{uint32(43114), uint32(43114), 76, 26, 50}, args)
			return NewMockRows([]string{"chain_id", "hash", "block_number", "block_time", "transaction_index", "from", "to", "value", "gas_limit", "gas_price", "gas_used", "success", "type"}, [][]interface{}{}), nil
		},
	}

	server := NewTestServer(mock)
	w := MakeRequest(t, server, "GET", "/api/v1/data/evm/43114/txs?limit=25&offset=50")

	AssertJSONResponse(t, w, http.StatusOK)
	resp := ParseResponse[Response](t, w)
	assert.Equal(t, 25, resp.Meta.Limit)
	assert.Equal(t, 50, resp.Meta.Offset)
}

func TestHandleGetTx_Success(t *testing.T) {
	mock := &MockConn{
		QueryRowFunc: func(ctx context.Context, query string, args ...interface{}) driver.Row {
			return &MockRow{
				scanFunc: func(dest ...interface{}) error {
					*dest[0].(*uint32) = 43114
					*dest[1].(*[32]byte) = [32]byte{0x12, 0x34}
					*dest[2].(*uint32) = 12345678
					*dest[3].(*time.Time) = time.Now()
					*dest[4].(*uint16) = 0
					*dest[5].(*[20]byte) = [20]byte{0x74}
					*dest[6].(*[]byte) = []byte{0x75}
					*dest[7].(*big.Int) = *big.NewInt(1000000000000000000)
					*dest[8].(*uint32) = 21000
					*dest[9].(*uint64) = 25000000000
					*dest[10].(*uint32) = 21000
					*dest[11].(*bool) = true
					*dest[12].(*uint8) = 2
					return nil
				},
			}
		},
	}

	server := NewTestServer(mock)
	w := MakeRequest(t, server, "GET", "/api/v1/data/evm/43114/txs/0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef")

	AssertJSONResponse(t, w, http.StatusOK)
	AssertCORSHeaders(t, w)
}

func TestHandleGetTx_NotFound(t *testing.T) {
	mock := &MockConn{
		QueryRowFunc: func(ctx context.Context, query string, args ...interface{}) driver.Row {
			return &MockRow{err: ErrMockDB}
		},
	}

	server := NewTestServer(mock)
	w := MakeRequest(t, server, "GET", "/api/v1/data/evm/43114/txs/0x0000000000000000000000000000000000000000000000000000000000000000")

	AssertErrorResponse(t, w, http.StatusNotFound, ErrNotFound)
}

func TestHandleGetTx_InvalidHash(t *testing.T) {
	mock := &MockConn{}
	server := NewTestServer(mock)
	w := MakeRequest(t, server, "GET", "/api/v1/data/evm/43114/txs/invalidhash")

	AssertErrorResponse(t, w, http.StatusBadRequest, ErrInvalidParameter)
}

func TestHandleGetTx_InvalidChainID(t *testing.T) {
	mock := &MockConn{}
	server := NewTestServer(mock)
	w := MakeRequest(t, server, "GET", "/api/v1/data/evm/invalid/txs/0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef")

	AssertErrorResponse(t, w, http.StatusBadRequest, ErrInvalidParameter)
}

func TestHandleAddressTxs_Success(t *testing.T) {
	mock := &MockConn{
		QueryFunc: func(ctx context.Context, query string, args ...interface{}) (driver.Rows, error) {
			return NewMockRows(
				[]string{"chain_id", "hash", "block_number", "block_time", "transaction_index", "from", "to", "value", "gas_limit", "gas_price", "gas_used", "success", "type"},
				[][]interface{}{
					{uint32(43114), [32]byte{0x12}, uint32(12345678), time.Now(), uint16(0), [20]byte{0x74}, []byte{0x75}, *big.NewInt(1000000), uint32(21000), uint64(25000000000), uint32(21000), true, uint8(2)},
				},
			), nil
		},
	}

	server := NewTestServer(mock)
	w := MakeRequest(t, server, "GET", "/api/v1/data/evm/43114/address/0x742d35Cc6634C0532925a3b844Bc9e7595f0A521/txs")

	AssertJSONResponse(t, w, http.StatusOK)
	AssertCORSHeaders(t, w)
}

func TestHandleAddressTxs_InvalidAddress(t *testing.T) {
	mock := &MockConn{}
	server := NewTestServer(mock)
	w := MakeRequest(t, server, "GET", "/api/v1/data/evm/43114/address/invalidaddress/txs")

	AssertErrorResponse(t, w, http.StatusBadRequest, ErrInvalidParameter)
}

func TestHandleAddressTxs_InvalidChainID(t *testing.T) {
	mock := &MockConn{}
	server := NewTestServer(mock)
	w := MakeRequest(t, server, "GET", "/api/v1/data/evm/invalid/address/0x742d35Cc6634C0532925a3b844Bc9e7595f0A521/txs")

	AssertErrorResponse(t, w, http.StatusBadRequest, ErrInvalidParameter)
}

func TestHandleAddressTxs_DatabaseError(t *testing.T) {
	mock := &MockConn{
		QueryFunc: func(ctx context.Context, query string, args ...interface{}) (driver.Rows, error) {
			return nil, ErrMockDB
		},
	}

	server := NewTestServer(mock)
	w := MakeRequest(t, server, "GET", "/api/v1/data/evm/43114/address/0x742d35Cc6634C0532925a3b844Bc9e7595f0A521/txs")

	AssertErrorResponse(t, w, http.StatusInternalServerError, ErrInternalError)
}

func TestHandleAddressTxs_Pagination(t *testing.T) {
	mock := &MockConn{
		QueryFunc: func(ctx context.Context, query string, args ...interface{}) (driver.Rows, error) {
			// args: chainID, addrHex, fetchLimit, offset
			require.Len(t, args, 4)
			assert.Contains(t, query, "FROM address_txs")
			assert.Equal(t, 11, args[2]) // fetchLimit = limit+1
			assert.Equal(t, 20, args[3])
			return NewMockRows([]string{"chain_id", "hash", "block_number", "block_time", "transaction_index", "from", "to", "value", "gas_limit", "gas_price", "gas_used", "success", "type"}, [][]interface{}{}), nil
		},
	}

	server := NewTestServer(mock)
	w := MakeRequest(t, server, "GET", "/api/v1/data/evm/43114/address/0x742d35Cc6634C0532925a3b844Bc9e7595f0A521/txs?limit=10&offset=20")

	AssertJSONResponse(t, w, http.StatusOK)
	resp := ParseResponse[Response](t, w)
	assert.Equal(t, 10, resp.Meta.Limit)
	assert.Equal(t, 20, resp.Meta.Offset)
}

func TestHandleListTxs_MethodNotAllowed(t *testing.T) {
	mock := &MockConn{}
	server := NewTestServer(mock)

	w := MakeRequest(t, server, "POST", "/api/v1/data/evm/43114/txs")
	require.Equal(t, http.StatusMethodNotAllowed, w.Code)
}

// The address lookup reads address_txs ordered by its whole sorting key, so
// ClickHouse reads newest-first and stops after one page.
func TestHandleAddressTxs_ReadsLookupInKeyOrder(t *testing.T) {
	var gotQuery string
	var gotArgs []interface{}
	mock := &MockConn{QueryFunc: func(ctx context.Context, query string, args ...interface{}) (driver.Rows, error) {
		gotQuery, gotArgs = query, args
		return NewMockRows(nil, nil), nil
	}}
	server := NewTestServer(mock)

	w := MakeRequest(t, server, "GET", "/api/v1/data/evm/43114/address/0x742d35Cc6634C0532925a3b844Bc9e7595f0A521/txs?limit=10&cursor=500:3")
	AssertJSONResponse(t, w, http.StatusOK)
	assert.Contains(t, gotQuery, "FROM address_txs")
	assert.Contains(t, gotQuery, "ORDER BY chain_id DESC, address DESC, block_number DESC, transaction_index DESC")
	assert.Contains(t, gotQuery, "(block_number, transaction_index) < (?, ?)")
	assert.NotContains(t, gotQuery, "raw_txs")
	assert.Equal(t, []interface{}{uint32(43114), "742d35cc6634c0532925a3b844bc9e7595f0a521", uint64(500), uint64(500), uint16(3), 11, 0}, gotArgs)
}

// Internal txs page by (block, tx index, trace position): next_cursor carries
// all three, so a page ending inside a tx resumes at its next trace.
func TestHandleAddressInternalTxs_TraceCursor(t *testing.T) {
	var gotQuery string
	var gotArgs []interface{}
	from := [20]byte{1}
	mock := &MockConn{QueryFunc: func(ctx context.Context, query string, args ...interface{}) (driver.Rows, error) {
		gotQuery, gotArgs = query, args
		row := func(trace []uint16) []interface{} {
			return []interface{}{[32]byte{9}, uint32(500), time.Now(), uint16(3), trace, from, []byte{}, *big.NewInt(1), uint32(0), "CALL", true}
		}
		return NewMockRows(nil, [][]interface{}{row([]uint16{0, 1}), row([]uint16{0})}), nil
	}}
	server := NewTestServer(mock)
	base := "/api/v1/data/evm/43114/address/0x742d35Cc6634C0532925a3b844Bc9e7595f0A521/internal-txs?limit=1"

	w := MakeRequest(t, server, "GET", base)
	AssertJSONResponse(t, w, http.StatusOK)
	assert.Contains(t, gotQuery, "FROM address_traces")
	assert.Contains(t, gotQuery, "trace_address DESC")
	assert.Contains(t, w.Body.String(), `"next_cursor":"500:3:0.1"`)

	MakeRequest(t, server, "GET", base+"&cursor=500:3:0.1")
	assert.Contains(t, gotQuery, "(block_number, transaction_index, trace_address) < (?, ?, ?)")
	assert.Equal(t, []interface{}{uint32(43114), "742d35cc6634c0532925a3b844bc9e7595f0a521", uint32(500), uint32(500), uint16(3), []uint16{0, 1}, 2, 0}, gotArgs)

	// A top-level call has an empty trace position.
	MakeRequest(t, server, "GET", base+"&cursor=500:3:")
	assert.Equal(t, []uint16{}, gotArgs[5])

	// The old <block>:<tx_index> cursor still works.
	MakeRequest(t, server, "GET", base+"&cursor=500:3")
	assert.Contains(t, gotQuery, "(block_number, transaction_index) < (?, ?)")
	assert.Equal(t, []interface{}{uint32(43114), "742d35cc6634c0532925a3b844bc9e7595f0a521", uint32(500), uint32(500), uint16(3), 2, 0}, gotArgs)
}
