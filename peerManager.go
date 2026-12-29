package p2p

import (
	"context"
	"errors"
	"math/rand"
	"sync"
	"time"

	core "github.com/libp2p/go-libp2p/core"
	"github.com/libp2p/go-libp2p/core/connmgr"
	"github.com/libp2p/go-libp2p/core/control"
	"github.com/libp2p/go-libp2p/core/discovery"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/discovery/routing"
	"github.com/multiformats/go-multiaddr"
	"go.uber.org/zap"
)

var (
	errNoDiscoverer = errors.New("discoverer isn't set")
	errNoPeers      = errors.New("no peers are found")
)

const _connectRetry = 5

type peerManagerOpt func(cfg *peerManager)

func withMaxPeers(num int) peerManagerOpt {
	return func(pm *peerManager) {
		pm.maxPeers = num
	}
}

func withBlacklistTolerance(num int) peerManagerOpt {
	return func(pm *peerManager) {
		pm.blacklistTolerance = num
	}
}

func withBlacklistTimeout(t time.Duration) peerManagerOpt {
	return func(pm *peerManager) {
		pm.blacklistTimeout = t
	}
}

func withMaxBlacklistEntries(n int) peerManagerOpt {
	return func(pm *peerManager) {
		if n > 0 {
			pm.maxBlacklistEntries = n
		}
	}
}

func withAdvertiseInterval(t time.Duration) peerManagerOpt {
	return func(pm *peerManager) {
		pm.advertiseInterval = t
	}
}

type blockEntry struct {
	count     int
	expiresAt time.Time
}

const defaultMaxBlacklistEntries = 8192

type peerManager struct {
	routing        *routing.RoutingDiscovery
	host           core.Host
	ns             string
	maxPeers       int // unlimited peers when maxPeers = 0
	mutex          sync.RWMutex
	bootstrap      map[core.PeerID]bool
	blacklist      map[peer.ID]blockEntry
	blacklistMutex sync.RWMutex
	advertiseQueue chan string
	findPeersQueue chan int

	blacklistTolerance  int
	blacklistTimeout    time.Duration
	advertiseInterval   time.Duration
	maxBlacklistEntries int

	once sync.Once
}

func newPeerManager(host core.Host, routing *routing.RoutingDiscovery, ns string, opts ...peerManagerOpt) *peerManager {
	rand.Seed(time.Now().UnixNano())
	pm := &peerManager{
		host:              host,
		routing:           routing,
		ns:                ns,
		bootstrap:         make(map[peer.ID]bool),
		blacklist:         make(map[peer.ID]blockEntry),
		advertiseInterval: 3 * time.Hour, // DHT provider record is republished every 3hrs by default

		maxBlacklistEntries: defaultMaxBlacklistEntries,
	}
	for _, opt := range opts {
		opt(pm)
	}
	return pm
}

func (pm *peerManager) JoinOverlay() {
	pm.once.Do(func() {
		pm.advertiseQueue = make(chan string, 1)
		ticker := time.NewTicker(pm.advertiseInterval)
		go func(pm *peerManager) {
			for {
				select {
				case ns := <-pm.advertiseQueue:
					_, err := pm.routing.Advertise(context.Background(), ns)
					if err != nil {
						Logger().Error("error when advertising.", zap.Error(err))
					}
				case <-ticker.C:
					_, err := pm.routing.Advertise(context.Background(), pm.ns)
					if err != nil {
						Logger().Error("error when advertising.", zap.Error(err))
					}
				}
			}
		}(pm)

		pm.findPeersQueue = make(chan int, 1)
		go func(pm *peerManager) {
			for limit := range pm.findPeersQueue {
				if err := pm.connectPeers(context.Background(), limit); err != nil {
					Logger().Error("error when finding peers", zap.Error(err))
				}
			}
		}(pm)
	})
}

func (pm *peerManager) Advertise() error {
	if pm.advertiseQueue == nil {
		return errors.New("the host doesn't join the overlay")
	}
	select {
	case pm.advertiseQueue <- pm.ns:
	default:
	}
	return nil
}

func (pm *peerManager) AddBootstrap(ids ...core.PeerID) {
	pm.mutex.Lock()
	defer pm.mutex.Unlock()
	for _, id := range ids {
		pm.bootstrap[id] = true
	}
}

func (pm *peerManager) ConnectPeers() error {
	if pm.findPeersQueue == nil {
		return errors.New("the host doesn't join the overlay")
	}
	select {
	case pm.findPeersQueue <- pm.peerLimit():
	default:
	}
	return nil
}

func (pm *peerManager) connectPeers(ctx context.Context, limit int) error {
	// skip connecting when 80% peers are connected
	if len(pm.host.Network().Conns()) >= pm.threshold() {
		return nil
	}
	if pm.routing == nil {
		panic(errNoDiscoverer)
	}
	for retries := 0; retries < _connectRetry; retries++ {
		reachLimit, err := pm.findPeers(ctx, limit)
		if err != nil {
			return err
		}
		// directly return when peers are found
		if pm.hasPeers() {
			return nil
		}
		// err when no more peers can be found and discovery limit isn't reached
		if !reachLimit {
			break
		}
		// try to find peers by increasing peerlimit in the next round
		limit += limit
	}
	return errNoPeers
}

