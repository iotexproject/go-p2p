package p2p

import (
	"context"
	"math"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
)

func intp(v int) *int                     { return &v }
func durp(v time.Duration) *time.Duration { return &v }
func gossipCfg(p GossipSubParams) *Config {
	cfg := DefaultConfig
	cfg.Gossip = true
	cfg.GossipSub = p
	return &cfg
}
func applyOpts(t *testing.T, opts ...Option) *Config {
	cfg := DefaultConfig
	for _, o := range opts {
		require.NoError(t, o(&cfg))
	}
	return &cfg
}

// With nothing set, the router must be created exactly as before: no
// GossipSub option at all, so it keeps pubsub.DefaultGossipSubParams().
func TestGossipSubParamsDefaultUnchanged(t *testing.T) {
	r := require.New(t)
	r.False(DefaultConfig.GossipSub.IsSet())

	for _, cfg := range []*Config{
		applyOpts(t, Gossip()),
		applyOpts(t, Gossip(), WithGossipSubParams(GossipSubParams{})),
		applyOpts(t), // floodsub
	} {
		opts, err := gossipSubOptions(cfg)
		r.NoError(err)
		r.Empty(opts)
	}

	rp, err := GossipSubParams{}.routerParams()
	r.NoError(err)
	r.Equal(pubsub.DefaultGossipSubParams(), rp)
	// The values in effect today, for the record.
	r.Equal(6, rp.D)
	r.Equal(5, rp.Dlo)
	r.Equal(12, rp.Dhi)
	r.Equal(2, rp.Dout)
	r.Equal(6, rp.Dlazy)
	r.Equal(time.Second, rp.HeartbeatInterval)
}

// Only the fields that are set change; every other router parameter keeps
// its default.
func TestGossipSubParamsOverrideOnlySetFields(t *testing.T) {
	r := require.New(t)
	rp, err := GossipSubParams{D: intp(6), Dlo: intp(4), Dhi: intp(8)}.routerParams()
	r.NoError(err)
	want := pubsub.DefaultGossipSubParams()
	want.D, want.Dlo, want.Dhi = 6, 4, 8
	r.Equal(want, rp)

	rp, err = GossipSubParams{Dlazy: intp(3), HeartbeatInterval: durp(700 * time.Millisecond)}.routerParams()
	r.NoError(err)
	want = pubsub.DefaultGossipSubParams()
	want.Dlazy, want.HeartbeatInterval = 3, 700*time.Millisecond
	r.Equal(want, rp)

	// Dout and Dlazy may be zero when set explicitly.
	_, err = GossipSubParams{D: intp(2), Dlo: intp(1), Dhi: intp(4), Dout: intp(0), Dlazy: intp(0)}.routerParams()
	r.NoError(err)

	opts, err := gossipSubOptions(gossipCfg(GossipSubParams{D: intp(6), Dlo: intp(4), Dhi: intp(8)}))
	r.NoError(err)
	r.Len(opts, 1)
}

func TestWithGossipSubParamsMerges(t *testing.T) {
	r := require.New(t)
	d := 7
	src := GossipSubParams{D: &d, Dhi: intp(9)}
	cfg := applyOpts(t, Gossip(),
		WithGossipSubParams(src),
		WithGossipSubParams(GossipSubParams{Dhi: intp(10), Dlazy: intp(4)}),
	)
	// the option copies values: later changes to the caller's variables do not leak in
	d = 100
	r.Equal(7, *cfg.GossipSub.D)
	r.Equal(10, *cfg.GossipSub.Dhi)
	r.Equal(4, *cfg.GossipSub.Dlazy)
	r.Nil(cfg.GossipSub.Dlo)
	r.Nil(cfg.GossipSub.HeartbeatInterval)
}

