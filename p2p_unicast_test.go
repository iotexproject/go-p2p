package p2p

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/p2p/net/swarm"
	"github.com/multiformats/go-multiaddr"
	msmux "github.com/multiformats/go-multistream"
	"github.com/multiformats/go-varint"
	"github.com/stretchr/testify/require"
)

func newUnicastTestHost(t *testing.T, key string, opts ...Option) *Host {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	h, err := NewHost(ctx, append([]Option{Port(0), MasterKey(t.Name() + key)}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() {
		select {
		case <-h.close:
		default:
			require.NoError(t, h.Close())
		}
	})
	return h
}

func connectUnicastTestHosts(t *testing.T, a, b *Host) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, a.Connect(ctx, b.Info()))
}

func hasBlockEntry(h *Host, p peer.ID) bool {
	h.peerManager.blacklistMutex.RLock()
	defer h.peerManager.blacklistMutex.RUnlock()
	_, ok := h.peerManager.blacklist[p]
	return ok
}

// A send that fails because the local context was cancelled must not count
// towards blocking the target, whether or not it is a bootstrap peer.
func TestUnicastLocalCancellationDoesNotBlockPeer(t *testing.T) {
	for _, bootstrap := range []bool{false, true} {
		t.Run(fmt.Sprintf("bootstrap=%v", bootstrap), func(t *testing.T) {
			a := newUnicastTestHost(t, "a", SecureIO())
			b := newUnicastTestHost(t, "b", SecureIO())
			connectUnicastTestHosts(t, a, b)
			if bootstrap {
				a.peerManager.AddBootstrap(b.Info().ID)
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			for i := 0; i < 2*DefaultConfig.BlacklistTolerance; i++ {
				err := a.Unicast(ctx, b.Info(), "cancelled", []byte("ok"))
				require.ErrorIs(t, err, context.Canceled)
			}
			require.False(t, a.peerManager.Blocked(b.Info().ID))
			require.False(t, hasBlockEntry(a, b.Info().ID))
			require.NotEmpty(t, a.host.Network().ConnsToPeer(b.Info().ID))
		})
	}
}

// Callbacks that are still running on the receiver must not make further
// valid messages fail at the sender, and must not lead to a block.
func TestUnicastBusyReceiverCallbacksDoNotFailSender(t *testing.T) {
	a := newUnicastTestHost(t, "a", SecureIO())
	b := newUnicastTestHost(t, "b", SecureIO())
	connectUnicastTestHosts(t, a, b)
	var calls atomic.Int32
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	require.NoError(t, b.AddUnicastPubSub("busy", func(context.Context, peer.AddrInfo, []byte) error {
		calls.Add(1)
		<-release
		return nil
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Fill every running slot this peer may hold.
	workers := b.cfg.Unicast.HandlerRunningPerPeer
	for i := 0; i < workers; i++ {
		require.NoError(t, a.Unicast(ctx, b.Info(), "busy", []byte("valid")))
	}
	require.Eventually(t, func() bool { return calls.Load() == int32(workers) }, 2*time.Second, time.Millisecond)
	// The peer's callbacks are all busy; further messages are read and queued.
	for i := 0; i < 2*DefaultConfig.BlacklistTolerance; i++ {
		require.NoError(t, a.Unicast(ctx, b.Info(), "busy", make([]byte, 1<<20)))
	}
	require.False(t, a.peerManager.Blocked(b.Info().ID))
	require.Zero(t, b.UnicastStats().ReadRejected)
	once.Do(func() { close(release) })
	require.Eventually(t, func() bool {
		return calls.Load() == int32(workers+2*DefaultConfig.BlacklistTolerance)
	}, 5*time.Second, time.Millisecond)
}

// A receiver that resets streams (here because of its rate limit) makes the
// send fail, but the sender does not block it.
func TestUnicastReceiverResetDoesNotBlockReceiver(t *testing.T) {
	a := newUnicastTestHost(t, "a", SecureIO())
	b := newUnicastTestHost(t, "b", SecureIO(), WithRateLimit(RateLimitConfig{
		GlobalUnicastAvg: 0, GlobalUnicastBurst: 1, PeerAvg: 100, PeerBurst: 100,
	}))
	connectUnicastTestHosts(t, a, b)
	require.NoError(t, b.AddUnicastPubSub("reset", func(context.Context, peer.AddrInfo, []byte) error { return nil }))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, a.Unicast(ctx, b.Info(), "reset", []byte("first")))
	for i := 0; i < 2*DefaultConfig.BlacklistTolerance; i++ {
		err := a.Unicast(ctx, b.Info(), "reset", make([]byte, 1<<20))
		require.Error(t, err)
		require.False(t, a.countsTowardsBlock(err), err.Error())
	}
	require.False(t, a.peerManager.Blocked(b.Info().ID))
	require.False(t, hasBlockEntry(a, b.Info().ID))
}

// A peer that does not serve the protocol is still counted and blocked, a
// successful send clears earlier failures, and bootstrap peers are exempt.
func TestUnicastProtocolNegotiationFailureCounts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tolerance := DefaultConfig.BlacklistTolerance

	t.Run("blocks after tolerance", func(t *testing.T) {
		a := newUnicastTestHost(t, "a", SecureIO())
		b := newUnicastTestHost(t, "b", SecureIO())
		connectUnicastTestHosts(t, a, b)
		for i := 0; i < tolerance; i++ {
			err := a.Unicast(ctx, b.Info(), "unsupported", []byte("x"))
			require.Error(t, err)
			require.True(t, a.countsTowardsBlock(err), err.Error())
		}
		require.True(t, a.peerManager.Blocked(b.Info().ID))
		require.True(t, a.blacklist.Contains(b.Info().ID))
		require.Empty(t, a.host.Network().ConnsToPeer(b.Info().ID))
	})

	t.Run("success clears failures", func(t *testing.T) {
		a := newUnicastTestHost(t, "a", SecureIO())
		b := newUnicastTestHost(t, "b", SecureIO())
		connectUnicastTestHosts(t, a, b)
		require.NoError(t, b.AddUnicastPubSub("supported", func(context.Context, peer.AddrInfo, []byte) error { return nil }))
		for round := 0; round < 3; round++ {
			for i := 0; i < tolerance-1; i++ {
				require.Error(t, a.Unicast(ctx, b.Info(), "unsupported", []byte("x")))
			}
			require.True(t, hasBlockEntry(a, b.Info().ID))
			require.NoError(t, a.Unicast(ctx, b.Info(), "supported", []byte("x")))
			require.False(t, hasBlockEntry(a, b.Info().ID))
		}
		require.False(t, a.peerManager.Blocked(b.Info().ID))
	})

	t.Run("bootstrap exempt", func(t *testing.T) {
		a := newUnicastTestHost(t, "a", SecureIO())
		b := newUnicastTestHost(t, "b", SecureIO())
		connectUnicastTestHosts(t, a, b)
		a.peerManager.AddBootstrap(b.Info().ID)
		for i := 0; i < 2*tolerance; i++ {
			require.Error(t, a.Unicast(ctx, b.Info(), "unsupported", []byte("x")))
		}
		require.False(t, a.peerManager.Blocked(b.Info().ID))
		require.NotEmpty(t, a.host.Network().ConnsToPeer(b.Info().ID))
		// An explicit block still applies to a bootstrap peer.
		a.BlockPeer(b.Info().ID)
		require.True(t, a.peerManager.Blocked(b.Info().ID))
	})
}

func TestTryBlockPeerExemptsBootstrap(t *testing.T) {
	h, _ := newHardeningHost(t)
	boot, other := peer.ID("boot"), peer.ID("other")
	h.peerManager.AddBootstrap(boot)
	for i := 0; i < 10; i++ {
		h.peerManager.TryBlockPeer(boot)
		h.peerManager.TryBlockPeer(other)
	}
	require.False(t, h.peerManager.Blocked(boot))
	require.False(t, hasBlockEntry(h, boot))
	require.True(t, h.peerManager.Blocked(other))
	// ClearFailures keeps an active block.
	h.peerManager.ClearFailures(other)
	require.True(t, h.peerManager.Blocked(other))
}

// stallingReceiver registers a handler that accepts the stream but never reads
// it, and returns a channel signalled on accept.
func stallingReceiver(t *testing.T, h *Host, topic string) <-chan struct{} {
	t.Helper()
	accepted := make(chan struct{}, 1)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	h.host.SetStreamHandler(protocol.ID(topic), func(s network.Stream) {
		select {
		case accepted <- struct{}{}:
		default:
		}
		<-release
		_ = s.Reset()
	})
	return accepted
}

func streamsForProtocol(h *Host, p peer.ID, topic string) int {
	n := 0
	for _, c := range h.host.Network().ConnsToPeer(p) {
		for _, s := range c.GetStreams() {
			if string(s.Protocol()) == topic {
				n++
			}
		}
	}
	return n
}

// A caller deadline longer than WriteTimeout is capped by WriteTimeout.
func TestUnicastWriteTimeoutCapsLongDeadline(t *testing.T) {
	a := newUnicastTestHost(t, "a", SecureIO(), WithUnicastConfig(UnicastConfig{WriteTimeout: 150 * time.Millisecond}))
	b := newUnicastTestHost(t, "b", SecureIO())
	connectUnicastTestHosts(t, a, b)
	accepted := stallingReceiver(t, b, "stall")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	err := a.Unicast(ctx, b.Info(), "stall", make([]byte, 4<<20))
	elapsed := time.Since(start)
	require.Error(t, err)
	require.Less(t, elapsed, 2*time.Second)
	require.False(t, a.countsTowardsBlock(err))
	require.False(t, hasBlockEntry(a, b.Info().ID))
	select {
	case <-accepted:
	default:
		t.Fatal("remote peer did not accept the stream")
	}
	require.Eventually(t, func() bool { return streamsForProtocol(a, b.Info().ID, "stall") == 0 }, time.Second, time.Millisecond)
}

// Cancelling ctx while the write is blocked resets the stream and returns.
func TestUnicastCancelDuringWrite(t *testing.T) {
	a := newUnicastTestHost(t, "a", SecureIO(), WithUnicastConfig(UnicastConfig{WriteTimeout: 30 * time.Second}))
	b := newUnicastTestHost(t, "b", SecureIO())
	connectUnicastTestHosts(t, a, b)
	accepted := stallingReceiver(t, b, "stall")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Unicast(ctx, b.Info(), "stall", make([]byte, 4<<20)) }()
	select {
	case <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("remote peer did not accept the stream")
	}
	select {
	case err := <-done:
		t.Fatalf("send returned before cancel: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	cancelled := time.Now()
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
		require.Less(t, time.Since(cancelled), time.Second)
	case <-time.After(5 * time.Second):
		t.Fatal("send did not return after cancel")
	}
	require.False(t, hasBlockEntry(a, b.Info().ID))
	require.Eventually(t, func() bool { return streamsForProtocol(a, b.Info().ID, "stall") == 0 }, time.Second, time.Millisecond)
}

// closeHandlersWithin closes the handler pool and fails if it takes longer than limit.
func closeHandlersWithin(t *testing.T, h *Host, limit time.Duration) {
	t.Helper()
	done := make(chan struct{})
	go func() { h.unicastHandlers.close(); close(done) }()
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatal("handler pool close did not return in time")
	}
}

func newBudgetHost(t *testing.T, ucfg UnicastConfig) (*Host, *hardeningHost) {
	t.Helper()
	h, raw := newHardeningHost(t)
	h.unicastHandlers.close()
	h.cfg.MaxMessageSize = 32
	h.cfg.Unicast = ucfg.withDefaults(h.cfg.MaxMessageSize)
	require.NoError(t, h.cfg.Unicast.validate(h.cfg.MaxMessageSize))
	h.unicastHandlers = newUnicastHandlerPool(h.cfg.Unicast)
	t.Cleanup(h.unicastHandlers.close)
	return h, raw
}

// When the handler budget is full, messages are dropped and counted, and the
// stream reader is not blocked.
func TestUnicastHandlerBudgetDropsWhenFull(t *testing.T) {
	h, raw := newBudgetHost(t, UnicastConfig{HandlerWorkers: 1, HandlerQueueSize: 1, HandlerQueuePerPeer: 2})
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	var calls atomic.Int32
	require.NoError(t, h.AddUnicastPubSub("test", func(context.Context, peer.AddrInfo, []byte) error {
		calls.Add(1)
		<-release
		return nil
	}))
	send := func(from peer.ID) *hardeningStream {
		s := &hardeningStream{reader: bytes.NewReader([]byte("msg")), remote: from}
		done := make(chan struct{})
		go func() { raw.handler(s); close(done) }()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("stream handler blocked on a busy callback")
		}
		require.True(t, s.closed)
		require.False(t, s.reset)
		return s
	}
	send("p1")
	require.Eventually(t, func() bool { return calls.Load() == 1 }, time.Second, time.Millisecond)
	send("p1") // queued
	send("p2") // workers+queue full
	require.EqualValues(t, 1, h.UnicastStats().HandlerDropped)
	require.EqualValues(t, 1, h.UnicastStats().HandlerQueued)
	requireUnicastSlotsEmpty(t, h)
	once.Do(func() { close(release) })
	waitUnicastHandlersIdle(t, h)
	require.EqualValues(t, 2, calls.Load())
	require.Zero(t, h.UnicastStats().HandlerQueued)
}

