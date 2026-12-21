package p2p

import (
	"context"
	"crypto/rand"
	"fmt"
	mrand "math/rand"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/metrics"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"
)

// bwTracer records what the GossipSub router of one node does. The router
// calls it synchronously from its event loop.
type bwTracer struct {
	duplicates  atomic.Int64 // full copies received again
	ihaveIDsOut atomic.Int64 // message IDs advertised in IHAVE
	iwantIDsOut atomic.Int64 // message IDs requested with IWANT
	// messages dropped because the subscriber was not reading fast enough
	undeliverable atomic.Int64

	mu       sync.Mutex
	mesh     map[peer.ID]struct{} // current mesh of the (single) topic
	maxMesh  int                  // largest mesh seen since the last reset
	grafts   int
	prunes   int
	tracking bool
}

func newBWTracer() *bwTracer { return &bwTracer{mesh: make(map[peer.ID]struct{})} }

func (t *bwTracer) DuplicateMessage(*pubsub.Message) { t.duplicates.Add(1) }
func (t *bwTracer) SendRPC(rpc *pubsub.RPC, _ peer.ID) {
	for _, ih := range rpc.GetControl().GetIhave() {
		t.ihaveIDsOut.Add(int64(len(ih.GetMessageIDs())))
	}
	for _, iw := range rpc.GetControl().GetIwant() {
		t.iwantIDsOut.Add(int64(len(iw.GetMessageIDs())))
	}
}
func (t *bwTracer) Graft(p peer.ID, _ string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.mesh[p] = struct{}{}
	t.grafts++
	if t.tracking && len(t.mesh) > t.maxMesh {
		t.maxMesh = len(t.mesh)
	}
}
func (t *bwTracer) Prune(p peer.ID, _ string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.mesh, p)
	t.prunes++
}

// meshStats returns the current mesh size and the largest seen since
// startTracking.
func (t *bwTracer) meshStats() (cur, max int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.mesh), t.maxMesh
}

func (t *bwTracer) startTracking() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.tracking, t.maxMesh = true, len(t.mesh)
}

func (*bwTracer) OnNewOutboundStream(peer.ID, protocol.ID) {}
func (*bwTracer) OnClosedOutboundStream(peer.ID)           {}
func (*bwTracer) Join(string)                              {}
func (*bwTracer) Leave(string)                             {}
func (*bwTracer) ValidateMessage(*pubsub.Message)          {}
func (*bwTracer) DeliverMessage(*pubsub.Message)           {}
func (*bwTracer) RejectMessage(*pubsub.Message, string)    {}
func (*bwTracer) ThrottlePeer(peer.ID)                     {}
func (*bwTracer) RecvRPC(*pubsub.RPC)                      {}
func (*bwTracer) DropRPC(*pubsub.RPC, peer.ID)             {}
func (t *bwTracer) UndeliverableMessage(*pubsub.Message)   { t.undeliverable.Add(1) }

type bwNode struct {
	host     host.Host
	bwc      *metrics.BandwidthCounter
	trace    *bwTracer
	topic    *pubsub.Topic
	sub      *pubsub.Subscription
	received atomic.Int64 // messages delivered to the subscriber, own ones included
}

// meshsubBytes sums the GossipSub stream bytes of a node, all versions.
func (n *bwNode) meshsubBytes() (in, out int64) {
	for proto, s := range n.bwc.GetBandwidthByProtocol() {
		if strings.HasPrefix(string(proto), "/meshsub/") {
			in += s.TotalIn
			out += s.TotalOut
		}
	}
	return
}

