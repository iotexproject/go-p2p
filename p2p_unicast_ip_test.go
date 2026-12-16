package p2p

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/multiformats/go-multiaddr"
	"github.com/stretchr/testify/require"
)

const testRelayID = "QmYyQSo1c1Ym7orWxLYvCrM2EmxFTANf8wXmmE7DWjhx5N"

func TestUnicastSourceOf(t *testing.T) {
	v4 := unicastSource{ip: netip.MustParsePrefix("203.0.113.7/32"), subnet: netip.MustParsePrefix("203.0.113.0/24")}
	v6 := unicastSource{ip: netip.MustParsePrefix("2001:db8:1:2::/64"), subnet: netip.MustParsePrefix("2001:db8:1::/48")}
	for _, tc := range []struct {
		addr string
		want unicastSource
	}{
		{"/ip4/203.0.113.7/tcp/4001", v4},
		{"/ip4/203.0.113.7/udp/4001/quic-v1", v4},
		// An IPv4-mapped IPv6 address is the IPv4 address.
		{"/ip6/::ffff:203.0.113.7/tcp/4001", v4},
		{"/ip6/::ffff:cb00:7107/tcp/1", v4},
		// Host bits below /64 do not matter.
		{"/ip6/2001:db8:1:2:3:4:5:6/tcp/4001", v6},
		{"/ip6/2001:db8:1:2::1/tcp/9", v6},
		{"/ip6zone/eth0/ip6/fe80::1/tcp/1", unicastSource{ip: netip.MustParsePrefix("fe80::/64"), subnet: netip.MustParsePrefix("fe80::/48")}},
		// Relayed connections carry the relay's address; they have no IP.
		{"/ip4/203.0.113.7/tcp/4001/p2p/" + testRelayID + "/p2p-circuit", unicastSource{}},
		{"/dns4/example.com/tcp/4001", unicastSource{}},
		{"/unix/tmp/p2p.sock", unicastSource{}},
		{"", unicastSource{}},
	} {
		t.Run(tc.addr, func(t *testing.T) {
			got := unicastSourceOf(testMultiaddr(tc.addr))
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.want.hasIP(), got.hasIP())
		})
	}
	// The two families never share a key.
	require.NotEqual(t, unicastSourceOf(testMultiaddr("/ip4/0.0.0.1/tcp/1")).ip,
		unicastSourceOf(testMultiaddr("/ip6/::1/tcp/1")).ip)
}

func testMultiaddr(s string) multiaddr.Multiaddr {
	if s == "" {
		return nil
	}
	return multiaddr.StringCast(s)
}

type addrConn struct {
	hardeningConn
	addr multiaddr.Multiaddr
}

func (c addrConn) RemoteMultiaddr() multiaddr.Multiaddr { return c.addr }

// addrStream is an inbound stream from a given remote address. Reads go to
// pipe when it is set (so the read deadline applies), else to reader; readErr
// makes every read fail. deadlineSet records that the read was started, which
// only happens once the stream holds a read slot.
type addrStream struct {
	hardeningStream
	addr        multiaddr.Multiaddr
	pipe        net.Conn
	readErr     error
	deadlineSet bool
}

func (s *addrStream) Conn() network.Conn {
	return addrConn{hardeningConn: hardeningConn{remote: s.remote}, addr: s.addr}
}
func (s *addrStream) Read(p []byte) (int, error) {
	switch {
	case s.readErr != nil:
		return 0, s.readErr
	case s.pipe != nil:
		return s.pipe.Read(p)
	}
	return s.reader.Read(p)
}
func (s *addrStream) SetReadDeadline(d time.Time) error {
	s.deadlineSet = true
	if s.deadlineErr != nil {
		return s.deadlineErr
	}
	if s.pipe != nil {
		return s.pipe.SetReadDeadline(d)
	}
	return nil
}

// slotProbe opens streams through the stream handler that AddUnicastPubSub
// registers and keeps the accepted ones reading until releaseAll.
type slotProbe struct {
	t       *testing.T
	h       *Host
	raw     *hardeningHost
	wg      sync.WaitGroup
	writers []net.Conn
}

func newSlotProbe(t *testing.T, ucfg UnicastConfig) *slotProbe {
	t.Helper()
	h, raw := newBudgetHost(t, ucfg)
	require.NoError(t, h.AddUnicastPubSub("test", func(context.Context, peer.AddrInfo, []byte) error { return nil }))
	sp := &slotProbe{t: t, h: h, raw: raw}
	t.Cleanup(sp.releaseAll)
	return sp
}