// One peer cannot use the whole handler budget.
func TestUnicastHandlerBudgetPerPeer(t *testing.T) {
	h, raw := newBudgetHost(t, UnicastConfig{HandlerWorkers: 1, HandlerQueueSize: 8, HandlerQueuePerPeer: 2})
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	var mu sync.Mutex
	got := map[peer.ID]int{}
	require.NoError(t, h.AddUnicastPubSub("test", func(_ context.Context, from peer.AddrInfo, _ []byte) error {
		mu.Lock()
		got[from.ID]++
		mu.Unlock()
		<-release
		return nil
	}))
	for i := 0; i < 5; i++ {
		raw.handler(&hardeningStream{reader: bytes.NewReader([]byte("a")), remote: "heavy"})
	}
	raw.handler(&hardeningStream{reader: bytes.NewReader([]byte("b")), remote: "light"})
	require.EqualValues(t, 3, h.UnicastStats().HandlerDropped)
	once.Do(func() { close(release) })
	waitUnicastHandlersIdle(t, h)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, map[peer.ID]int{"heavy": 2, "light": 1}, got)
}

// Queued payload bytes are bounded.
func TestUnicastHandlerBudgetBytes(t *testing.T) {
	h, raw := newBudgetHost(t, UnicastConfig{HandlerWorkers: 1, HandlerQueueSize: 8, HandlerQueuePerPeer: 9, HandlerQueueBytes: 40})
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	var calls atomic.Int32
	require.NoError(t, h.AddUnicastPubSub("test", func(context.Context, peer.AddrInfo, []byte) error {
		calls.Add(1)
		<-release
		return nil
	}))
	raw.handler(&hardeningStream{reader: bytes.NewReader(make([]byte, 32)), remote: "p1"})
	raw.handler(&hardeningStream{reader: bytes.NewReader(make([]byte, 32)), remote: "p2"})
	raw.handler(&hardeningStream{reader: bytes.NewReader(make([]byte, 8)), remote: "p3"})
	require.EqualValues(t, 1, h.UnicastStats().HandlerDropped)
	once.Do(func() { close(release) })
	waitUnicastHandlersIdle(t, h)
	require.EqualValues(t, 2, calls.Load())
}