func TestGossipSubParamsInvalid(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params GossipSubParams
		errMsg string
	}{
		{"D zero", GossipSubParams{D: intp(0)}, "D=0 must be positive"},
		{"D zero with whole mesh zero", GossipSubParams{D: intp(0), Dlo: intp(0), Dhi: intp(0), Dout: intp(0)}, "D=0 must be positive"},
		{"D negative", GossipSubParams{D: intp(-1)}, "D=-1 must not be negative"},
		{"Dlo negative", GossipSubParams{Dlo: intp(-3)}, "Dlo=-3 must not be negative"},
		{"Dhi negative", GossipSubParams{Dhi: intp(-1)}, "Dhi=-1 must not be negative"},
		{"Dout negative", GossipSubParams{Dout: intp(-1)}, "Dout=-1 must not be negative"},
		{"Dlazy negative", GossipSubParams{Dlazy: intp(-1)}, "Dlazy=-1 must not be negative"},
		{"Dlo above D", GossipSubParams{D: intp(6), Dlo: intp(7), Dhi: intp(8)}, "Dlo=7 must not exceed D=6"},
		{"Dlo above default D", GossipSubParams{Dlo: intp(7)}, "Dlo=7 must not exceed D=6"},
		{"D above Dhi", GossipSubParams{D: intp(9), Dlo: intp(4), Dhi: intp(8)}, "D=9 must not exceed Dhi=8"},
		{"D above default Dhi", GossipSubParams{D: intp(13)}, "D=13 must not exceed Dhi=12"},
		{"Dhi below Dscore", GossipSubParams{D: intp(3), Dlo: intp(2), Dhi: intp(3), Dout: intp(1)}, "Dhi=3 must be at least Dscore=4"},
		{"Dout equals Dlo", GossipSubParams{D: intp(8), Dlo: intp(3), Dhi: intp(10), Dout: intp(3)}, "Dout=3 must be less than Dlo=3"},
		{"Dout equals D/2", GossipSubParams{D: intp(4), Dlo: intp(4), Dhi: intp(8)}, "Dout=2 must be less than D/2=2"},
		{"Dout above D/2", GossipSubParams{Dout: intp(4)}, "Dout=4 must be less than D/2=3"},
		{"heartbeat zero", GossipSubParams{HeartbeatInterval: durp(0)}, "HeartbeatInterval=0s must be at least 100ms"},
		{"heartbeat negative", GossipSubParams{HeartbeatInterval: durp(-time.Second)}, "HeartbeatInterval=-1s must be at least 100ms"},
		{"heartbeat 1ns", GossipSubParams{HeartbeatInterval: durp(time.Nanosecond)}, "HeartbeatInterval=1ns must be at least 100ms"},
		{"heartbeat below floor", GossipSubParams{HeartbeatInterval: durp(99 * time.Millisecond)}, "HeartbeatInterval=99ms must be at least 100ms"},
		{"huge D", GossipSubParams{D: intp(math.MaxInt)}, "must not exceed Dhi=12"},
		{"huge Dout", GossipSubParams{Dout: intp(math.MaxInt)}, "must be less than Dlo=5"},
		{"min D", GossipSubParams{D: intp(math.MinInt)}, "must not be negative"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			err := tc.params.Validate()
			r.ErrorContains(err, tc.errMsg)
			_, err = gossipSubOptions(gossipCfg(tc.params))
			r.ErrorContains(err, tc.errMsg)
			// NewHost fails cleanly, before opening a listener
			var h *Host
			r.NotPanics(func() {
				h, err = NewHost(context.Background(), Port(0), Gossip(), WithGossipSubParams(tc.params))
			})
			r.ErrorContains(err, tc.errMsg)
			r.Nil(h)
		})
	}
}

// Anything our validation accepts, go-libp2p-pubsub accepts too.
func TestGossipSubParamsAcceptedByLibp2p(t *testing.T) {
	for _, p := range []GossipSubParams{
		{},
		{D: intp(6), Dlo: intp(4), Dhi: intp(8)},
		{D: intp(2), Dlo: intp(1), Dhi: intp(4), Dout: intp(0)},
		{D: intp(32), Dlo: intp(24), Dhi: intp(32), Dlazy: intp(32)},
		{HeartbeatInterval: durp(MinGossipSubHeartbeatInterval)},
		{D: intp(math.MaxInt), Dlo: intp(math.MaxInt), Dhi: intp(math.MaxInt)},
	} {
		rp, err := p.routerParams()
		require.NoError(t, err)
		h, err := NewHost(context.Background(), Port(0), SecureIO(), Gossip(), WithGossipSubParams(p))
		require.NoError(t, err, "%+v", rp)
		require.NoError(t, h.Close())
	}
}