// open starts a stream from p at addr and reports whether it got a read slot.
func (sp *slotProbe) open(p peer.ID, addr string) bool {
	sp.t.Helper()
	before := sp.h.UnicastStats()
	r, w := net.Pipe()
	sp.writers = append(sp.writers, w)
	s := &addrStream{hardeningStream: hardeningStream{remote: p}, addr: testMultiaddr(addr), pipe: r}
	sp.wg.Add(1)
	go func() {
		defer sp.wg.Done()
		defer r.Close()
		sp.raw.handler(s)
	}()
	// The slot is taken or refused before the first read.
	settled := func(s UnicastStats) int64 { return s.ReadsActive + int64(s.ReadRejected) }
	require.Eventually(sp.t, func() bool {
		return settled(sp.h.UnicastStats()) == settled(before)+1
	}, 2*time.Second, time.Millisecond)
	return sp.h.UnicastStats().ReadsActive == before.ReadsActive+1
}

func (sp *slotProbe) releaseAll() {
	for _, w := range sp.writers {
		_ = w.Close()
	}
	sp.writers = nil
	sp.wg.Wait()
	requireUnicastSlotsEmpty(sp.t, sp.h)
}

// Many peer IDs behind one IP share its bucket, while other IPs keep theirs.
func TestUnicastReadSlotsPerIP(t *testing.T) {
	sp := newSlotProbe(t, UnicastConfig{MaxConcurrentReads: 64, MaxConcurrentReadsPerPeer: 4, MaxConcurrentReadsPerIP: 8})
	for i := 0; i < 8; i++ {
		require.True(t, sp.open(peer.ID(fmt.Sprintf("sybil-%d", i)), fmt.Sprintf("/ip4/203.0.113.7/tcp/%d", 1000+i)))
	}
	require.EqualValues(t, 1, sp.h.UnicastStats().IPBuckets)
	// A new peer ID on the same IP, also through an IPv4-mapped IPv6 address.
	require.False(t, sp.open("sybil-new", "/ip4/203.0.113.7/tcp/2000"))
	require.False(t, sp.open("sybil-mapped", "/ip6/::ffff:203.0.113.7/tcp/2001"))
	stats := sp.h.UnicastStats()
	require.EqualValues(t, 2, stats.ReadRejectedIP)
	require.EqualValues(t, 2, stats.ReadRejected)
	// Other addresses, including the neighbour in the same /24, still get slots.
	require.True(t, sp.open("honest-1", "/ip4/203.0.113.8/tcp/4001"))
	require.True(t, sp.open("honest-2", "/ip4/198.51.100.1/tcp/4001"))
	require.EqualValues(t, 3, sp.h.UnicastStats().IPBuckets)
	require.EqualValues(t, 10, sp.h.UnicastStats().ReadsActive)
	sp.releaseAll()
	// The bucket is free again once its streams are done.
	require.True(t, sp.open("sybil-new", "/ip4/203.0.113.7/tcp/2000"))
}

// Addresses in one IPv6 /64 share a bucket.
func TestUnicastReadSlotsIPv6Prefix(t *testing.T) {
	sp := newSlotProbe(t, UnicastConfig{MaxConcurrentReads: 64, MaxConcurrentReadsPerPeer: 4, MaxConcurrentReadsPerIP: 2})
	require.True(t, sp.open("a", "/ip6/2001:db8:0:1::1/tcp/1"))
	require.True(t, sp.open("b", "/ip6/2001:db8:0:1:ffff:ffff:ffff:fffe/tcp/1"))
	require.False(t, sp.open("c", "/ip6/2001:db8:0:1::3/tcp/1"))
	require.True(t, sp.open("d", "/ip6/2001:db8:0:2::1/tcp/1"))
	require.EqualValues(t, 1, sp.h.UnicastStats().ReadRejectedIP)
	require.EqualValues(t, 2, sp.h.UnicastStats().IPBuckets)
}

func TestUnicastReadSlotsSubnet(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("enabled=%v", enabled), func(t *testing.T) {
			ucfg := UnicastConfig{MaxConcurrentReads: 64, MaxConcurrentReadsPerPeer: 4, MaxConcurrentReadsPerIP: 4}
			if enabled {
				ucfg.MaxConcurrentReadsPerSubnet = 6
			}
			sp := newSlotProbe(t, ucfg)
			for _, nw := range []struct{ a, b, c, other string }{
				{"/ip4/198.51.100.1/tcp/1", "/ip4/198.51.100.2/tcp/1", "/ip4/198.51.100.3/tcp/1", "/ip4/198.51.101.1/tcp/1"},
				{"/ip6/2001:db8:1:1::1/tcp/1", "/ip6/2001:db8:1:2::1/tcp/1", "/ip6/2001:db8:1:3::1/tcp/1", "/ip6/2001:db8:2::1/tcp/1"},
			} {
				for i := 0; i < 4; i++ {
					require.True(t, sp.open(peer.ID(fmt.Sprintf("%s-a%d", nw.a, i)), nw.a))
				}
				for i := 0; i < 2; i++ {
					require.True(t, sp.open(peer.ID(fmt.Sprintf("%s-b%d", nw.b, i)), nw.b))
				}
				require.Equal(t, !enabled, sp.open(peer.ID(nw.c), nw.c))
				require.True(t, sp.open(peer.ID(nw.other), nw.other))
			}
			stats := sp.h.UnicastStats()
			if enabled {
				require.EqualValues(t, 2, stats.ReadRejectedSubnet)
				require.EqualValues(t, 4, stats.SubnetBuckets)
			} else {
				require.Zero(t, stats.ReadRejected)
				require.Zero(t, stats.SubnetBuckets)
			}
			require.Zero(t, stats.ReadRejectedIP)
		})
	}
}