// A message queued before its sender was blocked is not delivered.
func TestUnicastHandlerSkipsPeerBlockedWhileQueued(t *testing.T) {
	h, raw := newBudgetHost(t, UnicastConfig{HandlerWorkers: 1, HandlerQueueSize: 4, HandlerQueuePerPeer: 5})
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	var mu sync.Mutex
	var got []peer.ID
	require.NoError(t, h.AddUnicastPubSub("test", func(_ context.Context, from peer.AddrInfo, _ []byte) error {
		mu.Lock()
		got = append(got, from.ID)
		mu.Unlock()
		<-release
		return nil
	}))
	raw.handler(&hardeningStream{reader: bytes.NewReader([]byte("x")), remote: "first"})
	require.Eventually(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(got) == 1 }, time.Second, time.Millisecond)
	raw.handler(&hardeningStream{reader: bytes.NewReader([]byte("x")), remote: "bad"})
	h.BlockPeer("bad")
	once.Do(func() { close(release) })
	waitUnicastHandlersIdle(t, h)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []peer.ID{"first"}, got)
}

// The callback context stays valid after the callback returns, since callers
// may keep it with queued work, and is cancelled by close. Close waits for a
// callback that honours the context and gives up on one that does not.
func TestUnicastHandlerContextAndClose(t *testing.T) {
	t.Run("context outlives callback", func(t *testing.T) {
		h, raw := newBudgetHost(t, UnicastConfig{})
		ctxs := make(chan context.Context, 1)
		require.NoError(t, h.AddUnicastPubSub("test", func(ctx context.Context, _ peer.AddrInfo, _ []byte) error {
			ctxs <- ctx
			return nil
		}))
		raw.handler(&hardeningStream{reader: bytes.NewReader([]byte("x")), remote: "p"})
		ctx := <-ctxs
		waitUnicastHandlersIdle(t, h)
		require.NoError(t, ctx.Err())
		h.unicastHandlers.close()
		require.ErrorIs(t, ctx.Err(), context.Canceled)
	})

	t.Run("close cancels and waits", func(t *testing.T) {
		h, raw := newBudgetHost(t, UnicastConfig{HandlerWorkers: 1, HandlerQueueSize: 4, HandlerQueuePerPeer: 5, CloseTimeout: 5 * time.Second})
		entered := make(chan struct{})
		var finished atomic.Bool
		require.NoError(t, h.AddUnicastPubSub("test", func(ctx context.Context, _ peer.AddrInfo, _ []byte) error {
			close(entered)
			<-ctx.Done()
			finished.Store(true)
			return ctx.Err()
		}))
		raw.handler(&hardeningStream{reader: bytes.NewReader([]byte("x")), remote: "p"})
		<-entered
		raw.handler(&hardeningStream{reader: bytes.NewReader([]byte("queued")), remote: "p"})
		require.EqualValues(t, 1, h.UnicastStats().HandlerQueued)
		closeHandlersWithin(t, h, time.Second)
		require.True(t, finished.Load())
		require.EqualValues(t, 1, h.UnicastStats().HandlerDropped)
		require.Zero(t, h.UnicastStats().HandlerQueued)
		waitUnicastHandlersIdle(t, h)
		// Messages after close are dropped.
		s := &hardeningStream{reader: bytes.NewReader([]byte("late")), remote: "p"}
		raw.handler(s)
		require.EqualValues(t, 2, h.UnicastStats().HandlerDropped)
	})

	t.Run("close is bounded", func(t *testing.T) {
		h, raw := newBudgetHost(t, UnicastConfig{HandlerWorkers: 1, HandlerQueueSize: 4, HandlerQueuePerPeer: 5, CloseTimeout: 100 * time.Millisecond})
		entered := make(chan struct{})
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		require.NoError(t, h.AddUnicastPubSub("test", func(context.Context, peer.AddrInfo, []byte) error {
			close(entered)
			<-release // ignores ctx
			return nil
		}))
		raw.handler(&hardeningStream{reader: bytes.NewReader([]byte("x")), remote: "p"})
		<-entered
		closeHandlersWithin(t, h, time.Second)
	})
}