// startGossipNodes starts n loopback hosts with the pubsub options NewHost
// derives from params (WithMaxMessageSize plus gossipSubOptions), all
// subscribed to one topic, each dialing `dials` random others.
func startGossipNodes(t *testing.T, ctx context.Context, params GossipSubParams, n, dials int) []*bwNode {
	r := require.New(t)
	cfg := DefaultConfig
	cfg.Gossip = true
	cfg.GossipSub = params
	gsOpts, err := gossipSubOptions(&cfg)
	r.NoError(err)

	nodes := make([]*bwNode, n)
	for i := range nodes {
		bwc := metrics.NewBandwidthCounter()
		h, err := libp2p.New(
			libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"),
			libp2p.BandwidthReporter(bwc),
			libp2p.DisableRelay(),
		)
		r.NoError(err)
		tr := newBWTracer()
		ps, err := pubsub.NewGossipSub(ctx, h, append([]pubsub.Option{
			pubsub.WithMaxMessageSize(cfg.MaxMessageSize),
			pubsub.WithRawTracer(tr),
		}, gsOpts...)...)
		r.NoError(err)
		top, err := ps.Join("bw")
		r.NoError(err)
		// a round publishes ~n*votesPerRound messages at once, more than the
		// default 32-message subscription buffer
		sub, err := top.Subscribe(pubsub.WithBufferSize(4096))
		r.NoError(err)
		nd := &bwNode{host: h, bwc: bwc, trace: tr, topic: top, sub: sub}
		nodes[i] = nd
		go func() {
			for {
				if _, err := sub.Next(ctx); err != nil {
					return
				}
				nd.received.Add(1)
			}
		}()
	}
	t.Cleanup(func() {
		for _, nd := range nodes {
			nd.sub.Cancel()
			_ = nd.host.Close()
		}
	})
	rng := mrand.New(mrand.NewSource(1))
	for i, nd := range nodes {
		for _, j := range rng.Perm(n)[:dials+1] {
			if j == i || len(nd.host.Network().ConnsToPeer(nodes[j].host.ID())) > 0 {
				continue
			}
			r.NoError(nd.host.Connect(ctx, peer.AddrInfo{ID: nodes[j].host.ID(), Addrs: nodes[j].host.Addrs()}))
		}
	}
	return nodes
}

// meshSizes returns the mean current mesh size and the largest mesh any node
// had since startTracking.
func meshSizes(nodes []*bwNode) (mean float64, max int) {
	for _, nd := range nodes {
		cur, m := nd.trace.meshStats()
		mean += float64(cur) / float64(len(nodes))
		if m > max {
			max = m
		}
	}
	return
}

// The overrides reach the router: with every node connected to 11 others,
// the default mesh (D=6, Dhi=12) settles well above the tuned one (D=4,
// Dhi=5), which the heartbeat keeps at or below Dhi.
func TestGossipSubOverrideShapesMesh(t *testing.T) {
	const n = 12
	run := func(params GossipSubParams) float64 {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		nodes := startGossipNodes(t, ctx, params, n, n-1)
		// two heartbeats at most 300ms apart settle the mesh
		time.Sleep(3 * time.Second)
		mean, _ := meshSizes(nodes)
		return mean
	}
	def := run(GossipSubParams{HeartbeatInterval: durp(300 * time.Millisecond)})
	tuned := run(GossipSubParams{D: intp(4), Dlo: intp(3), Dhi: intp(5), Dout: intp(1), HeartbeatInterval: durp(300 * time.Millisecond)})
	t.Logf("mean mesh size: default %.2f, tuned %.2f", def, tuned)
	require.GreaterOrEqual(t, def, 6.0)
	require.LessOrEqual(t, tuned, 5.0)
}

type bwResult struct {
	inPerNode, outPerNode      float64 // bytes/s, mean over nodes
	maxOutPerNode              float64 // bytes/s, busiest node
	payloadPerNode             float64 // bytes/s each node must receive at least once
	dupPerMsg                  float64 // duplicate full copies per message per node
	ihavePerNode, iwantPerNode float64 // message IDs/s
	meanMesh                   float64 // mean mesh size at the end of the window
	maxMesh                    int     // largest mesh any node had during the window
}