// Streams without an IP share one bounded bucket, whatever peer ID or relay
// they come through, and are not charged to the relay's IP.
func TestUnicastReadSlotsNoIPBucket(t *testing.T) {
	sp := newSlotProbe(t, UnicastConfig{MaxConcurrentReads: 64, MaxConcurrentReadsPerPeer: 4, MaxConcurrentReadsPerIP: 4, MaxConcurrentReadsNoIP: 3})
	relayed := "/ip4/192.0.2.1/tcp/4001/p2p/" + testRelayID + "/p2p-circuit"
	require.True(t, sp.open("relayed-1", relayed))
	require.True(t, sp.open("no-addr", ""))
	require.True(t, sp.open("dns", "/dns4/example.com/tcp/1"))
	for i := 0; i < 3; i++ {
		require.False(t, sp.open(peer.ID(fmt.Sprintf("relayed-new-%d", i)), relayed))
	}
	require.False(t, sp.open("unparsable", "/unix/tmp/x.sock"))
	stats := sp.h.UnicastStats()
	require.EqualValues(t, 4, stats.ReadRejectedNoIP)
	require.Zero(t, stats.IPBuckets)
	// The relay's own IP is untouched.
	for i := 0; i < 4; i++ {
		require.True(t, sp.open(peer.ID(fmt.Sprintf("relay-direct-%d", i)), "/ip4/192.0.2.1/tcp/4001"))
	}
	require.EqualValues(t, 1, sp.h.UnicastStats().IPBuckets)
}

// readPath is one way an inbound read can end.
type readPath int

const (
	pathOK          readPath = iota // complete message
	pathEmpty                       // sender closes without data
	pathOversized                   // more than MaxMessageSize
	pathTimeout                     // sender stalls past ReadTimeout
	pathDeadlineErr                 // setting the read deadline fails
	pathReadErr                     // the read fails
	pathCloseErr                    // complete message, closing the stream fails
	pathPanic                       // complete message, the callback panics
	numReadPaths
)

// newPathStream returns a stream that ends on path p, and for pathTimeout the
// sender end of its pipe, which the caller closes once the handler returned.
func newPathStream(p readPath, from peer.ID, addr string) (*addrStream, net.Conn) {
	s := &addrStream{hardeningStream: hardeningStream{remote: from}, addr: testMultiaddr(addr)}
	payload := []byte("hello")
	switch p {
	case pathEmpty:
		payload = nil
	case pathOversized:
		payload = make([]byte, 64)
	case pathPanic:
		payload = []byte("panic")
	case pathDeadlineErr:
		s.deadlineErr = fmt.Errorf("deadline")
	case pathReadErr:
		s.readErr = fmt.Errorf("read")
	case pathCloseErr:
		s.closeErr = fmt.Errorf("close")
	}
	s.reader = bytes.NewReader(payload)
	if p == pathTimeout {
		r, w := net.Pipe()
		s.pipe = r
		return s, w
	}
	return s, nil
}

// requirePathOutcome checks the stream-side effects of a read that held a slot.
func requirePathOutcome(t *testing.T, p readPath, s *addrStream) {
	t.Helper()
	require.True(t, s.deadlineSet, "path %d did not start reading", p)
	switch p {
	case pathOK, pathEmpty, pathPanic:
		require.True(t, s.closed, "path %d", p)
		require.False(t, s.reset, "path %d", p)
	case pathCloseErr:
		require.True(t, s.closed, "path %d", p)
		require.True(t, s.reset, "path %d", p)
	default: // oversized, timeout, deadline and read errors
		require.True(t, s.reset, "path %d", p)
		require.False(t, s.closed, "path %d", p)
	}
}

// pathRecorder is a unicast callback that records what it was called with and
// panics on the "panic" payload.
type pathRecorder struct {
	calls, panics atomic.Int32
	mu            sync.Mutex
	payloads      map[string]int
}

func (r *pathRecorder) callback(_ context.Context, _ peer.AddrInfo, data []byte) error {
	r.calls.Add(1)
	r.mu.Lock()
	if r.payloads == nil {
		r.payloads = make(map[string]int)
	}
	r.payloads[string(data)]++
	r.mu.Unlock()
	if string(data) == "panic" {
		r.panics.Add(1)
		panic("callback panic")
	}
	return nil
}

func (r *pathRecorder) count(payload string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.payloads[payload]
}