// Host.Close cancels the context of a running callback.
func TestHostCloseCancelsUnicastCallback(t *testing.T) {
	a := newUnicastTestHost(t, "a", SecureIO())
	b := newUnicastTestHost(t, "b", SecureIO())
	connectUnicastTestHosts(t, a, b)
	entered := make(chan context.Context, 1)
	require.NoError(t, b.AddUnicastPubSub("close", func(ctx context.Context, _ peer.AddrInfo, _ []byte) error {
		entered <- ctx
		<-ctx.Done()
		return nil
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, a.Unicast(ctx, b.Info(), "close", []byte("x")))
	var cbCtx context.Context
	select {
	case cbCtx = <-entered:
	case <-ctx.Done():
		t.Fatal("callback not called")
	}
	done := make(chan error, 1)
	go func() { done <- b.Close() }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("host close did not return")
	}
	require.ErrorIs(t, cbCtx.Err(), context.Canceled)
	waitUnicastHandlersIdle(t, b)
}

func TestUnicastConfigValidation(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		opt  Option
	}{
		{"negative timeout", WithUnicastConfig(UnicastConfig{WriteTimeout: -1})},
		{"negative workers", WithUnicastConfig(UnicastConfig{HandlerWorkers: -1})},
		{"per-peer reads above total", WithUnicastConfig(UnicastConfig{MaxConcurrentReads: 2, MaxConcurrentReadsPerPeer: 3})},
		{"per-peer handler above capacity", WithUnicastConfig(UnicastConfig{HandlerWorkers: 1, HandlerQueueSize: 1, HandlerQueuePerPeer: 3})},
		{"byte budget below message size", WithUnicastConfig(UnicastConfig{HandlerQueueBytes: 1024})},
		{"negative block list size", WithPeerBlockListSize(-1)},
		{"per-peer running above workers", WithUnicastConfig(UnicastConfig{HandlerWorkers: 2, HandlerRunningPerPeer: 3})},
		{"per-peer running holds every worker", WithUnicastConfig(UnicastConfig{HandlerWorkers: 4, HandlerRunningPerPeer: 4})},
		{"per-peer bytes above total", WithUnicastConfig(UnicastConfig{HandlerQueueBytes: 64 << 20, HandlerQueueBytesPerPeer: 65 << 20})},
		{"per-peer bytes below message size", WithUnicastConfig(UnicastConfig{HandlerQueueBytesPerPeer: 1 << 20})},
		{"negative per-IP reads", WithUnicastConfig(UnicastConfig{MaxConcurrentReadsPerIP: -1})},
		{"negative subnet reads", WithUnicastConfig(UnicastConfig{MaxConcurrentReadsPerSubnet: -1})},
		{"negative no-IP reads", WithUnicastConfig(UnicastConfig{MaxConcurrentReadsNoIP: -1})},
		{"per-IP reads above total", WithUnicastConfig(UnicastConfig{MaxConcurrentReads: 32, MaxConcurrentReadsPerIP: 33})},
		{"subnet reads above total", WithUnicastConfig(UnicastConfig{MaxConcurrentReads: 32, MaxConcurrentReadsPerSubnet: 33})},
		{"no-IP reads above total", WithUnicastConfig(UnicastConfig{MaxConcurrentReads: 32, MaxConcurrentReadsNoIP: 33})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewHost(ctx, Port(0), MasterKey(t.Name()), SecureIO(), tc.opt)
			require.Error(t, err)
		})
	}

	// Raising only MaxMessageSize derives the byte budgets from it.
	for _, tc := range []struct {
		name            string
		maxMsg          int
		perPeer, global int
	}{
		{"default message size", 0, 32 << 20, 256 << 20},
		{"64 MiB messages", 64 << 20, 128 << 20, 1 << 30},
		{"20 MiB messages", 20 << 20, 40 << 20, 320 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := []Option{SecureIO()}
			if tc.maxMsg > 0 {
				opts = append(opts, WithMaxMessageSize(tc.maxMsg))
			}
			h := newUnicastTestHost(t, "derived", opts...)
			require.Equal(t, tc.perPeer, h.cfg.Unicast.HandlerQueueBytesPerPeer)
			require.Equal(t, tc.global, h.cfg.Unicast.HandlerQueueBytes)
			// A message of the maximum size can be queued.
			size := effectiveMaxMessageSize(tc.maxMsg)
			require.True(t, h.unicastHandlers.submit("p", size, func(context.Context) {}))
			waitUnicastHandlersIdle(t, h)
		})
	}
	for _, tc := range []struct {
		name string
		opts []Option
	}{
		{"explicit per-peer budget below message size", []Option{WithMaxMessageSize(64 << 20), WithUnicastConfig(UnicastConfig{HandlerQueueBytesPerPeer: 32 << 20})}},
		{"explicit total budget below message size", []Option{WithMaxMessageSize(64 << 20), WithUnicastConfig(UnicastConfig{HandlerQueueBytes: 40 << 20})}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewHost(ctx, append([]Option{Port(0), MasterKey(t.Name()), SecureIO()}, tc.opts...)...)
			require.Error(t, err)
		})
	}
	// An explicit total budget caps the derived per-peer budget.
	h2 := newUnicastTestHost(t, "capped", SecureIO(), WithMaxMessageSize(64<<20), WithUnicastConfig(UnicastConfig{HandlerQueueBytes: 100 << 20}))
	require.Equal(t, 100<<20, h2.cfg.Unicast.HandlerQueueBytesPerPeer)

	h := newUnicastTestHost(t, "defaults", SecureIO(), WithUnicastConfig(UnicastConfig{HandlerWorkers: 2}), WithPeerBlockListSize(16))
	want := DefaultUnicastConfig
	want.HandlerWorkers = 2
	want.HandlerRunningPerPeer = 1    // leaves a worker for other peers
	want.MaxConcurrentReadsPerIP = 64 // derived: MaxConcurrentReads/4
	want.MaxConcurrentReadsNoIP = 64  // derived: MaxConcurrentReadsPerIP
	require.Equal(t, want, h.cfg.Unicast)
	require.Equal(t, 16, h.peerManager.maxBlacklistEntries)
}

