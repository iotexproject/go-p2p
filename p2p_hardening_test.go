package p2p

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	lru "github.com/hashicorp/golang-lru"
	"github.com/ipfs/go-cid"
	"github.com/libp2p/go-libp2p/core"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	corerouting "github.com/libp2p/go-libp2p/core/routing"
	"github.com/libp2p/go-libp2p/p2p/discovery/routing"
	"github.com/multiformats/go-multiaddr"
	"github.com/stretchr/testify/require"
)

type hardeningHost struct {
	core.Host
	handler   network.StreamHandler
	connected []peer.ID
}

func (h *hardeningHost) SetStreamHandler(_ protocol.ID, handler network.StreamHandler) {
	h.handler = handler
}
func (h *hardeningHost) ID() peer.ID              { return "self" }
func (h *hardeningHost) Network() network.Network { return hardeningNetwork{} }
func (h *hardeningHost) Connect(_ context.Context, p peer.AddrInfo) error {
	h.connected = append(h.connected, p.ID)
	return nil
}

type hardeningNetwork struct{ network.Network }

func (hardeningNetwork) ClosePeer(peer.ID) error { return nil }

type hardeningConn struct {
	network.Conn
	remote peer.ID
}

func (c hardeningConn) RemotePeer() peer.ID { return c.remote }

type hardeningStream struct {
	network.Stream
	reader                io.Reader
	id                    string
	remote                peer.ID
	reset, closed         bool
	deadline              time.Time
	deadlineErr, closeErr error
}

func (s *hardeningStream) ID() string                        { return s.id }
func (s *hardeningStream) Conn() network.Conn                { return hardeningConn{remote: s.remote} }
func (s *hardeningStream) Read(p []byte) (int, error)        { return s.reader.Read(p) }
func (s *hardeningStream) Reset() error                      { s.reset = true; return nil }
func (s *hardeningStream) Close() error                      { s.closed = true; return s.closeErr }
func (s *hardeningStream) SetReadDeadline(d time.Time) error { s.deadline = d; return s.deadlineErr }

func newHardeningHost(t *testing.T) (*Host, *hardeningHost) {
	t.Helper()
	raw := &hardeningHost{}
	cache, err := lru.New(10)
	require.NoError(t, err)
	bl, err := NewLRUBlacklist(10)
	require.NoError(t, err)
	pm := newPeerManager(raw, nil, "test", withBlacklistTolerance(3))
	bl.extra = pm.Blocked
	h := &Host{host: raw, cfg: DefaultConfig, topics: make(map[string]bool),
		unicastLimiter: cache, blacklist: bl,
		peerManager: pm}
	h.cfg.Unicast = h.cfg.Unicast.withDefaults(h.cfg.MaxMessageSize)
	h.unicastHandlers = newUnicastHandlerPool(h.cfg.Unicast)
	t.Cleanup(h.unicastHandlers.close)
	return h, raw
}

// waitUnicastHandlersIdle waits until every accepted unicast message has been
// handled, so tests can inspect callback effects after raw.handler returns.
func waitUnicastHandlersIdle(t *testing.T, h *Host) {
	t.Helper()
	require.Eventually(t, func() bool {
		h.unicastHandlers.mu.Lock()
		defer h.unicastHandlers.mu.Unlock()
		return h.unicastHandlers.pending == 0 && h.unicastHandlers.bytes == 0 && len(h.unicastHandlers.peers) == 0
	}, 2*time.Second, time.Millisecond)
}

func (hardeningConn) RemoteMultiaddr() multiaddr.Multiaddr { return nil }