// Every way a read ends gives back exactly the slots it took. Each path is
// first taken once on its own with its effects checked, then all of them run
// concurrently with the limits being hit, and every stream is checked against
// its path or its rejection.
func TestUnicastReadSlotsReleasedOnEveryPath(t *testing.T) {
	h, raw := newBudgetHost(t, UnicastConfig{
		ReadTimeout:        50 * time.Millisecond,
		MaxConcurrentReads: 24, MaxConcurrentReadsPerPeer: 3, MaxConcurrentReadsPerIP: 6,
		MaxConcurrentReadsPerSubnet: 10, MaxConcurrentReadsNoIP: 4,
		HandlerWorkers: 2, HandlerQueueSize: 4, HandlerQueuePerPeer: 4,
	})
	var rec pathRecorder
	require.NoError(t, h.AddUnicastPubSub("test", rec.callback))
	addrs := []string{
		"/ip4/203.0.113.1/tcp/1", "/ip4/203.0.113.2/tcp/1", "/ip6/::ffff:203.0.113.1/tcp/1",
		"/ip6/2001:db8::1/tcp/1", "/ip6/2001:db8::2/tcp/1", "",
		"/ip4/192.0.2.1/tcp/1/p2p/" + testRelayID + "/p2p-circuit",
	}

	t.Run("each path", func(t *testing.T) {
		for p := readPath(0); p < numReadPaths; p++ {
			before := h.UnicastStats()
			calls, panics := rec.calls.Load(), rec.panics.Load()
			s, w := newPathStream(p, "single", addrs[int(p)%len(addrs)])
			done := make(chan struct{})
			go func() { raw.handler(s); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatalf("path %d: handler did not return", p)
			}
			if w != nil {
				_ = w.Close()
			}
			requirePathOutcome(t, p, s)
			requireUnicastSlotsEmpty(t, h)
			waitUnicastHandlersIdle(t, h)
			after := h.UnicastStats()
			require.Equal(t, before.ReadRejected, after.ReadRejected, "path %d", p)
			wantTimeouts := uint64(0)
			if p == pathTimeout {
				wantTimeouts = 1
			}
			require.Equal(t, before.ReadTimeouts+wantTimeouts, after.ReadTimeouts, "path %d", p)
			wantCalls := int32(0)
			switch p {
			case pathOK, pathEmpty, pathCloseErr, pathPanic:
				wantCalls = 1
			}
			require.Equal(t, calls+wantCalls, rec.calls.Load(), "path %d", p)
			if p == pathPanic {
				require.Equal(t, panics+1, rec.panics.Load())
			}
		}
		require.Equal(t, 2, rec.count("hello")) // ok and close error
		require.Equal(t, 1, rec.count(""))
		require.Equal(t, 1, rec.count("panic"))
	})

	t.Run("concurrent", func(t *testing.T) {
		before := h.UnicastStats()
		calls := rec.calls.Load()
		const n = 480
		streams := make([]*addrStream, n)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < n; i++ {
			s, w := newPathStream(readPath(i)%numReadPaths, peer.ID(fmt.Sprintf("p%d", i%17)), addrs[i%len(addrs)])
			streams[i] = s
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				raw.handler(s)
				if w != nil {
					_ = w.Close()
				}
			}()
		}
		close(start)
		wg.Wait()
		waitUnicastHandlersIdle(t, h)
		requireUnicastSlotsEmpty(t, h)
		var rejected, timeouts, readOK int
		var taken [numReadPaths]int
		for i, s := range streams {
			p := readPath(i) % numReadPaths
			if !s.deadlineSet {
				// Rejected before reading: reset, never closed.
				require.True(t, s.reset)
				require.False(t, s.closed)
				rejected++
				continue
			}
			requirePathOutcome(t, p, s)
			taken[p]++
			switch p {
			case pathTimeout:
				timeouts++
			case pathOK, pathEmpty, pathCloseErr, pathPanic:
				readOK++
			}
		}
		after := h.UnicastStats()
		require.EqualValues(t, rejected, after.ReadRejected-before.ReadRejected)
		require.EqualValues(t, timeouts, after.ReadTimeouts-before.ReadTimeouts)
		// Every message read in full was either delivered or counted as dropped.
		require.EqualValues(t, readOK, int64(rec.calls.Load()-calls)+int64(after.HandlerDropped-before.HandlerDropped))
		require.NotZero(t, rejected)
		require.Zero(t, after.HandlerQueued)
		t.Logf("paths taken=%v rejected=%d stats=%+v", taken, rejected, after)
	})
}

type panickingStream struct{ addrStream }

func (s *panickingStream) SetReadDeadline(time.Time) error { panic("read path panic") }

// A panic on the read path still returns the read slot.
func TestUnicastReadSlotReleasedOnPanic(t *testing.T) {
	h, raw := newBudgetHost(t, UnicastConfig{})
	require.NoError(t, h.AddUnicastPubSub("test", func(context.Context, peer.AddrInfo, []byte) error { return nil }))
	s := &panickingStream{addrStream{hardeningStream: hardeningStream{remote: "p"}, addr: testMultiaddr("/ip4/203.0.113.9/tcp/1")}}
	require.PanicsWithValue(t, "read path panic", func() { raw.handler(s) })
	requireUnicastSlotsEmpty(t, h)
}