func TestCountsTowardsBlockClassification(t *testing.T) {
	h, _ := newHardeningHost(t)
	h.cfg.SecureIO = true
	notSupported := msmux.ErrNotSupported[protocol.ID]{Protos: []protocol.ID{"x"}}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"cancelled", context.Canceled, false},
		{"reset", network.ErrReset, false},
		// Raw dependency errors never count, whatever they wrap.
		{"raw not supported", notSupported, false},
		{"raw too large", fmt.Errorf("x: %w", msmux.ErrTooLarge), false},
		{"connect wrapping not supported", &UnicastError{Phase: UnicastPhaseConnect, Err: notSupported}, false},
		{"open wrapping not supported", &UnicastError{Phase: UnicastPhaseOpen, Err: notSupported}, false},
		{"negotiation without peer fault", &UnicastError{Phase: UnicastPhaseNegotiate, Negotiation: NegotiationNotSupported, Err: notSupported}, false},
		{"peer fault", &UnicastError{Phase: UnicastPhaseNegotiate, Negotiation: NegotiationNotSupported, PeerFault: true, Err: notSupported}, true},
		{"wrapped peer fault", fmt.Errorf("send: %w", &UnicastError{PeerFault: true, Err: notSupported}), true},
	} {
		require.Equal(t, tc.want, h.countsTowardsBlock(tc.err), tc.name)
	}
}

type dialFailureHost struct {
	core.Host
	err error
}

func (h dialFailureHost) Connect(context.Context, peer.AddrInfo) error { return h.err }