func TestUnicastBoundsAndCleanup(t *testing.T) {
	for _, tc := range []struct {
		name                                        string
		size                                        int
		readErr, deadlineErr, closeErr, callbackErr error
		wantCallback, wantReset                     bool
	}{
		{name: "at limit", size: 32, wantCallback: true},
		{name: "oversized", size: 100, wantReset: true},
		{name: "callback error", size: 1, callbackErr: errors.New("callback"), wantCallback: true},
		{name: "read error", readErr: io.ErrUnexpectedEOF, wantReset: true},
		{name: "deadline error", deadlineErr: errors.New("deadline"), wantReset: true},
		{name: "close error", size: 1, closeErr: errors.New("close"), wantCallback: true, wantReset: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, raw := newHardeningHost(t)
			h.cfg.MaxMessageSize = 32
			var called atomic.Bool
			var gotLen atomic.Int64
			require.NoError(t, h.AddUnicastPubSub("test", func(_ context.Context, _ peer.AddrInfo, data []byte) error {
				gotLen.Store(int64(len(data)))
				called.Store(true)
				return tc.callbackErr
			}))
			reader := bytes.NewReader(make([]byte, tc.size))
			s := &hardeningStream{reader: reader, remote: "remote", deadlineErr: tc.deadlineErr, closeErr: tc.closeErr}
			if tc.readErr != nil {
				s.reader = hardeningErrorReader{tc.readErr}
			}
			start := time.Now()
			raw.handler(s)
			requireUnicastSlotsEmpty(t, h)
			waitUnicastHandlersIdle(t, h)
			require.Equal(t, tc.wantCallback, called.Load())
			if tc.wantCallback {
				require.EqualValues(t, tc.size, gotLen.Load())
			}
			require.Equal(t, tc.wantReset, s.reset)
			require.True(t, s.reset || s.closed)
			require.WithinDuration(t, start.Add(h.cfg.Unicast.ReadTimeout), s.deadline, time.Second)
			if tc.size > h.cfg.MaxMessageSize {
				require.Equal(t, tc.size-h.cfg.MaxMessageSize-1, reader.Len())
			}
		})
	}
}

type hardeningErrorReader struct{ err error }

func (r hardeningErrorReader) Read([]byte) (int, error) { return 0, r.err }

func TestUnicastRateLimitPerPeer(t *testing.T) {
	h, raw := newHardeningHost(t)
	h.cfg.EnableRateLimit = true
	h.cfg.RateLimit.GlobalUnicastAvg = 0
	h.cfg.RateLimit.GlobalUnicastBurst = 1
	var calls atomic.Int32
	require.NoError(t, h.AddUnicastPubSub("test", func(context.Context, peer.AddrInfo, []byte) error {
		calls.Add(1)
		return nil
	}))
	var wg sync.WaitGroup
	streams := make([]*hardeningStream, 20)
	for i := range streams {
		streams[i] = &hardeningStream{id: fmt.Sprint(i), remote: "remote", reader: bytes.NewReader(nil)}
		wg.Add(1)
		go func(s *hardeningStream) { defer wg.Done(); raw.handler(s) }(streams[i])
	}
	wg.Wait()
	waitUnicastHandlersIdle(t, h)
	require.EqualValues(t, 1, calls.Load())
	for _, s := range streams {
		require.True(t, s.closed || s.reset)
	}
	s := &hardeningStream{id: "another", remote: "other", reader: bytes.NewReader(nil)}
	raw.handler(s)
	waitUnicastHandlersIdle(t, h)
	require.EqualValues(t, 2, calls.Load())
}

func TestBlockPeerEnforcement(t *testing.T) {
	h, raw := newHardeningHost(t)
	g := &peerConnectionGater{pm: h.peerManager}
	p := peer.ID("blocked")
	require.True(t, g.InterceptPeerDial(p))
	h.BlockPeer(p)
	require.True(t, h.blacklist.Contains(p))
	require.True(t, h.peerManager.Blocked(p))
	require.False(t, g.InterceptPeerDial(p))
	require.False(t, g.InterceptAddrDial(p, nil))
	for _, direction := range []network.Direction{network.DirInbound, network.DirOutbound} {
		require.False(t, g.InterceptSecured(direction, p, nil))
		require.True(t, g.InterceptSecured(direction, "other", nil))
	}
	var called atomic.Bool
	require.NoError(t, h.AddUnicastPubSub("test", func(context.Context, peer.AddrInfo, []byte) error {
		called.Store(true)
		return nil
	}))
	s := &hardeningStream{remote: p}
	raw.handler(s)
	require.True(t, s.reset)
	waitUnicastHandlersIdle(t, h)
	require.False(t, called.Load())
	h.peerManager.ClearBlockList()
	require.True(t, g.InterceptPeerDial(p))
	require.True(t, g.InterceptSecured(network.DirInbound, p, nil))
	h.blacklist = nil
	require.NotPanics(t, func() { h.BlockPeer(p) })
}

type hardeningRouting struct {
	corerouting.ContentRouting
	peers []peer.AddrInfo
}

func (r hardeningRouting) FindProvidersAsync(context.Context, cid.Cid, int) <-chan peer.AddrInfo {
	ch := make(chan peer.AddrInfo, len(r.peers))
	for _, p := range r.peers {
		ch <- p
	}
	close(ch)
	return ch
}