// requireReadSlotsEmpty checks that a slot table has nothing left.
func requireReadSlotsEmpty(t *testing.T, s *unicastReadSlots) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	require.Zero(t, s.active)
	require.Zero(t, s.noIP)
	require.Empty(t, s.byPeer)
	require.Empty(t, s.byIP)
	require.Empty(t, s.bySubnet)
	active, ip, subnet := s.readGauges()
	require.Zero(t, active+ip+subnet)
}

// Concurrent acquirers fill the global pool exactly, everything beyond it is
// rejected by the global limit, and every map drains to empty.
func TestUnicastReadSlotsConcurrentFill(t *testing.T) {
	cfg := UnicastConfig{MaxConcurrentReads: 32, MaxConcurrentReadsPerPeer: 4, MaxConcurrentReadsPerIP: 8, MaxConcurrentReadsPerSubnet: 12, MaxConcurrentReadsNoIP: 8}
	var s unicastReadSlots
	// Sources that fit every per-source limit together: 8 without an IP (the
	// no-IP limit), and 24 IPs in distinct subnets.
	source := func(round string, i int) unicastSource {
		switch {
		case i%4 == 3:
			return unicastSource{}
		case i%2 == 0:
			return unicastSourceOf(multiaddr.StringCast(fmt.Sprintf("/ip4/10.%d.%s.1/tcp/1", i, round)))
		}
		return unicastSourceOf(multiaddr.StringCast(fmt.Sprintf("/ip6/2001:db8:%x:%s::1/tcp/1", i, round)))
	}
	n := cfg.MaxConcurrentReads
	releases := make([]func(), n)
	reasons := make([]unicastReject, n)
	var acquired sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		acquired.Add(1)
		go func() {
			defer acquired.Done()
			<-start
			releases[i], reasons[i] = s.acquire(&cfg, peer.ID(fmt.Sprintf("fill-%d", i)), source("1", i))
		}()
	}
	close(start)
	acquired.Wait()
	for i, r := range reasons {
		require.Equal(t, rejectNone, r, "acquirer %d", i)
	}
	active, ip, subnet := s.readGauges()
	require.EqualValues(t, n, active)
	require.EqualValues(t, 24, ip)
	require.EqualValues(t, 24, subnet)

	// The pool is full: fresh peers on fresh sources are all refused by the
	// global limit and take nothing.
	over := make([]unicastReject, n)
	start = make(chan struct{})
	for i := 0; i < n; i++ {
		acquired.Add(1)
		go func() {
			defer acquired.Done()
			<-start
			var release func()
			release, over[i] = s.acquire(&cfg, peer.ID(fmt.Sprintf("over-%d", i)), source("2", i))
			if release != nil {
				release()
			}
		}()
	}
	close(start)
	acquired.Wait()
	for i, r := range over {
		require.Equal(t, rejectGlobal, r, "over %d", i)
	}
	require.EqualValues(t, n, s.rejected[rejectGlobal].Load())
	active2, ip2, subnet2 := s.readGauges()
	require.Equal(t, [3]int64{active, ip, subnet}, [3]int64{active2, ip2, subnet2})

	// Concurrent releases drain every map.
	start = make(chan struct{})
	for i := 0; i < n; i++ {
		acquired.Add(1)
		go func() {
			defer acquired.Done()
			<-start
			releases[i]()
		}()
	}
	close(start)
	acquired.Wait()
	requireReadSlotsEmpty(t, &s)
}

