package evmsyncer

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"icicle/pkg/evmrpc"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// captureConn records the insert statement and the rows appended to it.
type captureConn struct {
	driver.Conn
	query string
	rows  [][]any
}

func (c *captureConn) PrepareBatch(_ context.Context, q string, _ ...driver.PrepareBatchOption) (driver.Batch, error) {
	c.query = q
	return &captureBatch{conn: c}, nil
}

type captureBatch struct {
	driver.Batch
	conn *captureConn
}

func (b *captureBatch) Append(v ...any) error { b.conn.rows = append(b.conn.rows, v); return nil }
func (b *captureBatch) Send() error           { return nil }
func (b *captureBatch) Abort() error          { return nil }
func (b *captureBatch) Rows() int             { return len(b.conn.rows) }

// column returns the value appended for a column of the captured insert.
func (c *captureConn) column(t *testing.T, row int, name string) any {
	t.Helper()
	list := c.query[strings.Index(c.query, "(")+1 : strings.LastIndex(c.query, ")")]
	for i, col := range strings.Split(list, ",") {
		if strings.TrimSpace(col) == name {
			return c.rows[row][i]
		}
	}
	t.Fatalf("no column %s in %s", name, c.query)
	return nil
}

// Prices are from C-Chain block 104073124, tx 0x0a738f09...: the sender's
// balance dropped by gasUsed * effectiveGasPrice, not gasUsed * gasPrice.
func TestInsertTransactionsStoresChargedGasPrice(t *testing.T) {
	const (
		baseFee  = uint64(20098739809)
		tip      = uint64(2129134748)
		txPrice  = uint64(22227874557)
		effPrice = uint64(22129134748)
	)
	hash := "0x" + strings.Repeat("ab", 32)
	addr := "0x" + strings.Repeat("cd", 20)
	for name, tc := range map[string]struct {
		effective string
		want      uint64
	}{
		"receipt is lower than the tx price": {fmt.Sprintf("0x%x", effPrice), effPrice},
		"receipt equals the tx price":        {fmt.Sprintf("0x%x", txPrice), txPrice},
		"node omits effectiveGasPrice":       {"", txPrice},
	} {
		t.Run(name, func(t *testing.T) {
			b := &evmrpc.NormalizedBlock{
				Block: evmrpc.Block{
					Number: "0x63407a4", Hash: hash, Timestamp: "0x6b2e6d72",
					BaseFeePerGas: fmt.Sprintf("0x%x", baseFee),
					Transactions: []evmrpc.Transaction{{
						Hash: hash, TransactionIndex: "0x0", From: addr, To: addr, Nonce: "0x1",
						Value: "0x0", Gas: "0x618a7", GasPrice: fmt.Sprintf("0x%x", txPrice), Input: "0x",
						Type: "0x2", MaxFeePerGas: "0x9cf17949c", MaxPriorityFeePerGas: fmt.Sprintf("0x%x", tip),
					}},
				},
				Receipts: []evmrpc.Receipt{{GasUsed: "0x5b246", Status: "0x1", EffectiveGasPrice: tc.effective}},
			}
			conn := &captureConn{}
			if err := InsertTransactions(context.Background(), conn, 43114, []*evmrpc.NormalizedBlock{b}, 0); err != nil {
				t.Fatal(err)
			}
			if len(conn.rows) != 1 {
				t.Fatalf("appended %d rows, want 1", len(conn.rows))
			}
			if got := conn.column(t, 0, "gas_price"); got != tc.want {
				t.Errorf("gas_price = %v, want %d", got, tc.want)
			}
			// The tip does not depend on which base fee the block ran at.
			if got := conn.column(t, 0, "priority_fee_per_gas").(*uint64); got == nil || *got != tip {
				t.Errorf("priority_fee_per_gas = %v, want %d", got, tip)
			}
		})
	}
}