// A dial error that wraps a multistream failure from security negotiation is
// not counted: the remote identity is not authenticated at that point.
func TestUnicastDialErrorNeverCounts(t *testing.T) {
	t.Run("dependency error chain", func(t *testing.T) {
		h, _ := newHardeningHost(t)
		h.cfg.SecureIO = true
		dialErr := &swarm.DialError{Peer: "target"}
		dialErr.DialErrors = append(dialErr.DialErrors, swarm.TransportError{
			Cause: fmt.Errorf("failed to negotiate security protocol: %w", msmux.ErrNotSupported[protocol.ID]{Protos: []protocol.ID{"security"}}),
		})
		h.host = dialFailureHost{err: fmt.Errorf("failed to dial: %w", dialErr)}
		for i := 0; i < 2*DefaultConfig.BlacklistTolerance; i++ {
			err := h.Unicast(context.Background(), peer.AddrInfo{ID: "target"}, "topic", []byte("x"))
			var uerr *UnicastError
			require.ErrorAs(t, err, &uerr)
			require.Equal(t, UnicastPhaseConnect, uerr.Phase)
			require.ErrorIs(t, err, msmux.ErrNotSupported[protocol.ID]{})
		}
		require.False(t, hasBlockEntry(h, "target"))
	})

	t.Run("real dial", func(t *testing.T) {
		// A listener that answers "na" to every security protocol.
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				go func() {
					defer c.Close()
					_ = c.SetDeadline(time.Now().Add(5 * time.Second))
					_, _, _ = msmux.NewMultistreamMuxer[protocol.ID]().Negotiate(c)
				}()
			}
		}()
		a := newUnicastTestHost(t, "a", SecureIO())
		_, pub, err := generateKeyPair(t.Name() + "target")
		require.NoError(t, err)
		target, err := peer.IDFromPublicKey(pub)
		require.NoError(t, err)
		addr, err := multiaddr.NewMultiaddr(fmt.Sprintf("/ip4/127.0.0.1/tcp/%d", l.Addr().(*net.TCPAddr).Port))
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err = a.Unicast(ctx, peer.AddrInfo{ID: target, Addrs: []multiaddr.Multiaddr{addr}}, "topic", []byte("x"))
		var uerr *UnicastError
		require.ErrorAs(t, err, &uerr)
		require.Equal(t, UnicastPhaseConnect, uerr.Phase)
		require.ErrorIs(t, err, msmux.ErrNotSupported[protocol.ID]{}, "expected the dependency's security negotiation failure in the chain")
		require.False(t, a.countsTowardsBlock(err))
		for i := 0; i < 2*DefaultConfig.BlacklistTolerance; i++ {
			require.Error(t, a.Unicast(ctx, peer.AddrInfo{ID: target, Addrs: []multiaddr.Multiaddr{addr}}, "topic", []byte("x")))
		}
		require.False(t, hasBlockEntry(a, target))
	})
}

type attributionConn struct {
	network.Conn
	remote  peer.ID
	sec     protocol.ID
	limited bool
	addr    multiaddr.Multiaddr
}

func (c attributionConn) RemotePeer() peer.ID { return c.remote }
func (c attributionConn) ConnState() network.ConnectionState {
	return network.ConnectionState{Security: c.sec}
}
func (c attributionConn) Stat() network.ConnStats {
	return network.ConnStats{Stats: network.Stats{Limited: c.limited}}
}
func (c attributionConn) RemoteMultiaddr() multiaddr.Multiaddr { return c.addr }

// Negotiation failures are only attributed on a direct connection that was
// authenticated as the target.
func TestUnicastNegotiationAttribution(t *testing.T) {
	h, _ := newHardeningHost(t)
	h.cfg.SecureIO = true
	direct := multiaddr.StringCast("/ip4/1.2.3.4/tcp/1")
	relayed := multiaddr.StringCast("/ip4/1.2.3.4/tcp/1/p2p/12D3KooWAXq16KNCz2r8qcoC7H2bNj86m9V3D6rSb9qWiPUcvqiB/p2p-circuit")
	ok := attributionConn{remote: "target", sec: "/noise", addr: direct}
	require.True(t, h.authenticatedDirect(ok, "target"))
	for name, c := range map[string]attributionConn{
		"other peer":  {remote: "other", sec: "/noise", addr: direct},
		"no security": {remote: "target", addr: direct},
		"plaintext":   {remote: "target", sec: "/plaintext/2.0.0", addr: direct},
		"limited":     {remote: "target", sec: "/noise", addr: direct, limited: true},
		"relayed":     {remote: "target", sec: "/noise", addr: relayed},
	} {
		require.False(t, h.authenticatedDirect(c, "target"), name)
	}
	require.False(t, h.authenticatedDirect(nil, "target"))
	h.cfg.SecureIO = false
	require.False(t, h.authenticatedDirect(ok, "target"))
}

type scriptedStream struct {
	bytes.Buffer // written by the initiator
	answer       io.Reader
}

func (s *scriptedStream) Read(p []byte) (int, error) { return s.answer.Read(p) }

func delimited(msgs ...string) []byte {
	var buf bytes.Buffer
	for _, m := range msgs {
		writeDelimited(&buf, m)
	}
	return buf.Bytes()
}

