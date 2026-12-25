// Package metriccatalog describes every EVM timeseries metric the indexer
// writes to the metrics table (sql/evm_metrics/*.sql): what it measures, its
// unit, how its values combine across periods, and when it starts.
//
// The API serves these definitions on /api/v1/metrics/evm/{chainId}/timeseries
// and the OpenAPI spec lists the names as the {metric} enum, so clients read
// them instead of keeping their own copy. A test fails when a SQL file writes a
// metric name that has no entry here.
//
// Unless stated otherwise, a metric counts top-level transactions from
// raw_txs, failed ones included, and periods are UTC hours, days, weeks
// (starting Sunday) or months, with the same meaning at every granularity.
package metriccatalog

import "sort"

// Aggregation says how a metric's per-period values combine.
const (
	// Sum: a total or count over the period. Values add up across periods.
	Sum = "sum"
	// RunningTotal: the total from genesis through the end of the period. Read
	// the value of the last period in a window, never sum.
	RunningTotal = "running_total"
	// DistinctCount: distinct items within the period. Not additive: the same
	// item can appear in several periods.
	DistinctCount = "distinct_count"
	// Average: a mean within the period, such as a per-second rate (avg_tps)
	// or a per-transaction mean (avg_gas_price). Not additive: weight by the
	// period length or transaction count to combine periods.
	Average = "average"
	// Min, Median, Max: an extreme or median within the period. Not additive.
	Min    = "min"
	Median = "median"
	Max    = "max"
)

// Metric describes one metric name.
type Metric struct {
	Description string
	// Unit of the value: txs, gas, gas_per_second, txs_per_second, wei, nAVAX,
	// USDC, addresses, contracts, messages, signers, bytes, blocks.
	Unit        string
	Aggregation string
	// Since is the first UTC date with meaningful values, when that is later than
	// the chain's genesis. Empty means the series starts at genesis.
	Since string
	// Note flags a known caveat or defect.
	Note string
}