// Rounds of more acquirers than slots over random sources: within a round
// every slot is held until all acquirers are done, the accepted count matches
// the gauge, and a concurrent reader never sees buckets above active reads.
func TestUnicastReadSlotsConcurrentBounded(t *testing.T) {
	cfg := UnicastConfig{MaxConcurrentReads: 32, MaxConcurrentReadsPerPeer: 4, MaxConcurrentReadsPerIP: 8, MaxConcurrentReadsPerSubnet: 12, MaxConcurrentReadsNoIP: 8}
	var s unicastReadSlots
	var stop atomic.Bool
	var violations, samples atomic.Int64
	probe := make(chan struct{})
	go func() {
		defer close(probe)
		for !stop.Load() {
			active, ip, subnet := s.readGauges()
			if ip > active || subnet > active || active > int64(cfg.MaxConcurrentReads) {
				violations.Add(1)
			}
			samples.Add(1)
		}
	}()
	const workers, rounds = 64, 50
	var totalRejected int
	for round := 0; round < rounds; round++ {
		releases := make([]func(), workers)
		var acquired sync.WaitGroup
		start := make(chan struct{})
		for g := 0; g < workers; g++ {
			acquired.Add(1)
			go func() {
				defer acquired.Done()
				rng := rand.New(rand.NewSource(int64(round*workers + g)))
				var addr multiaddr.Multiaddr
				switch rng.Intn(4) {
				case 0:
					addr = multiaddr.StringCast(fmt.Sprintf("/ip6/2001:db8:%x:%x::1/tcp/1", rng.Intn(4), rng.Intn(1<<16)))
				case 1:
					addr = multiaddr.StringCast(fmt.Sprintf("/ip4/10.0.%d.%d/tcp/1", rng.Intn(4), rng.Intn(8)))
				case 2:
					addr = multiaddr.StringCast(fmt.Sprintf("/ip6/::ffff:10.0.%d.%d/tcp/1", rng.Intn(4), rng.Intn(8)))
				}
				<-start
				releases[g], _ = s.acquire(&cfg, peer.ID(fmt.Sprint(rng.Intn(24))), unicastSourceOf(addr))
			}()
		}
		close(start)
		acquired.Wait()
		accepted := 0
		for _, r := range releases {
			if r != nil {
				accepted++
			}
		}
		active, ip, _ := s.readGauges()
		require.EqualValues(t, accepted, active)
		require.LessOrEqual(t, accepted, cfg.MaxConcurrentReads)
		require.LessOrEqual(t, ip, active)
		totalRejected += workers - accepted
		var released sync.WaitGroup
		for _, r := range releases {
			if r != nil {
				released.Add(1)
				go func() { defer released.Done(); r() }()
			}
		}
		released.Wait()
		requireReadSlotsEmpty(t, &s)
	}
	stop.Store(true)
	<-probe
	require.Zero(t, violations.Load(), "gauge snapshot had buckets above active reads")
	require.NotZero(t, samples.Load())
	var byReason uint64
	for i := range s.rejected {
		byReason += s.rejected[i].Load()
	}
	require.EqualValues(t, totalRejected, byReason)
	require.NotZero(t, s.rejected[rejectGlobal].Load())
}

func TestUnicastGaugePacking(t *testing.T) {
	var s unicastReadSlots
	s.gauges.Store(packGauges(300, 200, 100))
	active, ip, subnet := s.readGauges()
	require.Equal(t, [3]int64{300, 200, 100}, [3]int64{active, ip, subnet})
	// Values beyond the field width saturate and keep their order.
	s.gauges.Store(packGauges(gaugeMax+5, gaugeMax+1, 7))
	active, ip, subnet = s.readGauges()
	require.Equal(t, [3]int64{gaugeMax, gaugeMax, 7}, [3]int64{active, ip, subnet})
}

// Callers that copy DefaultUnicastConfig and change one limit get a valid
// configuration whose derived limits follow the final values (real NewHost).
func TestUnicastConfigCopiedDefaults(t *testing.T) {
	small := DefaultUnicastConfig
	small.MaxConcurrentReads = 32
	h := newUnicastTestHost(t, "small", SecureIO(), WithUnicastConfig(small))
	require.Equal(t, 32, h.cfg.Unicast.MaxConcurrentReads)
	require.Equal(t, 16, h.cfg.Unicast.MaxConcurrentReadsPerIP)
	require.Equal(t, 16, h.cfg.Unicast.MaxConcurrentReadsNoIP)

	perIP := DefaultUnicastConfig
	perIP.MaxConcurrentReadsPerIP = 10
	h = newUnicastTestHost(t, "perip", SecureIO(), WithUnicastConfig(perIP))
	require.Equal(t, 10, h.cfg.Unicast.MaxConcurrentReadsPerIP)
	require.Equal(t, 10, h.cfg.Unicast.MaxConcurrentReadsNoIP)

	h = newUnicastTestHost(t, "default", SecureIO(), WithUnicastConfig(DefaultUnicastConfig))
	require.Equal(t, 64, h.cfg.Unicast.MaxConcurrentReadsPerIP)
	require.Equal(t, 64, h.cfg.Unicast.MaxConcurrentReadsNoIP)
}

func TestUnicastReadLimitDefaults(t *testing.T) {
	d := UnicastConfig{}.withDefaults(0)
	require.Equal(t, 64, d.MaxConcurrentReadsPerIP)
	require.Equal(t, 64, d.MaxConcurrentReadsNoIP)
	require.Zero(t, d.MaxConcurrentReadsPerSubnet)
	require.Equal(t, DefaultUnicastConfig.MaxConcurrentReads, d.MaxConcurrentReads)
	require.Equal(t, DefaultUnicastConfig.MaxConcurrentReadsPerPeer, d.MaxConcurrentReadsPerPeer)
	// The per-IP limit follows the pool size and never drops below one peer.
	require.Equal(t, 256, UnicastConfig{MaxConcurrentReads: 1024}.withDefaults(0).MaxConcurrentReadsPerIP)
	require.Equal(t, 16, UnicastConfig{MaxConcurrentReads: 32}.withDefaults(0).MaxConcurrentReadsPerIP)
	c := UnicastConfig{MaxConcurrentReadsPerIP: 10}.withDefaults(0)
	require.Equal(t, 10, c.MaxConcurrentReadsNoIP)
	require.NoError(t, c.validate(0))
}

