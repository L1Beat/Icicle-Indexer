// Package xchain indexes the transaction fees burned on the X-Chain.
//
// Since Cortina (25 April 2023) the X-Chain is a chain of blocks, which Sync
// follows on our own node. Before that it was a DAG of vertices. A node keeps
// those transactions but cannot list them, so Backfill takes their IDs from
// Avalanche's Data API and reads the transactions from our node.
package xchain

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// avaxAssetID is AVAX on mainnet.
const avaxAssetID = "FvwEAhmxKfeiG8SnEvq42hc6whRyY3EFYAvebMqDNDGCgxN5Z"

type input struct {
	AssetID string `json:"assetID"`
	Input   struct {
		Amount uint64 `json:"amount"`
	} `json:"input"`
}

type output struct {
	AssetID string `json:"assetID"`
	Output  struct {
		Amount uint64 `json:"amount"`
	} `json:"output"`
}

// Tx is the part of an X-Chain transaction its fee depends on.
type Tx struct {
	ID       string `json:"id"`
	Unsigned struct {
		Inputs           []input         `json:"inputs"`
		ImportedInputs   []input         `json:"importedInputs"`
		Outputs          []output        `json:"outputs"`
		ExportedOutputs  []output        `json:"exportedOutputs"`
		SourceChain      string          `json:"sourceChain"`
		DestinationChain string          `json:"destinationChain"`
		InitialStates    json.RawMessage `json:"initialStates"`
		Operations       json.RawMessage `json:"operations"`
	} `json:"unsignedTx"`
}

// Type names the transaction as the P-Chain and the Data API do.
func (t *Tx) Type() string {
	u := &t.Unsigned
	switch {
	case u.SourceChain != "":
		return "ImportTx"
	case u.DestinationChain != "":
		return "ExportTx"
	case u.InitialStates != nil:
		return "CreateAssetTx"
	case u.Operations != nil:
		return "OperationTx"
	}
	return "BaseTx"
}

// Fee is the nAVAX the transaction burned: AVAX consumed less AVAX produced. It
// can be more than the network's fixed fee.
func (t *Tx) Fee() (uint64, error) {
	var in, out uint64
	for _, l := range [][]input{t.Unsigned.Inputs, t.Unsigned.ImportedInputs} {
		for _, i := range l {
			if i.AssetID == avaxAssetID {
				in += i.Input.Amount
			}
		}
	}
	for _, l := range [][]output{t.Unsigned.Outputs, t.Unsigned.ExportedOutputs} {
		for _, o := range l {
			if o.AssetID == avaxAssetID {
				out += o.Output.Amount
			}
		}
	}
	if in < out {
		return 0, fmt.Errorf("tx %s produces %d nAVAX from %d", t.ID, out, in)
	}
	return in - out, nil
}

// Block is an X-Chain block.
type Block struct {
	Height uint64 `json:"height"`
	Time   int64  `json:"time"`
	Txs    []*Tx  `json:"txs"`
}

// Client reads the X-Chain from a node, and its old vertices from the Data API.
type Client struct {
	rpcURL  string
	dataURL string
	http    *http.Client
	backoff time.Duration // first wait before a retry, doubled each time

	// Least time between two Data API requests. At 2.5 requests per second,
	// half its documented limit, it blocked the server's IP for 24 hours.
	dataInterval time.Duration
	lastData     time.Time
}

// NewClient takes a node's base URL, such as http://127.0.0.1:9650.
func NewClient(nodeURL string) *Client {
	return &Client{
		rpcURL:  strings.TrimRight(nodeURL, "/") + "/ext/bc/X",
		dataURL: "https://glacier-api.avax.network/v1/networks/mainnet/blockchains/x-chain/vertices",
		http:    &http.Client{Timeout: 30 * time.Second},
		backoff: time.Second,

		dataInterval: time.Second,
	}
}

// do sends a request until it gets a 200, waiting longer after each failure.
func (c *Client) do(ctx context.Context, method, url string, body []byte) ([]byte, error) {
	const attempts = 7
	wait := c.backoff
	for i := 1; ; i++ {
		b, retryAfter, err := c.once(ctx, method, url, body)
		if err == nil {
			return b, nil
		}
		if i == attempts || ctx.Err() != nil {
			return nil, err
		}
		if retryAfter > time.Minute {
			slog.Warn("X-Chain request refused, waiting", "wait", retryAfter, "error", err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(max(wait, retryAfter)):
		}
		wait *= 2
	}
}

func (c *Client) once(ctx context.Context, method, url string, body []byte) ([]byte, time.Duration, error) {
	if method == http.MethodGet { // the Data API, retries included
		select {
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		case <-time.After(time.Until(c.lastData.Add(c.dataInterval))):
		}
		c.lastData = time.Now()
	}
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		secs, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		return nil, time.Duration(secs) * time.Second, fmt.Errorf("%s: HTTP %d: %.200s", url, resp.StatusCode, b)
	}
	return b, 0, nil
}

func (c *Client) call(ctx context.Context, method string, params, result any) error {
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return err
	}
	b, err := c.do(ctx, http.MethodPost, c.rpcURL, body)
	if err != nil {
		return err
	}
	var resp struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(b, &resp); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	if resp.Error != nil {
		return fmt.Errorf("%s %v: %s", method, params, resp.Error.Message)
	}
	return json.Unmarshal(resp.Result, result)
}

// Height is the node's last accepted block.
func (c *Client) Height(ctx context.Context) (uint64, error) {
	var r struct {
		Height uint64 `json:"height,string"`
	}
	err := c.call(ctx, "avm.getHeight", struct{}{}, &r)
	return r.Height, err
}

// Block reads one block.
func (c *Client) Block(ctx context.Context, height uint64) (*Block, error) {
	var r struct {
		Block *Block `json:"block"`
	}
	params := map[string]string{"height": strconv.FormatUint(height, 10), "encoding": "json"}
	if err := c.call(ctx, "avm.getBlockByHeight", params, &r); err != nil {
		return nil, err
	}
	if r.Block == nil || r.Block.Height != height {
		return nil, fmt.Errorf("avm.getBlockByHeight %d: unexpected answer", height)
	}
	return r.Block, nil
}

// Tx reads one transaction.
func (c *Client) Tx(ctx context.Context, id string) (*Tx, error) {
	var r struct {
		Tx *Tx `json:"tx"`
	}
	if err := c.call(ctx, "avm.getTx", map[string]string{"txID": id, "encoding": "json"}, &r); err != nil {
		return nil, err
	}
	if r.Tx == nil || r.Tx.ID != id {
		return nil, fmt.Errorf("avm.getTx %s: unexpected answer", id)
	}
	return r.Tx, nil
}

type vertex struct {
	Time    int64    `json:"vertexTimestamp"`
	TxCount int      `json:"txCount"`
	Txs     []string `json:"transactions"`
}

type vertexPage struct {
	Vertices []vertex `json:"vertices"`
	Next     string   `json:"nextPageToken"`
}

// vertices lists a page of vertices, newest first. An empty token starts over.
func (c *Client) vertices(ctx context.Context, token string) (*vertexPage, error) {
	url := c.dataURL + "?pageSize=100"
	if token != "" {
		url += "&pageToken=" + token
	}
	b, err := c.do(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	var p vertexPage
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("vertices: %w", err)
	}
	for _, v := range p.Vertices {
		if v.TxCount != len(v.Txs) || v.Time == 0 {
			return nil, fmt.Errorf("vertices: incomplete vertex in page %q", token)
		}
	}
	return &p, nil
}