// The history defaults are writable package variables of go-libp2p-pubsub.
// In GossipSub mode, invalid effective history is an error, not a panic, with
// or without overrides; without overrides still no option is passed.
func TestGossipSubParamsHistory(t *testing.T) {
	savedLen, savedGossip := pubsub.GossipSubHistoryLength, pubsub.GossipSubHistoryGossip
	defer func() { pubsub.GossipSubHistoryLength, pubsub.GossipSubHistoryGossip = savedLen, savedGossip }()
	for _, tc := range []struct {
		length, gossip int
		errMsg         string
	}{
		{5, 6, "HistoryGossip=6 must not exceed HistoryLength=5"},
		{0, 0, "HistoryLength=0 must be positive"},
		{-1, 0, "HistoryLength=-1 must be positive"},
		{5, -1, "HistoryGossip=-1 must not be negative"},
	} {
		t.Run(tc.errMsg, func(t *testing.T) {
			r := require.New(t)
			pubsub.GossipSubHistoryLength, pubsub.GossipSubHistoryGossip = tc.length, tc.gossip
			p := GossipSubParams{D: intp(6)}
			r.ErrorContains(p.Validate(), tc.errMsg)
			for _, opts := range [][]Option{
				{Gossip(), WithGossipSubParams(p)},
				{Gossip()}, // no overrides
			} {
				var (
					h   *Host
					err error
				)
				r.NotPanics(func() {
					h, err = NewHost(context.Background(), append([]Option{Port(0), SecureIO()}, opts...)...)
				})
				r.ErrorContains(err, tc.errMsg)
				r.Nil(h)
			}
			// floodsub has no message cache: not checked
			h, err := NewHost(context.Background(), Port(0), SecureIO())
			r.NoError(err)
			r.NoError(h.Close())
		})
	}
	pubsub.GossipSubHistoryLength, pubsub.GossipSubHistoryGossip = savedLen, savedGossip
	// valid defaults, no overrides: no option
	opts, err := gossipSubOptions(applyOpts(t, Gossip()))
	require.NoError(t, err)
	require.Empty(t, opts)
}

// Concurrent and repeated Close calls run the shutdown once and all return
// its result.
func TestHostConcurrentClose(t *testing.T) {
	r := require.New(t)
	h, err := NewHost(context.Background(), Port(0), SecureIO(), Gossip())
	r.NoError(err)
	r.NoError(h.AddBroadcastPubSub(context.Background(), "t", nil, func(context.Context, peer.ID, []byte) error { return nil }))
	const n = 16
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- h.Close()
		}()
	}
	r.NotPanics(wg.Wait)
	close(errs)
	for err := range errs {
		r.NoError(err)
	}
	r.NoError(h.Close())
}