func TestFindPeersSkipsBlocked(t *testing.T) {
	h, raw := newHardeningHost(t)
	h.BlockPeer("blocked")
	h.peerManager.routing = routing.NewRoutingDiscovery(hardeningRouting{peers: []peer.AddrInfo{
		{ID: "self"}, {ID: "blocked"}, {ID: "allowed"},
	}})
	reached, err := h.peerManager.findPeers(context.Background(), 3)
	require.NoError(t, err)
	require.True(t, reached)
	require.Equal(t, []peer.ID{"allowed"}, raw.connected)
}

func TestNewHostConnectionGater(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	newHost := func(key string) *Host {
		h, err := NewHost(ctx, Port(0), MasterKey(key), SecureIO())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, h.Close()) })
		return h
	}
	a, b := newHost("gater-a"), newHost("gater-b")
	var received atomic.Bool
	require.NoError(t, a.AddUnicastPubSub("gater-test", func(context.Context, peer.AddrInfo, []byte) error {
		received.Store(true)
		return nil
	}))
	require.NoError(t, a.Connect(ctx, b.Info()))
	a.BlockPeer(b.host.ID())
	require.Error(t, a.Connect(ctx, b.Info()))
	// Close the remote side too so its next attempt must establish a new inbound connection.
	require.NoError(t, b.host.Network().ClosePeer(a.host.ID()))
	_ = b.Connect(ctx, a.Info())
	require.Empty(t, a.host.Network().ConnsToPeer(b.host.ID()))
	_ = b.Unicast(ctx, a.Info(), "gater-test", []byte("blocked"))
	require.False(t, received.Load())
}

type hardeningDeadlineStream struct {
	hardeningStream
	readerConn net.Conn
}

func (s *hardeningDeadlineStream) SetReadDeadline(d time.Time) error {
	return s.readerConn.SetReadDeadline(d)
}

func TestUnicastReadTimeout(t *testing.T) {
	h, raw := newHardeningHost(t)
	h.cfg.Unicast.ReadTimeout = 20 * time.Millisecond
	var called atomic.Bool
	require.NoError(t, h.AddUnicastPubSub("test", func(context.Context, peer.AddrInfo, []byte) error {
		called.Store(true)
		return nil
	}))
	reader, writer := net.Pipe()
	defer reader.Close()
	defer writer.Close()
	s := &hardeningDeadlineStream{
		hardeningStream: hardeningStream{reader: reader, remote: "remote"},
		readerConn:      reader,
	}
	done := make(chan struct{})
	go func() { raw.handler(s); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		// Release the reader and join the handler before inspecting shared state.
		_ = writer.Close()
		<-done
		t.Fatal("unicast read did not time out")
	}
	require.True(t, s.reset)
	waitUnicastHandlersIdle(t, h)
	require.False(t, called.Load())
	requireUnicastSlotsEmpty(t, h)
	require.EqualValues(t, 1, h.UnicastStats().ReadTimeouts)
}

func TestUnicastOutboundWriteDeadline(t *testing.T) {
	for _, tc := range []struct {
		name       string
		ctxTimeout time.Duration
	}{
		{name: "context deadline", ctxTimeout: 200 * time.Millisecond},
		{name: "default timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			newHost := func(key string) *Host {
				h, err := NewHost(setupCtx, Port(0), MasterKey(key), SecureIO(),
					WithUnicastConfig(UnicastConfig{WriteTimeout: 200 * time.Millisecond}))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, h.Close()) })
				return h
			}
			a, b := newHost("write-deadline-a"), newHost("write-deadline-b")
			// The remote side accepts the stream but never reads from it.
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseStreams := func() { releaseOnce.Do(func() { close(release) }) }
			t.Cleanup(releaseStreams)
			accepted := make(chan struct{}, 1)
			b.host.SetStreamHandler("write-deadline", func(s network.Stream) {
				select {
				case accepted <- struct{}{}:
				default:
				}
				<-release
				_ = s.Reset()
			})
			require.NoError(t, a.Connect(setupCtx, b.Info()))

			ctx := context.Background()
			if tc.ctxTimeout > 0 {
				var cancelSend context.CancelFunc
				ctx, cancelSend = context.WithTimeout(ctx, tc.ctxTimeout)
				defer cancelSend()
			}
			payload := make([]byte, 4<<20)
			result := make(chan error, 1)
			start := time.Now()
			go func() { result <- a.Unicast(ctx, b.Info(), "write-deadline", payload) }()
			select {
			case err := <-result:
				require.Error(t, err)
				require.Less(t, time.Since(start), 3*time.Second)
			case <-time.After(5 * time.Second):
				// Unblock the writer and join it before failing.
				releaseStreams()
				<-result
				t.Fatal("unicast write did not time out")
			}
			select {
			case <-accepted:
			default:
				t.Fatal("remote peer did not accept the stream")
			}
		})
	}
}

