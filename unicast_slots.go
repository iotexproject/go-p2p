package p2p

import (
	"net/netip"
	"sync"
	"sync/atomic"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"
)

// Prefix lengths of the source buckets of inbound unicast reads. One IPv4
// address or one IPv6 /64 (what one host or one customer usually gets) is one
// "IP"; an IPv4 /24 or an IPv6 /48 is one "subnet".
const (
	unicastIPv4Bits       = 32
	unicastIPv6Bits       = 64
	unicastIPv4SubnetBits = 24
	unicastIPv6SubnetBits = 48
)

// unicastSource is the network source of an inbound stream. ip and subnet are
// the masked prefixes of the remote address; both are the zero Prefix when the
// stream has no usable IP (relayed or unparsable address).
type unicastSource struct {
	ip, subnet netip.Prefix
}

func (s unicastSource) hasIP() bool { return s.ip.IsValid() }

// unicastSourceOf derives the source buckets from the remote multiaddr of a
// connection. Equivalent encodings map to the same key: an IPv4-mapped IPv6
// address counts as the IPv4 address, zones are dropped and host bits below
// the prefix length are cleared. A relayed connection has the relay's address
// in its multiaddr, so it is never attributed to that IP.
func unicastSourceOf(addr multiaddr.Multiaddr) unicastSource {
	if addr == nil {
		return unicastSource{}
	}
	var (
		ip    netip.Addr
		found bool
	)
	for _, c := range addr {
		switch c.Protocol().Code {
		case multiaddr.P_CIRCUIT:
			return unicastSource{}
		case multiaddr.P_IP4, multiaddr.P_IP6:
			if found {
				continue
			}
			a, ok := netip.AddrFromSlice(c.RawValue())
			if !ok {
				return unicastSource{}
			}
			ip, found = a, true
		}
	}
	if !found {
		return unicastSource{}
	}
	ip = ip.Unmap().WithZone("")
	ipBits, subnetBits := unicastIPv4Bits, unicastIPv4SubnetBits
	if ip.Is6() {
		ipBits, subnetBits = unicastIPv6Bits, unicastIPv6SubnetBits
	}
	// Prefix only fails for an out-of-range length, which cannot happen here.
	p, _ := ip.Prefix(ipBits)
	s, _ := ip.Prefix(subnetBits)
	return unicastSource{ip: p, subnet: s}
}

// unicastReject is the limit that made an inbound stream lose its read slot.
type unicastReject int

const (
	rejectNone unicastReject = iota
	rejectGlobal
	rejectPeer
	rejectIP
	rejectSubnet
	rejectNoIP
	numUnicastRejects
)

func (r unicastReject) String() string {
	switch r {
	case rejectGlobal:
		return "global"
	case rejectPeer:
		return "peer"
	case rejectIP:
		return "ip"
	case rejectSubnet:
		return "subnet"
	case rejectNoIP:
		return "no-ip"
	}
	return "none"
}

// unicastReadSlots counts the inbound streams being read. A stream holds one
// slot in the global pool, one in its peer's bucket and one in its IP bucket
// (or the shared no-IP bucket) and, when the subnet limit is enabled, one in
// its subnet bucket. A bucket exists only while it holds a slot, so every map
// has at most MaxConcurrentReads entries whatever the number of peer IDs or
// addresses the remote side uses.
//
// The counts are mirrored in atomics so that stats never take the lock.
type unicastReadSlots struct {
	mu       sync.Mutex
	active   int
	byPeer   map[peer.ID]int
	byIP     map[netip.Prefix]int
	bySubnet map[netip.Prefix]int
	noIP     int

	// gauges holds active, IP bucket and subnet bucket counts packed in one
	// word, so that a reader sees all three from the same moment.
	gauges   atomic.Uint64
	rejected [numUnicastRejects]atomic.Uint64
	timeouts atomic.Uint64
}

// Each packed gauge has gaugeBits bits and saturates at gaugeMax. Saturation
// keeps the order between them (buckets <= active), and gaugeMax is far above
// any practical MaxConcurrentReads, since each read may buffer a whole message.
const (
	gaugeBits = 21
	gaugeMax  = 1<<gaugeBits - 1
)

func packGauges(active, ipBuckets, subnetBuckets int) uint64 {
	sat := func(v int) uint64 { return uint64(min(max(v, 0), gaugeMax)) }
	return sat(active) | sat(ipBuckets)<<gaugeBits | sat(subnetBuckets)<<(2*gaugeBits)
}

// readGauges returns the active reads and the IP and subnet bucket counts as
// one consistent snapshot.
func (s *unicastReadSlots) readGauges() (active, ipBuckets, subnetBuckets int64) {
	g := s.gauges.Load()
	return int64(g & gaugeMax), int64(g >> gaugeBits & gaugeMax), int64(g >> (2 * gaugeBits) & gaugeMax)
}

// acquire takes a slot at every level or none. The returned release gives
// them back and must be called exactly once.
func (s *unicastReadSlots) acquire(cfg *UnicastConfig, p peer.ID, src unicastSource) (func(), unicastReject) {
	s.mu.Lock()
	defer s.mu.Unlock()
	reason := s.checkLocked(cfg, p, src)
	if reason != rejectNone {
		s.rejected[reason].Add(1)
		return nil, reason
	}
	if s.byPeer == nil {
		s.byPeer = make(map[peer.ID]int)
		s.byIP = make(map[netip.Prefix]int)
		s.bySubnet = make(map[netip.Prefix]int)
	}
	s.active++
	s.byPeer[p]++
	if src.hasIP() {
		s.byIP[src.ip]++
		if cfg.MaxConcurrentReadsPerSubnet > 0 {
			s.bySubnet[src.subnet]++
		}
	} else {
		s.noIP++
	}
	s.publishLocked()
	// The subnet decision is kept so that a release matches its acquire.
	subnet := src.hasIP() && cfg.MaxConcurrentReadsPerSubnet > 0
	return func() { s.release(p, src, subnet) }, rejectNone
}

func (s *unicastReadSlots) checkLocked(cfg *UnicastConfig, p peer.ID, src unicastSource) unicastReject {
	switch {
	case s.active >= cfg.MaxConcurrentReads:
		return rejectGlobal
	case s.byPeer[p] >= cfg.MaxConcurrentReadsPerPeer:
		return rejectPeer
	case !src.hasIP():
		if s.noIP >= cfg.MaxConcurrentReadsNoIP {
			return rejectNoIP
		}
	case s.byIP[src.ip] >= cfg.MaxConcurrentReadsPerIP:
		return rejectIP
	case cfg.MaxConcurrentReadsPerSubnet > 0 && s.bySubnet[src.subnet] >= cfg.MaxConcurrentReadsPerSubnet:
		return rejectSubnet
	}
	return rejectNone
}

func (s *unicastReadSlots) release(p peer.ID, src unicastSource, subnet bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active--
	decrement(s.byPeer, p)
	if src.hasIP() {
		decrement(s.byIP, src.ip)
		if subnet {
			decrement(s.bySubnet, src.subnet)
		}
	} else {
		s.noIP--
	}
	s.publishLocked()
}

func (s *unicastReadSlots) publishLocked() {
	s.gauges.Store(packGauges(s.active, len(s.byIP), len(s.bySubnet)))
}

// decrement lowers a bucket and removes it when it reaches zero.
func decrement[K comparable](m map[K]int, k K) {
	if n := m[k] - 1; n <= 0 {
		delete(m, k)
	} else {
		m[k] = n
	}
}
