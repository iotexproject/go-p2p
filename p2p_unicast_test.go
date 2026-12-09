package p2p

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	msmux "github.com/multiformats/go-multistream"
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
	workers := b.cfg.Unicast.HandlerWorkers
	for i := 0; i < workers; i++ {
		require.NoError(t, a.Unicast(ctx, b.Info(), "busy", []byte("valid")))
	}
	require.Eventually(t, func() bool { return calls.Load() == int32(workers) }, 2*time.Second, time.Millisecond)
	// Every worker is busy; further messages are read and queued.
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
	h.cfg.Unicast = ucfg.withDefaults()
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
	requireUnicastSlotsEmpty(t, h)
	once.Do(func() { close(release) })
	waitUnicastHandlersIdle(t, h)
	require.EqualValues(t, 2, calls.Load())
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
		closeHandlersWithin(t, h, time.Second)
		require.True(t, finished.Load())
		require.EqualValues(t, 1, h.UnicastStats().HandlerDropped)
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewHost(ctx, Port(0), MasterKey(t.Name()), SecureIO(), tc.opt)
			require.Error(t, err)
		})
	}

	h := newUnicastTestHost(t, "defaults", SecureIO(), WithUnicastConfig(UnicastConfig{HandlerWorkers: 2}), WithPeerBlockListSize(16))
	want := DefaultUnicastConfig
	want.HandlerWorkers = 2
	require.Equal(t, want, h.cfg.Unicast)
	require.Equal(t, 16, h.peerManager.maxBlacklistEntries)
}

func TestCountsTowardsBlockClassification(t *testing.T) {
	h, _ := newHardeningHost(t)
	h.cfg.SecureIO = true
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{context.Canceled, false},
		{context.DeadlineExceeded, false},
		{network.ErrReset, false},
		{errors.New("dial backoff"), false},
		{fmt.Errorf("failed to negotiate protocol: %w", context.DeadlineExceeded), false},
		{fmt.Errorf("failed to negotiate protocol: %w", msmux.ErrNotSupported[protocol.ID]{Protos: []protocol.ID{"x"}}), true},
		{fmt.Errorf("failed to negotiate protocol: %w", msmux.ErrUnrecognizedResponse[protocol.ID]{Actual: "y", Expected: "x"}), true},
		{fmt.Errorf("failed to negotiate protocol: %w", msmux.ErrTooLarge), true},
	} {
		require.Equal(t, tc.want, h.countsTowardsBlock(tc.err), tc.err.Error())
	}
	// Without secure IO the remote identity is not authenticated.
	h.cfg.SecureIO = false
	require.False(t, h.countsTowardsBlock(msmux.ErrNotSupported[protocol.ID]{}))
}