func (pm *peerManager) findPeers(ctx context.Context, limit int) (bool, error) {
	peerChan, err := pm.routing.FindPeers(ctx, pm.ns, discovery.Limit(limit))
	if err != nil {
		return false, err
	}
	cnt := 0
	for peer := range peerChan {
		cnt++
		if peer.ID == pm.host.ID() || pm.blocked(peer.ID) {
			continue
		}
		pm.host.Connect(ctx, peer)
	}
	return cnt == limit, nil
}

func (pm *peerManager) hasPeers() bool {
	pm.mutex.RLock()
	defer pm.mutex.RUnlock()
	for _, conn := range pm.host.Network().Conns() {
		if !pm.bootstrap[conn.RemotePeer()] {
			return true
		}
	}
	return false
}

func (pm *peerManager) DisconnectPeer(pr peer.ID) error {
	return pm.host.Network().ClosePeer(pr)
}

// admitBlacklistEntryLocked makes room for a new entry while preserving active blocks
// when the incoming entry is below the threshold.
func (pm *peerManager) admitBlacklistEntryLocked(now time.Time, active bool) bool {
	if len(pm.blacklist) < pm.maxBlacklistEntries {
		return true
	}
	for id, entry := range pm.blacklist {
		if !entry.expiresAt.IsZero() && !now.Before(entry.expiresAt) {
			delete(pm.blacklist, id)
		}
	}
	if len(pm.blacklist) < pm.maxBlacklistEntries {
		return true
	}
	var oldestID peer.ID
	var oldest blockEntry
	found := false
	for id, entry := range pm.blacklist {
		below := entry.count < pm.blacklistTolerance
		if !active && !below {
			continue
		}
		oldestBelow := oldest.count < pm.blacklistTolerance
		if !found || (below && !oldestBelow) || (below == oldestBelow &&
			(entry.expiresAt.Before(oldest.expiresAt) || (entry.expiresAt.Equal(oldest.expiresAt) && id < oldestID))) {
			oldestID, oldest, found = id, entry, true
		}
	}
	if found {
		delete(pm.blacklist, oldestID)
	}
	return found
}

func (pm *peerManager) isBootstrap(pr peer.ID) bool {
	pm.mutex.RLock()
	defer pm.mutex.RUnlock()
	return pm.bootstrap[pr]
}

// TryBlockPeer records a failure attributable to the peer and blocks it once
// the count reaches the tolerance. Bootstrap peers are never blocked this way;
// an explicit BlockPeer still applies to them.
func (pm *peerManager) TryBlockPeer(pr peer.ID) {
	if pm.isBootstrap(pr) {
		return
	}
	now := time.Now()
	pm.blacklistMutex.Lock()
	count := 1
	if entry, exist := pm.blacklist[pr]; exist && (entry.expiresAt.IsZero() || now.Before(entry.expiresAt)) {
		if entry.count >= pm.blacklistTolerance {
			pm.blacklistMutex.Unlock()
			return
		}
		count = entry.count + 1
	} else {
		delete(pm.blacklist, pr)
		if !pm.admitBlacklistEntryLocked(now, 1 >= pm.blacklistTolerance) {
			pm.blacklistMutex.Unlock()
			return
		}
	}
	var exp time.Time
	if pm.blacklistTimeout > 0 {
		exp = now.Add(pm.blacklistTimeout)
	}
	pm.blacklist[pr] = blockEntry{count: count, expiresAt: exp}
	pm.blacklistMutex.Unlock()
	if count >= pm.blacklistTolerance && pm.host != nil {
		_ = pm.host.Network().ClosePeer(pr)
	}
}

// ClearFailures forgets the failures recorded for a peer that has not reached
// the block threshold. An active block is kept.
func (pm *peerManager) ClearFailures(pr peer.ID) {
	pm.blacklistMutex.RLock()
	entry, exist := pm.blacklist[pr]
	pm.blacklistMutex.RUnlock()
	if !exist || entry.count >= pm.blacklistTolerance {
		return
	}
	pm.blacklistMutex.Lock()
	if entry, exist := pm.blacklist[pr]; exist && entry.count < pm.blacklistTolerance {
		delete(pm.blacklist, pr)
	}
	pm.blacklistMutex.Unlock()
}

func (pm *peerManager) BlockPeer(pr peer.ID) {
	now := time.Now()
	pm.blacklistMutex.Lock()
	if _, exist := pm.blacklist[pr]; !exist {
		pm.admitBlacklistEntryLocked(now, true)
	}
	var exp time.Time
	if pm.blacklistTimeout > 0 {
		exp = now.Add(pm.blacklistTimeout)
	}
	pm.blacklist[pr] = blockEntry{count: pm.blacklistTolerance, expiresAt: exp}
	pm.blacklistMutex.Unlock()
	if pm.host != nil {
		_ = pm.host.Network().ClosePeer(pr)
	}
}

