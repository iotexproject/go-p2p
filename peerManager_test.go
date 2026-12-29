package p2p

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
)

func peerIDs(infos []peer.AddrInfo) []peer.ID {
	ids := make([]peer.ID, 0, len(infos))
	for _, info := range infos {
		ids = append(ids, info.ID)
	}
	return ids
}

func disconnectAndWait(t *testing.T, a, b *Host) {
	t.Helper()
	require.NoError(t, a.host.Network().ClosePeer(b.Info().ID))
	require.Eventually(t, func() bool {
		return len(a.host.Network().ConnsToPeer(b.Info().ID)) == 0
	}, 5*time.Second, 10*time.Millisecond)
}

func TestConnectedPeersBootstrapFallback(t *testing.T) {
	// newFixture returns a host "a" with bootnode "boot" registered as bootstrap
	// and two ordinary peers p1 and p2. No connection is established yet.
	newFixture := func(t *testing.T) (a, boot, p1, p2 *Host) {
		a = newUnicastTestHost(t, "a", SecureIO())
		boot = newUnicastTestHost(t, "boot", SecureIO())
		p1 = newUnicastTestHost(t, "p1", SecureIO())
		p2 = newUnicastTestHost(t, "p2", SecureIO())
		a.peerManager.AddBootstrap(boot.Info().ID)
		return
	}

	t.Run("no connections", func(t *testing.T) {
		a, _, _, _ := newFixture(t)
		require.Empty(t, a.ConnectedPeers())
		require.Empty(t, a.ConnectedPeersOrBootstrap())
	})

	t.Run("only bootstrap connected falls back to bootstrap", func(t *testing.T) {
		a, boot, _, _ := newFixture(t)
		connectUnicastTestHosts(t, a, boot)
		// the default view still hides bootnodes
		require.Empty(t, a.ConnectedPeers())
		got := a.ConnectedPeersOrBootstrap()
		require.Equal(t, []peer.ID{boot.Info().ID}, peerIDs(got))
		require.Len(t, got[0].Addrs, 1)
	})

	t.Run("non-bootstrap peers present: result unchanged and excludes bootstrap", func(t *testing.T) {
		a, boot, p1, p2 := newFixture(t)
		connectUnicastTestHosts(t, a, boot)
		connectUnicastTestHosts(t, a, p1)
		connectUnicastTestHosts(t, a, p2)
		want := []peer.ID{p1.Info().ID, p2.Info().ID}
		require.ElementsMatch(t, want, peerIDs(a.ConnectedPeers()))
		require.ElementsMatch(t, want, peerIDs(a.ConnectedPeersOrBootstrap()))
	})

	t.Run("bootstrap disconnected is no longer returned", func(t *testing.T) {
		a, boot, _, _ := newFixture(t)
		connectUnicastTestHosts(t, a, boot)
		require.Len(t, a.ConnectedPeersOrBootstrap(), 1)
		disconnectAndWait(t, a, boot)
		require.Empty(t, a.ConnectedPeersOrBootstrap())
		require.Empty(t, a.ConnectedPeers())
	})

	t.Run("fallback ends once a non-bootstrap peer connects and resumes after it leaves", func(t *testing.T) {
		a, boot, p1, _ := newFixture(t)
		connectUnicastTestHosts(t, a, boot)
		require.Equal(t, []peer.ID{boot.Info().ID}, peerIDs(a.ConnectedPeersOrBootstrap()))
		connectUnicastTestHosts(t, a, p1)
		require.Equal(t, []peer.ID{p1.Info().ID}, peerIDs(a.ConnectedPeersOrBootstrap()))
		disconnectAndWait(t, a, p1)
		require.Equal(t, []peer.ID{boot.Info().ID}, peerIDs(a.ConnectedPeersOrBootstrap()))
	})

	t.Run("blocked bootstrap is not returned while still connected", func(t *testing.T) {
		a, boot, _, _ := newFixture(t)
		connectUnicastTestHosts(t, a, boot)
		require.Len(t, a.ConnectedPeersOrBootstrap(), 1)
		// install an active block without closing the connection
		a.peerManager.blacklistMutex.Lock()
		a.peerManager.blacklist[boot.Info().ID] = blockEntry{count: a.peerManager.blacklistTolerance}
		a.peerManager.blacklistMutex.Unlock()
		require.NotEmpty(t, a.host.Network().ConnsToPeer(boot.Info().ID))
		require.Empty(t, a.ConnectedPeersOrBootstrap())
		require.Empty(t, a.ConnectedPeers())
	})

	t.Run("blocked ordinary peer does not suppress fallback", func(t *testing.T) {
		a, boot, p1, _ := newFixture(t)
		connectUnicastTestHosts(t, a, boot)
		connectUnicastTestHosts(t, a, p1)
		a.peerManager.blacklistMutex.Lock()
		a.peerManager.blacklist[p1.Info().ID] = blockEntry{count: a.peerManager.blacklistTolerance}
		a.peerManager.blacklistMutex.Unlock()
		require.NotEmpty(t, a.host.Network().ConnsToPeer(p1.Info().ID))
		require.Empty(t, a.ConnectedPeers())
		require.Equal(t, []peer.ID{boot.Info().ID}, peerIDs(a.ConnectedPeersOrBootstrap()))
	})

	t.Run("fallback only contains locally configured bootstrap peers", func(t *testing.T) {
		a, boot, p1, _ := newFixture(t)
		// p1 is connected but not configured as bootstrap; it is an ordinary
		// peer however it describes itself, and boot is hidden because p1 exists.
		connectUnicastTestHosts(t, a, boot)
		connectUnicastTestHosts(t, a, p1)
		for _, info := range a.ConnectedPeersOrBootstrap() {
			require.NotEqual(t, boot.Info().ID, info.ID)
		}
		// Without any bootstrap configured, nothing is ever hidden or added.
		a.peerManager.mutex.Lock()
		a.peerManager.bootstrap = map[peer.ID]bool{}
		a.peerManager.mutex.Unlock()
		require.ElementsMatch(t, []peer.ID{boot.Info().ID, p1.Info().ID}, peerIDs(a.ConnectedPeersOrBootstrap()))
		require.ElementsMatch(t, peerIDs(a.ConnectedPeers()), peerIDs(a.ConnectedPeersOrBootstrap()))
	})
}