func TestBlockPeerTTLExpiryDoesNotRenewOnCheck(t *testing.T) {
	h, raw := newHardeningHost(t)
	h.peerManager = newPeerManager(raw, nil, "test", withBlacklistTolerance(3), withBlacklistTimeout(60*time.Millisecond))
	h.blacklist.extra = h.peerManager.Blocked
	p := peer.ID("expiring")
	h.BlockPeer(p)
	require.True(t, h.peerManager.Blocked(p))
	require.True(t, h.blacklist.Contains(p))
	// Repeated Blocked/Contains checks must NOT extend the TTL.
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		if !h.peerManager.Blocked(p) {
			break
		}
		_ = h.blacklist.Contains(p)
		time.Sleep(10 * time.Millisecond)
	}
	require.False(t, h.peerManager.Blocked(p))
	require.False(t, h.blacklist.Contains(p))
}

func TestTryBlockPeerSyncsPubSubBlacklistAndClearBlocklist(t *testing.T) {
	h, _ := newHardeningHost(t)
	p := peer.ID("flaky")
	h.peerManager.TryBlockPeer(p)
	h.peerManager.TryBlockPeer(p)
	require.False(t, h.blacklist.Contains(p))
	h.peerManager.TryBlockPeer(p)
	require.True(t, h.peerManager.Blocked(p))
	require.True(t, h.blacklist.Contains(p))
	h.ClearBlocklist()
	require.False(t, h.peerManager.Blocked(p))
	require.False(t, h.blacklist.Contains(p))
}

func TestUnicastConcurrentStreamCap(t *testing.T) {
	h, raw := newHardeningHost(t)
	h.cfg.Unicast.MaxConcurrentReads = 8
	h.cfg.Unicast.MaxConcurrentReadsPerPeer = 2
	var callbacks atomic.Int32
	require.NoError(t, h.AddUnicastPubSub("test", func(context.Context, peer.AddrInfo, []byte) error {
		callbacks.Add(1)
		return nil
	}))
	// Streams whose sender has not finished writing keep their read slots.
	var wg sync.WaitGroup
	writers := make([]*io.PipeWriter, 0, h.cfg.Unicast.MaxConcurrentReads)
	t.Cleanup(func() {
		for _, w := range writers {
			_ = w.Close()
		}
		wg.Wait()
		requireUnicastSlotsEmpty(t, h)
	})
	activeReads := func() int {
		h.unicastReads.mu.Lock()
		defer h.unicastReads.mu.Unlock()
		return h.unicastReads.active
	}
	for i := 0; i < h.cfg.Unicast.MaxConcurrentReads; i++ {
		p := peer.ID(fmt.Sprintf("peer-%d", i/h.cfg.Unicast.MaxConcurrentReadsPerPeer))
		r, w := io.Pipe()
		writers = append(writers, w)
		wg.Add(1)
		go func() {
			defer wg.Done()
			raw.handler(&hardeningStream{reader: r, remote: p})
		}()
		if i == h.cfg.Unicast.MaxConcurrentReadsPerPeer-1 {
			require.Eventually(t, func() bool { return activeReads() == i+1 }, time.Second, time.Millisecond)
			s := &hardeningStream{reader: bytes.NewReader(nil), remote: "peer-0"}
			raw.handler(s)
			require.True(t, s.reset)
		}
	}
	require.Eventually(t, func() bool { return activeReads() == h.cfg.Unicast.MaxConcurrentReads }, time.Second, time.Millisecond)
	s := &hardeningStream{reader: bytes.NewReader(nil), remote: "other"}
	raw.handler(s)
	require.True(t, s.reset)
	stats := h.UnicastStats()
	require.EqualValues(t, 2, stats.ReadRejected)
	require.EqualValues(t, 1, stats.ReadRejectedPeer)
	require.EqualValues(t, 1, stats.ReadRejectedGlobal)
	require.Zero(t, callbacks.Load())
}

func requireUnicastSlotsEmpty(t *testing.T, h *Host) {
	t.Helper()
	r := &h.unicastReads
	r.mu.Lock()
	defer r.mu.Unlock()
	require.Zero(t, r.active)
	require.Zero(t, r.noIP)
	require.Empty(t, r.byPeer)
	require.Empty(t, r.byIP)
	require.Empty(t, r.bySubnet)
	s := h.UnicastStats()
	require.Zero(t, s.ReadsActive)
	require.Zero(t, s.IPBuckets)
	require.Zero(t, s.SubnetBuckets)
}