// Negotiation results carry an explicit failure type; I/O errors carry none.
func TestNegotiateUnicastProtocol(t *testing.T) {
	const proto = protocol.ID("/topic")
	for _, tc := range []struct {
		name    string
		answer  io.Reader
		failure NegotiationFailure
		wantErr bool
	}{
		{"success", bytes.NewReader(delimited(msmux.ProtocolID, string(proto))), "", false},
		{"not supported", bytes.NewReader(delimited(msmux.ProtocolID, "na")), NegotiationNotSupported, true},
		{"unexpected protocol", bytes.NewReader(delimited(msmux.ProtocolID, "/other")), NegotiationUnexpectedProtocol, true},
		{"bad header", bytes.NewReader(delimited("/multistream/0.0.1", string(proto))), NegotiationBadHeader, true},
		{"too large", bytes.NewReader(append([]byte{0xd1, 0x0f}, make([]byte, 2001)...)), NegotiationMalformed, true},
		{"no newline", bytes.NewReader([]byte{3, 'a', 'b', 'c'}), NegotiationMalformed, true},
		{"empty message", bytes.NewReader([]byte{0}), NegotiationMalformed, true},
		{"length overflow", bytes.NewReader(bytes.Repeat([]byte{0xff}, 11)), NegotiationMalformed, true},
		// go-multistream reads lengths with go-varint: minimal encoding only,
		// at most 9 bytes / 63 bits.
		{"non-minimal length", bytes.NewReader([]byte{0x81, 0x00, '\n'}), NegotiationMalformed, true},
		{"ten-byte length", bytes.NewReader(append(bytes.Repeat([]byte{0x80}, 9), 0x01)), NegotiationMalformed, true},
		{"nine-byte continuation", bytes.NewReader(bytes.Repeat([]byte{0x80}, 9)), NegotiationMalformed, true},
		{"max uint63 length", bytes.NewReader(append(bytes.Repeat([]byte{0xff}, 8), 0x7f)), NegotiationMalformed, true},
		{"truncated length", bytes.NewReader([]byte{0x81}), "", true},
		{"eof", bytes.NewReader(nil), "", true},
		{"truncated", bytes.NewReader([]byte{5, 'a'}), "", true},
		{"truncated after header", bytes.NewReader(delimited(msmux.ProtocolID)), "", true},
		{"reset", hardeningErrorReader{network.ErrReset}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &scriptedStream{answer: tc.answer}
			failure, err := negotiateUnicastProtocol(s, proto)
			require.Equal(t, tc.failure, failure)
			require.Equal(t, tc.wantErr, err != nil, "%v", err)
			switch tc.name {
			case "reset":
				require.ErrorIs(t, err, network.ErrReset)
			case "non-minimal length":
				require.ErrorIs(t, err, varint.ErrNotMinimal)
			case "ten-byte length", "nine-byte continuation":
				require.ErrorIs(t, err, varint.ErrOverflow)
			case "max uint63 length":
				require.ErrorIs(t, err, msmux.ErrTooLarge)
			}
			// The request is a standard multistream proposal.
			header, err := msmux.ReadNextToken[string](&s.Buffer)
			require.NoError(t, err)
			require.Equal(t, msmux.ProtocolID, header)
			got, err := msmux.ReadNextToken[protocol.ID](&s.Buffer)
			require.NoError(t, err)
			require.Equal(t, proto, got)
		})
	}
}

// A protocol cached in the peerstore and later removed by the peer is still
// detected: the send fails, counts, and does not clear earlier failures.
func TestUnicastCachedProtocolRemovedCounts(t *testing.T) {
	setup := func(t *testing.T) (*Host, *Host, context.Context) {
		a := newUnicastTestHost(t, "a", SecureIO())
		b := newUnicastTestHost(t, "b", SecureIO())
		connectUnicastTestHosts(t, a, b)
		const topic = "cached"
		require.NoError(t, b.AddUnicastPubSub(topic, func(context.Context, peer.AddrInfo, []byte) error { return nil }))
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		t.Cleanup(cancel)
		require.NoError(t, a.Unicast(ctx, b.Info(), topic, []byte("x")))
		b.host.RemoveStreamHandler(topic)
		require.NoError(t, a.host.Peerstore().AddProtocols(b.Info().ID, topic))
		return a, b, ctx
	}
	// Payloads up to eagerNegotiationMaxPayload wait for the answer first, so
	// the rejection is always seen. A zero byte payload makes the peer reset
	// right after rejecting, which a pipelined read could miss.
	for _, size := range []int{1, eagerNegotiationMaxPayload} {
		t.Run(fmt.Sprintf("payload=%d", size), func(t *testing.T) {
			a, b, ctx := setup(t)
			for i := 1; i <= DefaultConfig.BlacklistTolerance; i++ {
				err := a.Unicast(ctx, b.Info(), "cached", make([]byte, size))
				var uerr *UnicastError
				require.ErrorAs(t, err, &uerr)
				require.Equal(t, UnicastPhaseNegotiate, uerr.Phase, err.Error())
				require.Equal(t, NegotiationNotSupported, uerr.Negotiation, "attempt %d: %v", i, err)
				require.True(t, uerr.PeerFault)
				require.True(t, hasBlockEntry(a, b.Info().ID))
			}
			require.True(t, a.peerManager.Blocked(b.Info().ID))
		})
	}
	// A larger payload is pipelined. The send never succeeds, never clears
	// earlier failures, and a rejection that is read is classified.
	t.Run("pipelined payload", func(t *testing.T) {
		a, b, ctx := setup(t)
		a.peerManager.TryBlockPeer(b.Info().ID)
		for i := 0; i < 10; i++ {
			err := a.Unicast(ctx, b.Info(), "cached", make([]byte, 4<<20))
			var uerr *UnicastError
			require.ErrorAs(t, err, &uerr)
			if uerr.Negotiation != "" {
				require.Equal(t, NegotiationNotSupported, uerr.Negotiation)
				require.Equal(t, UnicastPhaseNegotiate, uerr.Phase)
			}
			require.True(t, hasBlockEntry(a, b.Info().ID))
			if a.peerManager.Blocked(b.Info().ID) {
				break
			}
		}
	})
}