// --- real hosts ---

// openStalledStream opens a unicast stream from one host to another and
// sends part of a message, so the receiver holds a read slot for it.
func openStalledStream(t *testing.T, from, to *Host, topic string) network.Stream {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := from.host.NewStream(ctx, to.host.ID(), protocol.ID(topic))
	require.NoError(t, err)
	_, err = s.Write([]byte("partial"))
	require.NoError(t, err)
	return s
}

// secondLocalIPv4 returns a local IPv4 address other than 127.0.0.1 that a
// host can listen on and dial from.
func secondLocalIPv4(t *testing.T) string {
	t.Helper()
	ifaces, err := net.Interfaces()
	require.NoError(t, err)
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil && !ipn.IP.IsLinkLocalUnicast() {
				return ipn.IP.String()
			}
		}
	}
	if l, err := net.Listen("tcp4", "127.0.0.2:0"); err == nil {
		_ = l.Close()
		return "127.0.0.2"
	}
	t.Skip("no second local IPv4 address")
	return ""
}

func tcpPort(t *testing.T, h *Host) string {
	t.Helper()
	for _, a := range h.host.Network().ListenAddresses() {
		if port, err := a.ValueForProtocol(multiaddr.P_TCP); err == nil {
			return port
		}
	}
	t.Fatal("no tcp listen address")
	return ""
}

func resetAll(streams []network.Stream) {
	for _, s := range streams {
		_ = s.Reset()
	}
}

// Through real hosts: peers with distinct IDs on 127.0.0.1 cannot read more
// than the per-IP limit at once, while a peer on another IP still gets a slot
// and its message is delivered.
func TestUnicastPerIPLimitRealHosts(t *testing.T) {
	otherIP := secondLocalIPv4(t)
	ucfg := UnicastConfig{MaxConcurrentReads: 32, MaxConcurrentReadsPerPeer: 4, MaxConcurrentReadsPerIP: 8, ReadTimeout: time.Minute}
	recv := newUnicastTestHost(t, "recv", SecureIO(), HostName("0.0.0.0"), WithUnicastConfig(ucfg))
	got := make(chan peer.ID, 4)
	require.NoError(t, recv.AddUnicastPubSub("ip", func(_ context.Context, from peer.AddrInfo, _ []byte) error {
		got <- from.ID
		return nil
	}))
	loopback := peer.AddrInfo{ID: recv.host.ID(), Addrs: []multiaddr.Multiaddr{
		multiaddr.StringCast("/ip4/127.0.0.1/tcp/" + tcpPort(t, recv))}}
	var stalled []network.Stream
	t.Cleanup(func() { resetAll(stalled) })
	senders := make([]*Host, 3)
	for i := range senders {
		senders[i] = newUnicastTestHost(t, fmt.Sprintf("sybil-%d", i), SecureIO())
		require.NoError(t, senders[i].Connect(context.Background(), loopback))
	}
	for i := 0; i < 2; i++ {
		for j := 0; j < ucfg.MaxConcurrentReadsPerPeer; j++ {
			stalled = append(stalled, openStalledStream(t, senders[i], recv, "ip"))
		}
	}
	require.Eventually(t, func() bool { return recv.UnicastStats().ReadsActive == 8 }, 5*time.Second, time.Millisecond)
	require.EqualValues(t, 1, recv.UnicastStats().IPBuckets)
	// A third peer ID on the same IP is refused although it holds no slot.
	stalled = append(stalled, openStalledStream(t, senders[2], recv, "ip"))
	require.Eventually(t, func() bool { return recv.UnicastStats().ReadRejectedIP == 1 }, 5*time.Second, time.Millisecond)
	require.EqualValues(t, 8, recv.UnicastStats().ReadsActive)

	// A peer on another IP is served.
	other := newUnicastTestHost(t, "other", SecureIO(), HostName(otherIP))
	direct := peer.AddrInfo{ID: recv.host.ID(), Addrs: []multiaddr.Multiaddr{
		multiaddr.StringCast(fmt.Sprintf("/ip4/%s/tcp/%s", otherIP, tcpPort(t, recv)))}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, other.Connect(ctx, direct))
	conns := recv.host.Network().ConnsToPeer(other.host.ID())
	require.NotEmpty(t, conns)
	src := unicastSourceOf(conns[0].RemoteMultiaddr())
	require.True(t, src.hasIP())
	require.NotEqual(t, netip.MustParsePrefix("127.0.0.1/32"), src.ip, "second sender must use another source IP")
	require.NoError(t, other.Unicast(ctx, direct, "ip", []byte("hello")))
	select {
	case from := <-got:
		require.Equal(t, other.host.ID(), from)
	case <-time.After(5 * time.Second):
		t.Fatal("message from another IP was not delivered")
	}
	stats := recv.UnicastStats()
	require.EqualValues(t, 1, stats.ReadRejected)
	require.EqualValues(t, 1, stats.ReadRejectedIP)

	// Resets give every slot back.
	resetAll(stalled)
	require.Eventually(t, func() bool { return recv.UnicastStats().ReadsActive == 0 }, 5*time.Second, time.Millisecond)
	requireUnicastSlotsEmpty(t, recv)
}