func (pm *peerManager) ClearBlockList() {
	pm.blacklistMutex.Lock()
	defer pm.blacklistMutex.Unlock()
	clear(pm.blacklist)
}

// Blocked reports whether a peer has reached the block threshold without
// extending its expiration timestamp.
func (pm *peerManager) Blocked(pr peer.ID) bool {
	return pm.blocked(pr)
}

func (pm *peerManager) blocked(pr peer.ID) bool {
	now := time.Now()
	pm.blacklistMutex.RLock()
	entry, exist := pm.blacklist[pr]
	pm.blacklistMutex.RUnlock()
	if !exist {
		return false
	}
	if !entry.expiresAt.IsZero() && !now.Before(entry.expiresAt) {
		return false
	}
	return entry.count >= pm.blacklistTolerance
}

type peerConnectionGater struct {
	pm *peerManager
}

var _ connmgr.ConnectionGater = (*peerConnectionGater)(nil)

func (g *peerConnectionGater) InterceptPeerDial(p peer.ID) bool {
	return !g.pm.Blocked(p)
}

func (g *peerConnectionGater) InterceptAddrDial(p peer.ID, _ multiaddr.Multiaddr) bool {
	return !g.pm.Blocked(p)
}

func (g *peerConnectionGater) InterceptAccept(network.ConnMultiaddrs) bool {
	return true
}

func (g *peerConnectionGater) InterceptSecured(_ network.Direction, p peer.ID, _ network.ConnMultiaddrs) bool {
	return !g.pm.Blocked(p)
}

func (g *peerConnectionGater) InterceptUpgraded(conn network.Conn) (bool, control.DisconnectReason) {
	return !g.pm.Blocked(conn.RemotePeer()), 0
}

// ConnectedPeers returns the connected, non-blocked peers, excluding the
// bootstrap nodes configured through AddBootstrap.
func (pm *peerManager) ConnectedPeers() []peer.AddrInfo {
	peers, _ := pm.splitConnectedPeers(false)
	return peers
}

// ConnectedPeersOrBootstrap behaves exactly like ConnectedPeers while at least
// one non-bootstrap, non-blocked peer is connected. Only when there is none does it return
// the connected, non-blocked bootstrap nodes instead, so that a node which has
// not discovered any other peer yet can still use its bootnodes (e.g. to sync
// blocks). The fallback set comes solely from the locally configured bootstrap
// list.
func (pm *peerManager) ConnectedPeersOrBootstrap() []peer.AddrInfo {
	peers, bootstrap := pm.splitConnectedPeers(true)
	if len(peers) > 0 {
		return peers
	}
	return bootstrap
}

// splitConnectedPeers returns the connected, non-blocked peers split into
// non-bootstrap and bootstrap peers. Bootstrap peers are only collected when
// withBootstrap is set, so ConnectedPeers does no extra work for them.
func (pm *peerManager) splitConnectedPeers(withBootstrap bool) (peers, bootstrap []peer.AddrInfo) {
	peers = make([]core.PeerAddrInfo, 0)
	bootstrap = make([]core.PeerAddrInfo, 0)
	conns := pm.host.Network().Conns()
	// There might be multiple connections for one peerID,
	// but only a random one is added into the result
	connSet := make(map[peer.ID]bool, len(conns))
	pm.mutex.RLock()
	defer pm.mutex.RUnlock()
	for _, conn := range conns {
		remoteID := conn.RemotePeer()
		if connSet[remoteID] {
			continue
		}
		if pm.blocked(remoteID) {
			continue
		}
		isBootstrap := pm.bootstrap[remoteID]
		if isBootstrap && !withBootstrap {
			continue
		}
		info := peer.AddrInfo{
			ID:    remoteID,
			Addrs: []multiaddr.Multiaddr{conn.RemoteMultiaddr()},
		}
		if isBootstrap {
			bootstrap = append(bootstrap, info)
		} else {
			peers = append(peers, info)
		}
		connSet[remoteID] = true
	}
	return peers, bootstrap
}

// skip connecting when 80% peers are connected
func (pm *peerManager) threshold() int {
	return pm.maxPeers * 8 / 10
}

func (pm *peerManager) peerLimit() int {
	if pm.maxPeers == 0 {
		return 0 // unlimited peers
	}
	pm.blacklistMutex.RLock()
	now := time.Now()
	blockedCount := 0
	for _, entry := range pm.blacklist {
		if entry.count >= pm.blacklistTolerance && (entry.expiresAt.IsZero() || now.Before(entry.expiresAt)) {
			blockedCount++
		}
	}
	pm.blacklistMutex.RUnlock()
	return pm.maxPeers*12/10 + blockedCount
}