// A peer whose callbacks do not return holds at most HandlerRunningPerPeer
// workers; other peers' messages still run.
func TestUnicastHandlerSlowPeerDoesNotBlockOthers(t *testing.T) {
	cfg := (UnicastConfig{HandlerWorkers: 4, HandlerRunningPerPeer: 2, HandlerQueueSize: 16, HandlerQueuePerPeer: 8}).withDefaults(32)
	p := newUnicastHandlerPool(cfg)
	release := make(chan struct{})
	t.Cleanup(func() { close(release); p.close() })
	var slowRunning atomic.Int32
	for i := 0; i < 6; i++ {
		require.True(t, p.submit("slow", 1, func(context.Context) { slowRunning.Add(1); <-release }))
	}
	require.Eventually(t, func() bool { return slowRunning.Load() == 2 }, time.Second, time.Millisecond)
	for _, other := range []peer.ID{"other-1", "other-2", "other-3"} {
		ran := make(chan struct{})
		require.True(t, p.submit(other, 1, func(context.Context) { close(ran) }))
		select {
		case <-ran:
		case <-time.After(time.Second):
			t.Fatalf("%s did not run while the slow peer held its workers", other)
		}
	}
	require.EqualValues(t, 2, slowRunning.Load())
}

// Workers take peers in turn.
func TestUnicastHandlerRoundRobin(t *testing.T) {
	cfg := (UnicastConfig{HandlerWorkers: 1, HandlerQueueSize: 16, HandlerQueuePerPeer: 8}).withDefaults(32)
	p := newUnicastHandlerPool(cfg)
	t.Cleanup(p.close)
	step := make(chan struct{})
	var mu sync.Mutex
	var order []string
	job := func(name string) func(context.Context) {
		return func(context.Context) {
			mu.Lock()
			order = append(order, name)
			mu.Unlock()
			<-step
		}
	}
	started := func() int { mu.Lock(); defer mu.Unlock(); return len(order) }
	require.True(t, p.submit("a", 1, job("a1")))
	require.Eventually(t, func() bool { return started() == 1 }, time.Second, time.Millisecond)
	for _, name := range []string{"a2", "a3"} {
		require.True(t, p.submit("a", 1, job(name)))
	}
	for _, name := range []string{"b1", "b2"} {
		require.True(t, p.submit("b", 1, job(name)))
	}
	for i := 1; i < 5; i++ {
		step <- struct{}{}
		require.Eventually(t, func() bool { return started() == i+1 }, time.Second, time.Millisecond)
	}
	step <- struct{}{}
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"a1", "b1", "a2", "b2", "a3"}, order)
}

// One peer sending large messages stops at its own byte budget; other peers
// are still admitted.
func TestUnicastHandlerPerPeerBytes(t *testing.T) {
	cfg := (UnicastConfig{HandlerWorkers: 1, HandlerQueueSize: 8, HandlerQueuePerPeer: 8,
		HandlerQueueBytes: 160, HandlerQueueBytesPerPeer: 64}).withDefaults(32)
	require.NoError(t, cfg.validate(32))
	p := newUnicastHandlerPool(cfg)
	release := make(chan struct{})
	t.Cleanup(func() { close(release); p.close() })
	block := func(context.Context) { <-release }
	require.True(t, p.submit("big", 32, block))
	require.True(t, p.submit("big", 32, block))
	require.False(t, p.submit("big", 32, block))
	require.False(t, p.submit("big", 1, block))
	for _, other := range []peer.ID{"other-1", "other-2"} {
		require.True(t, p.submit(other, 32, block), other)
	}
	require.EqualValues(t, 2, p.dropped.Load())
}

// Close racing with submit leaves no message or budget behind.
func TestUnicastHandlerConcurrentSubmitClose(t *testing.T) {
	cfg := (UnicastConfig{HandlerWorkers: 1, HandlerQueueSize: 8, HandlerQueuePerPeer: 9, CloseTimeout: time.Second}).withDefaults(32)
	for round := 0; round < 1000; round++ {
		p := newUnicastHandlerPool(cfg)
		start := make(chan struct{})
		var wg sync.WaitGroup
		var accepted, ran atomic.Int32
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if p.submit(peer.ID(fmt.Sprint("peer", i%3)), 1, func(context.Context) { ran.Add(1) }) {
					accepted.Add(1)
				}
			}()
		}
		wg.Add(1)
		go func() { defer wg.Done(); <-start; p.close() }()
		close(start)
		wg.Wait()
		p.mu.Lock()
		pending, bytes, peers, ready := p.pending, p.bytes, len(p.peers), len(p.ready)
		p.mu.Unlock()
		require.Zero(t, pending, "round %d", round)
		require.Zero(t, bytes, "round %d", round)
		require.Zero(t, peers, "round %d", round)
		require.Zero(t, ready, "round %d", round)
		// Every message was either run or counted as dropped.
		require.EqualValues(t, 16, int(ran.Load())+int(p.dropped.Load()), "round %d", round)
		require.LessOrEqual(t, ran.Load(), accepted.Load())
	}
}
