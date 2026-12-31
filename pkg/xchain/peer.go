package xchain

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"time"

	"github.com/ava-labs/avalanchego/ids"
	"github.com/ava-labs/avalanchego/message"
	"github.com/ava-labs/avalanchego/network/peer"
	"github.com/ava-labs/avalanchego/proto/pb/p2p"
	"github.com/ava-labs/avalanchego/snow/networking/router"
	"github.com/ava-labs/avalanchego/utils/compression"
	"github.com/ava-labs/avalanchego/utils/constants"
	"github.com/prometheus/client_golang/prometheus"
)

const answerTimeout = 10 * time.Second

// mainnetXChainID is the X-Chain's blockchain ID on mainnet.
var mainnetXChainID = ids.FromStringOrPanic("2oYMBNV4eNHyqk2fjjV5nVQLDbtmNJzq5s3qs3Lo6ftnC6FByM")

// ancestry returns a vertex and as many of its ancestors as fit in one answer,
// nearest first.
type ancestry func(ctx context.Context, vertexID ids.ID) ([][]byte, error)

type answer struct {
	request    uint32
	containers [][]byte
}

// peerClient asks a node for old vertices over its staking port, the way a node
// that is bootstrapping does. It is not safe for concurrent use.
type peerClient struct {
	addr    netip.AddrPort
	creator message.Creator
	peer    *peer.Peer
	answers chan answer
	request uint32
}

func newPeerClient(address string) (*peerClient, error) {
	tcp, err := net.ResolveTCPAddr("tcp", address)
	if err != nil {
		return nil, err
	}
	creator, err := message.NewCreator(prometheus.NewRegistry(), compression.TypeZstd, answerTimeout)
	if err != nil {
		return nil, err
	}
	addr := tcp.AddrPort()
	return &peerClient{addr: netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port()), creator: creator}, nil
}

func (c *peerClient) connect(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, answerTimeout)
	defer cancel()
	answers := make(chan answer, 1)
	p, err := peer.StartTestPeer(ctx, c.addr, constants.MainnetID,
		router.InboundHandlerFunc(func(_ context.Context, m *message.InboundMessage) {
			if a, ok := m.Message.(*p2p.Ancestors); ok {
				select {
				case answers <- answer{a.RequestId, a.Containers}:
				default: // nobody waits for it any more
				}
			}
			m.OnFinishedHandling()
		}))
	if err != nil {
		return fmt.Errorf("connect to node %s: %w", c.addr, err)
	}
	c.peer, c.answers = p, answers
	return nil
}

func (c *peerClient) close() {
	if c.peer != nil {
		c.peer.StartClose()
		c.peer = nil
	}
}

// ancestors implements ancestry. It connects again after a failure.
func (c *peerClient) ancestors(ctx context.Context, vertexID ids.ID) ([][]byte, error) {
	const attempts = 6
	for i := 1; ; i++ {
		containers, err := c.once(ctx, vertexID)
		if err == nil {
			return containers, nil
		}
		c.close()
		if i == attempts || ctx.Err() != nil {
			return nil, fmt.Errorf("vertex %s: %w", vertexID, err)
		}
		slog.Warn("x-chain-backfill: node did not answer, connecting again", "vertex", vertexID, "error", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(i) * 2 * time.Second):
		}
	}
}

func (c *peerClient) once(ctx context.Context, vertexID ids.ID) ([][]byte, error) {
	if c.peer == nil {
		if err := c.connect(ctx); err != nil {
			return nil, err
		}
	}
	c.request++
	m, err := c.creator.GetAncestors(mainnetXChainID, c.request, answerTimeout, vertexID, p2p.EngineType_ENGINE_TYPE_DAG)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, answerTimeout)
	defer cancel()
	if !c.peer.Send(ctx, m) {
		return nil, fmt.Errorf("request not sent")
	}
	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("no answer: %w", ctx.Err())
		case a := <-c.answers:
			if a.request == c.request {
				return a.containers, nil
			}
		}
	}
}