// A NewHost that fails after the libp2p host is listening releases the
// listener (and the DHT) instead of leaking them.
func TestNewHostFailureReleasesListener(t *testing.T) {
	r := require.New(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	r.NoError(err)
	port := l.Addr().(*net.TCPAddr).Port
	r.NoError(l.Close())
	for i := 0; i < 3; i++ {
		// lru.New rejects a zero size, after the host and the DHT started
		h, err := NewHost(context.Background(), HostName("127.0.0.1"), Port(port), SecureIO(), Gossip(),
			func(cfg *Config) error { cfg.RateLimiterLRUSize = 0; return nil })
		r.Error(err)
		r.Nil(h)
		l, err = net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
		r.NoError(err, "port still bound after a failed NewHost")
		r.NoError(l.Close())
	}
}

// Close stops the router even when the caller's context lives on.
func TestHostCloseStopsPubSub(t *testing.T) {
	r := require.New(t)
	for _, opts := range [][]Option{
		{Gossip()},
		{Gossip(), WithGossipSubParams(GossipSubParams{D: intp(6), Dlo: intp(4), Dhi: intp(8)})},
		{}, // floodsub
	} {
		h, err := NewHost(context.Background(), append([]Option{Port(0), SecureIO()}, opts...)...)
		r.NoError(err)
		top, err := h.pubsub.Join("before-close")
		r.NoError(err)
		r.NoError(top.Close())
		r.NoError(h.Close())
		// the event loop has exited: requests fail with the router's context error
		_, err = h.pubsub.Join("after-close")
		r.ErrorIs(err, context.Canceled)
		r.Nil(h.pubsub.GetTopics())
	}
}

func TestGossipSubParamsRequireGossip(t *testing.T) {
	r := require.New(t)
	_, err := gossipSubOptions(applyOpts(t, WithGossipSubParams(GossipSubParams{D: intp(6)})))
	r.ErrorContains(err, "gossip is disabled")
	h, err := NewHost(context.Background(), Port(0), WithGossipSubParams(GossipSubParams{D: intp(6)}))
	r.ErrorContains(err, "gossip is disabled")
	r.Nil(h)
}

// Hosts with tuned parameters still deliver broadcasts.
func TestGossipSubTunedBroadcast(t *testing.T) {
	r := require.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const n = 8
	tuned := GossipSubParams{D: intp(4), Dlo: intp(3), Dhi: intp(6), Dout: intp(1), Dlazy: intp(3), HeartbeatInterval: durp(200 * time.Millisecond)}
	var received atomic.Int32
	hosts := make([]*Host, n)
	for i := range hosts {
		h, err := NewHost(ctx, Port(0), SecureIO(), Gossip(), MasterKey("tuned-"+strconv.Itoa(i)), WithGossipSubParams(tuned))
		r.NoError(err)
		r.NoError(h.AddBroadcastPubSub(ctx, "tuned", nil, func(context.Context, peer.ID, []byte) error {
			received.Add(1)
			return nil
		}))
		hosts[i] = h
	}
	defer func() {
		for _, h := range hosts {
			r.NoError(h.Close())
		}
	}()
	for i := 1; i < n; i++ {
		r.NoError(hosts[i].Connect(ctx, hosts[i-1].Info()))
		r.NoError(hosts[i].Connect(ctx, hosts[0].Info()))
	}
	// wait for the mesh to form
	r.NoError(waitUntil(100*time.Millisecond, 10*time.Second, func() bool {
		for _, h := range hosts {
			if len(h.pubsub.ListPeers("tuned")) == 0 {
				return false
			}
		}
		return true
	}))
	time.Sleep(time.Second)
	r.NoError(hosts[n-1].Broadcast(ctx, "tuned", []byte("hello")))
	// every host, the publisher included, delivers the message once
	r.NoError(waitUntil(100*time.Millisecond, 10*time.Second, func() bool {
		return received.Load() == n
	}))
}

// RequirePQKeyExchange and tuned GossipSub parameters work together: two
// hosts connect over the PQ-only TLS transport and deliver a broadcast.
func TestGossipSubParamsWithRequirePQKeyExchange(t *testing.T) {
	r := require.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tuned := GossipSubParams{D: intp(6), Dlo: intp(4), Dhi: intp(8), HeartbeatInterval: durp(200 * time.Millisecond)}
	received := make([]atomic.Int32, 2)
	hosts := make([]*Host, 2)
	for i := range hosts {
		h, err := NewHost(ctx, Port(0), SecureIO(), DisableNoise(), RequirePQKeyExchange(), Gossip(),
			MasterKey(t.Name()+strconv.Itoa(i)), WithGossipSubParams(tuned))
		r.NoError(err)
		r.NoError(h.AddBroadcastPubSub(ctx, "pq", nil, func(context.Context, peer.ID, []byte) error {
			received[i].Add(1)
			return nil
		}))
		hosts[i] = h
	}
	defer func() {
		for _, h := range hosts {
			r.NoError(h.Close())
		}
	}()
	r.NoError(hosts[1].Connect(ctx, hosts[0].Info()))
	r.NoError(waitUntil(50*time.Millisecond, 10*time.Second, func() bool {
		return len(hosts[0].pubsub.ListPeers("pq")) == 1 && len(hosts[1].pubsub.ListPeers("pq")) == 1
	}))
	// a publish right after the peers see each other's subscription can be
	// lost while the pubsub stream is still being set up; publish until the
	// other host has one
	r.NoError(waitUntil(200*time.Millisecond, 10*time.Second, func() bool {
		r.NoError(hosts[1].Broadcast(ctx, "pq", []byte("hello")))
		return received[0].Load() > 0
	}))
	r.Positive(received[1].Load())
}