func TestConnectedPeersConcurrent(t *testing.T) {
	a := newUnicastTestHost(t, "a", SecureIO())
	boot := newUnicastTestHost(t, "boot", SecureIO())
	others := []*Host{
		newUnicastTestHost(t, "p1", SecureIO()),
		newUnicastTestHost(t, "p2", SecureIO()),
	}
	a.peerManager.AddBootstrap(boot.Info().ID)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	var connected atomic.Int64
	stop := make(chan struct{})
	// readers
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				for _, info := range a.ConnectedPeers() {
					if info.ID == boot.Info().ID {
						t.Error("ConnectedPeers returned a bootstrap peer")
						return
					}
				}
				a.ConnectedPeersOrBootstrap()
			}
		}()
	}
	// writer: peers join/leave and the bootstrap list changes concurrently,
	// including registering a connected ordinary peer as bootstrap
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(stop)
		all := append([]*Host{boot}, others...)
		for i := 0; i < 20; i++ {
			for _, h := range all {
				// a dial can be rejected by libp2p's backoff right after a
				// disconnect; only the churn matters here
				if err := a.Connect(ctx, h.Info()); err == nil {
					connected.Add(1)
				}
			}
			a.peerManager.AddBootstrap(others[i%len(others)].Info().ID)
			for _, h := range all {
				_ = a.host.Network().ClosePeer(h.Info().ID)
			}
		}
	}()
	wg.Wait()
	require.NotZero(t, connected.Load(), "no connection was ever established")
}