// runGossipSubBandwidth measures GossipSub stream bytes over `window`. With
// load, a rotating publisher sends one blockSize message and every node
// sends votesPerRound voteSize messages per round. It fails unless every
// publish succeeds and every node receives every message.
func runGossipSubBandwidth(t *testing.T, params GossipSubParams, n, dials int, window, round time.Duration, load bool, blockSize, voteSize, votesPerRound int) bwResult {
	r := require.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	nodes := startGossipNodes(t, ctx, params, n, dials)
	// let the mesh form and settle
	time.Sleep(5 * time.Second)

	type snap struct{ in, out, dup, ihave, iwant, recv int64 }
	take := func() []snap {
		s := make([]snap, n)
		for i, nd := range nodes {
			s[i].in, s[i].out = nd.meshsubBytes()
			s[i].dup = nd.trace.duplicates.Load()
			s[i].ihave = nd.trace.ihaveIDsOut.Load()
			s[i].iwant = nd.trace.iwantIDsOut.Load()
			s[i].recv = nd.received.Load()
		}
		return s
	}
	for _, nd := range nodes {
		nd.trace.startTracking()
	}
	before := take()
	start := time.Now()
	var payload, msgs int64
	var pubErrs atomic.Int64
	if load {
		ticker := time.NewTicker(round)
		rounds := 0
		for time.Since(start) < window {
			blk := make([]byte, blockSize)
			_, _ = rand.Read(blk)
			if err := nodes[rounds%n].topic.Publish(ctx, blk); err != nil {
				pubErrs.Add(1)
			}
			payload += int64(blockSize)
			msgs++
			var wg sync.WaitGroup
			for _, nd := range nodes {
				for v := 0; v < votesPerRound; v++ {
					vote := make([]byte, voteSize)
					_, _ = rand.Read(vote)
					wg.Add(1)
					go func() {
						defer wg.Done()
						if err := nd.topic.Publish(ctx, vote); err != nil {
							pubErrs.Add(1)
						}
					}()
					payload += int64(voteSize)
					msgs++
				}
			}
			wg.Wait()
			rounds++
			<-ticker.C
		}
		ticker.Stop()
		// let the last round propagate before the final snapshot
		time.Sleep(round)
	} else {
		time.Sleep(window)
	}
	elapsed := time.Since(start).Seconds()
	after := take()
	r.Zero(pubErrs.Load(), "publish errors")
	for i, nd := range nodes {
		r.Zero(nd.trace.undeliverable.Load(), "node %d undeliverable", i)
	}
	// every node, publisher included, received every message exactly once
	for i := range nodes {
		r.Equal(msgs, after[i].recv-before[i].recv, "node %d deliveries", i)
	}

	var res bwResult
	for i := range nodes {
		in := float64(after[i].in-before[i].in) / elapsed
		out := float64(after[i].out-before[i].out) / elapsed
		res.inPerNode += in / float64(n)
		res.outPerNode += out / float64(n)
		if out > res.maxOutPerNode {
			res.maxOutPerNode = out
		}
		if msgs > 0 {
			res.dupPerMsg += float64(after[i].dup-before[i].dup) / float64(msgs) / float64(n)
		}
		res.ihavePerNode += float64(after[i].ihave-before[i].ihave) / elapsed / float64(n)
		res.iwantPerNode += float64(after[i].iwant-before[i].iwant) / elapsed / float64(n)
	}
	res.payloadPerNode = float64(payload) / elapsed
	res.meanMesh, res.maxMesh = meshSizes(nodes)
	return res
}

// TestGossipSubBandwidth compares the per-node GossipSub bandwidth of the
// default mesh with a tuned one. It takes a few minutes, so it only runs when
// GOSSIPSUB_BANDWIDTH=1.
func TestGossipSubBandwidth(t *testing.T) {
	if os.Getenv("GOSSIPSUB_BANDWIDTH") != "1" {
		t.Skip("set GOSSIPSUB_BANDWIDTH=1 to run")
	}
	const (
		nodes = 24
		dials = 8 // ~16 connections per node, like the 9-20 peers of the WAN test
		// one 30.7 KiB block per 2.5s round, as in the stress test, plus three
		// 300 B consensus messages per node and round
		blockSize     = 31437
		voteSize      = 300
		votesPerRound = 3
		round         = 2500 * time.Millisecond
		window        = 25 * time.Second
	)
	configs := []struct {
		name   string
		params GossipSubParams
	}{
		{"default (D=6 Dlo=5 Dhi=12 Dlazy=6)", GossipSubParams{}},
		{"tuned (D=6 Dlo=4 Dhi=8)", GossipSubParams{D: intp(6), Dlo: intp(4), Dhi: intp(8)}},
	}
	fmt.Printf("%d nodes, %d dials each, window %s, round %s, block %d B, %d x %d B votes/node/round\n",
		nodes, dials, window, round, blockSize, votesPerRound, voteSize)
	fmt.Println("| params | load | in KiB/s/node | out KiB/s/node | max out KiB/s | payload KiB/s | in/payload | dup copies/msg/node | IHAVE ids/s/node | IWANT ids/s/node | mean mesh | max mesh |")
	fmt.Println("|---|---|---|---|---|---|---|---|---|---|---|---|")
	for _, c := range configs {
		for _, load := range []bool{false, true} {
			res := runGossipSubBandwidth(t, c.params, nodes, dials, window, round, load, blockSize, voteSize, votesPerRound)
			name, ratio := "idle", "-"
			if load {
				name = "loaded"
				ratio = fmt.Sprintf("%.2f", res.inPerNode/res.payloadPerNode)
			}
			fmt.Printf("| %s | %s | %.2f | %.2f | %.2f | %.2f | %s | %.2f | %.1f | %.1f | %.2f | %d |\n",
				c.name, name, res.inPerNode/1024, res.outPerNode/1024, res.maxOutPerNode/1024,
				res.payloadPerNode/1024, ratio, res.dupPerMsg, res.ihavePerNode, res.iwantPerNode, res.meanMesh, res.maxMesh)
		}
	}
}