func TestUnicastBlockedPeerKeepsExpiry(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a, err := NewHost(ctx, Port(0), MasterKey("expiry-a"), SecureIO())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, a.Close()) })
	b, err := NewHost(ctx, Port(0), MasterKey("expiry-b"), SecureIO())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	received := make(chan struct{}, 1)
	require.NoError(t, b.AddUnicastPubSub("expiry", func(context.Context, peer.AddrInfo, []byte) error {
		received <- struct{}{}
		return nil
	}))
	a.peerManager.blacklistTimeout = 500 * time.Millisecond
	a.BlockPeer(b.host.ID())
	entry := a.peerManager.blacklist[b.host.ID()]
	for i := 0; i < 3; i++ {
		require.Error(t, a.Unicast(ctx, b.Info(), "expiry", nil))
		a.peerManager.blacklistMutex.RLock()
		current := a.peerManager.blacklist[b.host.ID()]
		a.peerManager.blacklistMutex.RUnlock()
		require.Equal(t, entry, current)
	}
	require.Eventually(t, func() bool { return !a.peerManager.Blocked(b.host.ID()) }, 2*time.Second, 10*time.Millisecond)
	require.NoError(t, a.Unicast(ctx, b.Info(), "expiry", nil))
	select {
	case <-received:
	case <-ctx.Done():
		t.Fatal("unicast callback did not complete")
	}
}

func TestPeerLimitCountsActiveBlocks(t *testing.T) {
	pm := newPeerManager(nil, nil, "test", withMaxPeers(10), withBlacklistTolerance(3))
	now := time.Now()
	pm.blacklist = map[peer.ID]blockEntry{
		"expired":         {count: 3, expiresAt: now.Add(-time.Second)},
		"below":           {count: 2, expiresAt: now.Add(time.Hour)},
		"below permanent": {count: 1},
		"active":          {count: 3, expiresAt: now.Add(time.Hour)},
		"permanent":       {count: 3},
	}
	require.Equal(t, 14, pm.peerLimit())
}

func TestBlacklistCapacityAdmission(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		tolerance                int
		explicit, below, expired bool
	}{
		{name: "preserve active", tolerance: 3},
		{name: "prefer below threshold", tolerance: 3, below: true},
		{name: "explicit prefers below threshold", tolerance: 3, explicit: true, below: true},
		{name: "explicit replaces active", tolerance: 3, explicit: true},
		{name: "immediate replaces active", tolerance: 1},
		{name: "zero tolerance replaces active", tolerance: 0},
		{name: "prune expired", tolerance: 3, expired: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pm := newPeerManager(nil, nil, "test", withBlacklistTolerance(tc.tolerance), withBlacklistTimeout(time.Hour))
			now := time.Now()
			for i := 0; i < pm.maxBlacklistEntries; i++ {
				pm.blacklist[peer.ID(fmt.Sprintf("peer-%05d", i))] = blockEntry{count: tc.tolerance, expiresAt: now.Add(time.Minute)}
			}
			if tc.below {
				for _, id := range []peer.ID{"peer-00002", "peer-00003"} {
					pm.blacklist[id] = blockEntry{count: 1, expiresAt: now.Add(time.Hour)}
				}
			}
			if tc.expired {
				for _, id := range []peer.ID{"peer-00002", "peer-00003"} {
					pm.blacklist[id] = blockEntry{count: tc.tolerance, expiresAt: now.Add(-time.Second)}
				}
			}
			before := make(map[peer.ID]blockEntry, len(pm.blacklist))
			for id, entry := range pm.blacklist {
				before[id] = entry
			}
			if tc.explicit {
				pm.BlockPeer("new")
			} else {
				pm.TryBlockPeer("new")
			}
			switch {
			case tc.expired:
				require.Len(t, pm.blacklist, pm.maxBlacklistEntries-1)
				require.NotContains(t, pm.blacklist, peer.ID("peer-00002"))
				require.NotContains(t, pm.blacklist, peer.ID("peer-00003"))
			case tc.below:
				require.NotContains(t, pm.blacklist, peer.ID("peer-00002"))
				require.Contains(t, pm.blacklist, peer.ID("peer-00003"))
			case tc.explicit || tc.tolerance <= 1:
				require.NotContains(t, pm.blacklist, peer.ID("peer-00000"))
			default:
				require.Equal(t, before, pm.blacklist)
				return
			}
			require.Contains(t, pm.blacklist, peer.ID("new"))
			for id, entry := range pm.blacklist {
				if id != "new" {
					require.Equal(t, before[id], entry)
				}
			}
			require.LessOrEqual(t, len(pm.blacklist), pm.maxBlacklistEntries)
		})
	}
}