// Through real hosts: a burst of streams that never finish ends in read
// timeouts and leaves no slot or bucket behind; the same holds when the
// receiver is closed while streams are being read.
func TestUnicastReadSlotsReleasedRealHosts(t *testing.T) {
	t.Run("timeouts", func(t *testing.T) {
		recv := newUnicastTestHost(t, "recv", SecureIO(), WithUnicastConfig(UnicastConfig{ReadTimeout: 200 * time.Millisecond}))
		require.NoError(t, recv.AddUnicastPubSub("slow", func(context.Context, peer.AddrInfo, []byte) error { return nil }))
		var stalled []network.Stream
		t.Cleanup(func() { resetAll(stalled) })
		for i := 0; i < 3; i++ {
			s := newUnicastTestHost(t, fmt.Sprintf("s%d", i), SecureIO())
			connectUnicastTestHosts(t, s, recv)
			for j := 0; j < 5; j++ {
				stalled = append(stalled, openStalledStream(t, s, recv, "slow"))
			}
		}
		require.Eventually(t, func() bool { return recv.UnicastStats().ReadTimeouts == 15 }, 10*time.Second, time.Millisecond)
		require.Eventually(t, func() bool { return recv.UnicastStats().ReadsActive == 0 }, 5*time.Second, time.Millisecond)
		requireUnicastSlotsEmpty(t, recv)
		require.Zero(t, recv.UnicastStats().ReadRejected)
	})
	t.Run("close", func(t *testing.T) {
		recv := newUnicastTestHost(t, "recv", SecureIO())
		require.NoError(t, recv.AddUnicastPubSub("slow", func(context.Context, peer.AddrInfo, []byte) error { return nil }))
		var stalled []network.Stream
		t.Cleanup(func() { resetAll(stalled) })
		for i := 0; i < 2; i++ {
			s := newUnicastTestHost(t, fmt.Sprintf("s%d", i), SecureIO())
			connectUnicastTestHosts(t, s, recv)
			for j := 0; j < 4; j++ {
				stalled = append(stalled, openStalledStream(t, s, recv, "slow"))
			}
		}
		require.Eventually(t, func() bool { return recv.UnicastStats().ReadsActive == 8 }, 5*time.Second, time.Millisecond)
		require.NoError(t, recv.Close())
		require.Eventually(t, func() bool { return recv.UnicastStats().ReadsActive == 0 }, 5*time.Second, time.Millisecond)
		requireUnicastSlotsEmpty(t, recv)
	})
}

// With default limits, a normal mixed workload from several peers on one IP
// is delivered in full and nothing is rejected.
func TestUnicastDefaultsMixedWorkload(t *testing.T) {
	recv := newUnicastTestHost(t, "recv", SecureIO())
	require.Equal(t, 64, recv.cfg.Unicast.MaxConcurrentReadsPerIP)
	require.Zero(t, recv.cfg.Unicast.MaxConcurrentReadsPerSubnet)
	var delivered atomic.Int32
	require.NoError(t, recv.AddUnicastPubSub("mixed", func(context.Context, peer.AddrInfo, []byte) error {
		delivered.Add(1)
		return nil
	}))
	// At most 12 sends of one peer and 48 of the IP are in flight, within the
	// default per-peer (16) and per-IP (64) limits.
	const senders, perSender = 4, 12
	sizes := []int{16, 4 << 10, 128 << 10, 1 << 20}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	errs := make(chan error, senders*perSender)
	for i := 0; i < senders; i++ {
		s := newUnicastTestHost(t, fmt.Sprintf("s%d", i), SecureIO())
		connectUnicastTestHosts(t, s, recv)
		for j := 0; j < perSender; j++ {
			wg.Add(1)
			go func(size int) {
				defer wg.Done()
				errs <- s.Unicast(ctx, recv.Info(), "mixed", make([]byte, size))
			}(sizes[j%len(sizes)])
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool { return delivered.Load() == senders*perSender }, 10*time.Second, time.Millisecond)
	stats := recv.UnicastStats()
	require.Zero(t, stats.ReadRejected)
	require.Zero(t, stats.HandlerDropped)
	require.Zero(t, stats.ReadTimeouts)
	require.Eventually(t, func() bool { return recv.UnicastStats().ReadsActive == 0 }, 5*time.Second, time.Millisecond)
	requireUnicastSlotsEmpty(t, recv)
}