// Metrics maps metric names to their definitions.
var Metrics = map[string]Metric{
	// Transactions and throughput.
	"tx_count": {
		Description: "Top-level transactions.",
		Unit:        "txs", Aggregation: Sum,
	},
	"cumulative_tx_count": {
		Description: "Top-level transactions from genesis through the end of the period.",
		Unit:        "txs", Aggregation: RunningTotal,
	},
	"avg_tps": {
		Description: "tx_count divided by the period's length in seconds, rounded down to an integer.",
		Unit:        "txs_per_second", Aggregation: Average,
	},
	"max_tps": {
		Description: "Most transactions in any one second of block time within the period.",
		Unit:        "txs_per_second", Aggregation: Max,
	},

	// Gas.
	"gas_used": {
		Description: "Gas charged (receipt gas_used) over all transactions.",
		Unit:        "gas", Aggregation: Sum,
	},
	"avg_gps": {
		Description: "Block gas used divided by the period's length in seconds, rounded down to an integer.",
		Unit:        "gas_per_second", Aggregation: Average,
	},
	"max_gps": {
		Description: "Most block gas used in any one second of block time within the period.",
		Unit:        "gas_per_second", Aggregation: Max,
	},
	"gas_limit": {
		Description: "Gas limit over all transactions. Gas-limit padding = gas_limit / gas_used.",
		Unit:        "gas", Aggregation: Sum,
	},
	"gas_limit_calls": {
		Description: "Gas limit over transactions with non-empty calldata (contract creations included; the recipient is not checked).",
		Unit:        "gas", Aggregation: Sum,
	},
	"gas_used_calls": {
		Description: "Gas charged over transactions with non-empty calldata.",
		Unit:        "gas", Aggregation: Sum,
	},
	"tx_count_calls": {
		Description: "Transactions with non-empty calldata. Empty-calldata transactions = tx_count - tx_count_calls.",
		Unit:        "txs", Aggregation: Sum,
	},
	"gas_limit_short_calls": {
		Description: "Gas limit over transactions with 1-68 bytes of calldata (a selector plus up to two words: ERC-20-style transfer/approve calls).",
		Unit:        "gas", Aggregation: Sum,
	},
	"gas_used_short_calls": {
		Description: "Gas charged over transactions with 1-68 bytes of calldata.",
		Unit:        "gas", Aggregation: Sum,
	},
	"tx_count_short_calls": {
		Description: "Transactions with 1-68 bytes of calldata.",
		Unit:        "txs", Aggregation: Sum,
	},
	"half_limit_txs": {
		Description: "Transactions charged exactly half their gas limit (gas_used = gas_limit / 2, rounded either way), the minimum charge since Helicon. Share = half_limit_txs / tx_count.",
		Unit:        "txs", Aggregation: Sum,
		Note: "Computed over every block. Before Helicon (September 2026) a half-limit charge is a coincidence, so values are low.",
	},
	"half_limit_calls": {
		Description: "Transactions with non-empty calldata charged exactly half their gas limit.",
		Unit:        "txs", Aggregation: Sum,
		Note: "Computed over every block. Before Helicon (September 2026) a half-limit charge is a coincidence, so values are low.",
	},

	// Gas price and fees.
	"avg_gas_price": {
		Description: "Mean gas price paid per transaction.",
		Unit:        "wei", Aggregation: Average,
	},
	"max_gas_price": {
		Description: "Highest gas price paid by one transaction.",
		Unit:        "wei", Aggregation: Max,
	},
	"fees_paid": {
		Description: "Fees paid, gas_used × gas price.",
		Unit:        "wei", Aggregation: Sum,
		Note: "Defective: summed in wei in a 64-bit integer, which wraps above about 18.45 AVAX per period, so most values are wrong. Use fees_burned_total.",
	},
	"fees_burned_total": {
		Description: "Fees paid, gas_used × gas price. On the C-Chain all of it is burned.",
		Unit:        "nAVAX", Aggregation: Sum,
	},
	"fees_burned_base": {
		Description: "The base-fee part of fees paid, gas_used × base fee, capped at the gas price paid.",
		Unit:        "nAVAX", Aggregation: Sum,
	},

	// Addresses and contracts.
	"active_addresses": {
		Description: "Distinct addresses that sent or received any call frame, internal calls included. Approximate (ClickHouse uniq).",
		Unit:        "addresses", Aggregation: DistinctCount,
	},
	"active_senders": {
		Description: "Distinct senders of any call frame, internal calls included, so contracts count. Approximate (ClickHouse uniq).",
		Unit:        "addresses", Aggregation: DistinctCount,
	},
	"cumulative_addresses": {
		Description: "Distinct addresses that sent or received any call frame, from genesis through the end of the period.",
		Unit:        "addresses", Aggregation: RunningTotal,
		Note: "Day, week and month values run slightly below hour since a 2026-05 backfill. The hour series is the correct one.",
	},
	"exposed_eoas": {
		Description: "Distinct addresses that have sent at least one top-level transaction (their public key is on-chain), from genesis through the end of the period. Failed transactions count, and EIP-7702-delegated accounts count.",
		Unit:        "addresses", Aggregation: RunningTotal,
	},
	"contracts": {
		Description: "Contracts created: CREATE and CREATE2 frames in successful transactions.",
		Unit:        "contracts", Aggregation: Sum,
	},
	"cumulative_contracts": {
		Description: "Contracts created from genesis through the end of the period.",
		Unit:        "contracts", Aggregation: RunningTotal,
	},
	"deployers": {
		Description: "Distinct addresses that created a contract. Approximate (ClickHouse uniq).",
		Unit:        "addresses", Aggregation: DistinctCount,
	},
	"cumulative_deployers": {
		Description: "Distinct addresses that created a contract, from genesis through the end of the period.",
		Unit:        "addresses", Aggregation: RunningTotal,
	},

	// Blocks and bytes.
	"block_count": {
		Description: "Blocks. Average block size = block_bytes / block_count.",
		Unit:        "blocks", Aggregation: Sum,
	},
	"block_bytes": {
		Description: "Block sizes: the RLP-encoded block, header and transactions.",
		Unit:        "bytes", Aggregation: Sum,
	},
	"tx_bytes": {
		Description: "Encoded transaction sizes (the eth_getRawTransactionByHash length). Average size = tx_bytes / tx_count_sized.",
		Unit:        "bytes", Aggregation: Sum,
		Since: "2026-12-14",
		Note:  "Recorded from 2026-12-14 on. The first period is partial: compare tx_count_sized with tx_count.",
	},
	"tx_count_sized": {
		Description: "Transactions with a recorded size.",
		Unit:        "txs", Aggregation: Sum,
		Since: "2026-12-14",
	},

	// Interchain messaging (Teleporter and Warp).
	"icm_sent": {
		Description: "Teleporter messages sent (SendCrossChainMessage events).",
		Unit:        "messages", Aggregation: Sum,
	},
	"icm_received": {
		Description: "Teleporter messages received (ReceiveCrossChainMessage events).",
		Unit:        "messages", Aggregation: Sum,
	},
	"icm_total": {
		Description: "Teleporter messages sent plus received.",
		Unit:        "messages", Aggregation: Sum,
	},
	"icm_signed_received_l1": {
		Description: "Warp messages delivered to this chain in successful transactions, signed by an L1 (any source other than the P-, X- or C-Chain).",
		Unit:        "messages", Aggregation: Sum,
	},
	"icm_signed_received_primary": {
		Description: "Warp messages delivered to this chain in successful transactions, signed by the Primary Network (source is the P-, X- or C-Chain).",
		Unit:        "messages", Aggregation: Sum,
	},
	"icm_signers_min_l1": {
		Description: "Fewest signers on one L1-signed Warp message delivered in the period (bits set in the signer bitset).",
		Unit:        "signers", Aggregation: Min,
		Note: signerNote,
	},
	"icm_signers_median_l1": {
		Description: "Median signers per L1-signed Warp message delivered in the period.",
		Unit:        "signers", Aggregation: Median,
	},
	"icm_signers_max_l1": {
		Description: "Most signers on one L1-signed Warp message delivered in the period.",
		Unit:        "signers", Aggregation: Max,
	},
	"icm_signers_min_primary": {
		Description: "Fewest signers on one Primary-Network-signed Warp message delivered in the period.",
		Unit:        "signers", Aggregation: Min,
		Note: signerNote,
	},
	"icm_signers_median_primary": {
		Description: "Median signers per Primary-Network-signed Warp message delivered in the period.",
		Unit:        "signers", Aggregation: Median,
	},
	"icm_signers_max_primary": {
		Description: "Most signers on one Primary-Network-signed Warp message delivered in the period.",
		Unit:        "signers", Aggregation: Max,
	},

	// Stablecoins.
	"usdc_volume": {
		Description: "Native USDC (0xb97ef9ef8734c71904d8002f8b6bc66dd9c48a6e) Transfer amounts, in whole USDC rounded down. C-Chain only.",
		Unit:        "USDC", Aggregation: Sum,
	},
}

const signerNote = "A successful transaction does not prove the Warp signature verified: a receiver that ignores a failed verification lets the transaction succeed. Minimums of a few signers are likely such messages. Messages sent from this chain are signed off-chain and are not covered."

// Names returns the metric names in sorted order.
func Names() []string {
	names := make([]string, 0, len(Metrics))
	for n := range Metrics {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
