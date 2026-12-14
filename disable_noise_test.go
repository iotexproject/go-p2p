package p2p

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	yamux "github.com/libp2p/go-libp2p/p2p/muxer/yamux"
	tptu "github.com/libp2p/go-libp2p/p2p/net/upgrader"
	noise "github.com/libp2p/go-libp2p/p2p/security/noise"
	libp2ptls "github.com/libp2p/go-libp2p/p2p/security/tls"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
	"github.com/multiformats/go-multiaddr"
	"github.com/multiformats/go-multistream"
	"github.com/stretchr/testify/require"
)

var testMuxers = []tptu.StreamMuxer{{ID: "/yamux/2.0.0"}}

func TestSecurityOptionsProtocolOrder(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cfg     Config
		want    []protocol.ID
		wantErr bool
	}{
		{name: "Default", cfg: Config{SecureIO: true}, want: []protocol.ID{libp2ptls.ID, noise.ID}},
		{name: "DisableNoise", cfg: Config{SecureIO: true, DisableNoise: true}, want: []protocol.ID{libp2ptls.ID}},
		{name: "DisableNoiseWithoutSecureIO", cfg: Config{DisableNoise: true}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			_, ids, err := securityOptions(&cfg)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, ids)
		})
	}

	t.Run("NewHostRejectsDisableNoiseWithoutSecureIO", func(t *testing.T) {
		_, err := NewHost(context.Background(), Port(0), DisableNoise())
		require.Error(t, err)
	})
}

// TestTLSNegotiatesX25519MLKEM768 verifies that /tls/1.0.0 negotiates the
// X25519MLKEM768 hybrid key exchange under Go 1.24+ for both default and
// DisableNoise hosts, while preserving backwards compatibility with classical
// X25519 peers (and /noise-only peers when DisableNoise is false).
func TestTLSNegotiatesX25519MLKEM768(t *testing.T) {
	t.Run("TransportLevel", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		clientKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
		require.NoError(t, err)
		serverKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
		require.NoError(t, err)
		serverID, err := peer.IDFromPrivateKey(serverKey)
		require.NoError(t, err)

		clientTP, err := libp2ptls.New(libp2ptls.ID, clientKey, testMuxers)
		require.NoError(t, err)
		serverTP, err := libp2ptls.New(libp2ptls.ID, serverKey, testMuxers)
		require.NoError(t, err)

		clientPipe, serverPipe := net.Pipe()
		defer clientPipe.Close()
		defer serverPipe.Close()

		type result struct {
			curve tls.CurveID
			err   error
		}
		srvCh := make(chan result, 1)
		go func() {
			sc, err := serverTP.SecureInbound(ctx, serverPipe, "")
			if err != nil {
				srvCh <- result{err: err}
				return
			}
			srvCh <- result{curve: sc.(interface{ ConnectionState() tls.ConnectionState }).ConnectionState().CurveID}
		}()

		cc, err := clientTP.SecureOutbound(ctx, clientPipe, serverID)
		require.NoError(t, err)
		require.Equal(t, tls.X25519MLKEM768, cc.(interface{ ConnectionState() tls.ConnectionState }).ConnectionState().CurveID)
		srv := <-srvCh
		require.NoError(t, srv.err)
		require.Equal(t, tls.X25519MLKEM768, srv.curve)
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hDefault, err := NewHost(ctx, Port(0), SecureIO(), MasterKey(t.Name()+"-default"))
	require.NoError(t, err)
	defer func() { require.NoError(t, hDefault.Close()) }()
	defaultAddr := extractTCPAddr(t, hDefault.Addresses())

	hHardened, err := NewHost(ctx, Port(0), SecureIO(), DisableNoise(), MasterKey(t.Name()+"-hardened"))
	require.NoError(t, err)
	defer func() { require.NoError(t, hHardened.Close()) }()
	hardenedAddr := extractTCPAddr(t, hHardened.Addresses())

	t.Run("DefaultHostNegotiatesX25519MLKEM768", func(t *testing.T) {
		tlsConn, err := dialRawTLS(ctx, defaultAddr, hDefault.host.ID(), nil, 3*time.Second)
		require.NoError(t, err)
		defer tlsConn.Close()
		state := tlsConn.ConnectionState()
		require.Equal(t, uint16(tls.VersionTLS13), state.Version)
		require.Equal(t, tls.X25519MLKEM768, state.CurveID)
	})

	t.Run("DisableNoiseHostNegotiatesX25519MLKEM768", func(t *testing.T) {
		tlsConn, err := dialRawTLS(ctx, hardenedAddr, hHardened.host.ID(), nil, 3*time.Second)
		require.NoError(t, err)
		defer tlsConn.Close()
		state := tlsConn.ConnectionState()
		require.Equal(t, uint16(tls.VersionTLS13), state.Version)
		require.Equal(t, tls.X25519MLKEM768, state.CurveID)
	})

	t.Run("DefaultHostStillAcceptsClassicalX25519Peer", func(t *testing.T) {
		tlsConn, err := dialRawTLS(ctx, defaultAddr, hDefault.host.ID(), []tls.CurveID{tls.X25519}, 3*time.Second)
		require.NoError(t, err)
		defer tlsConn.Close()
		require.Equal(t, tls.X25519, tlsConn.ConnectionState().CurveID)
	})

	t.Run("DefaultHostsConnectOverTLS", func(t *testing.T) {
		hB, err := NewHost(ctx, Port(0), SecureIO(), MasterKey(t.Name()+"-B"))
		require.NoError(t, err)
		defer func() { require.NoError(t, hB.Close()) }()
		require.NoError(t, hB.Connect(ctx, hDefault.Info()))
		require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, hB, hDefault.host.ID()))
		require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, hDefault, hB.host.ID()))
	})

	t.Run("DisableNoiseHostsConnectOverTLS", func(t *testing.T) {
		hHardenedB, err := NewHost(ctx, Port(0), SecureIO(), DisableNoise(), MasterKey(t.Name()+"-hardened-B"))
		require.NoError(t, err)
		defer func() { require.NoError(t, hHardenedB.Close()) }()
		require.NoError(t, hHardenedB.Connect(ctx, hHardened.Info()))
		require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, hHardenedB, hHardened.host.ID()))
		require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, hHardened, hHardenedB.host.ID()))
	})

	t.Run("DefaultHostStillAcceptsNoiseOnlyPeer", func(t *testing.T) {
		nh := newPlainLibp2pHost(t, libp2p.Security(noise.ID, noise.New))
		require.NoError(t, nh.Connect(ctx, hDefault.Info()))
		require.Equal(t, protocol.ID(noise.ID), securityProtocolTo(t, hDefault, nh.ID()))
	})
}

func TestDisableNoiseRejectsNoiseAndAcceptsTLS(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hTLS, err := NewHost(ctx, Port(0), SecureIO(), DisableNoise(), MasterKey(t.Name()+"-tls-only"))
	require.NoError(t, err)
	defer func() { require.NoError(t, hTLS.Close()) }()
	tcpAddr := extractTCPAddr(t, hTLS.Addresses())

	t.Run("AcceptsTLSOnlyAndDefaultPeers", func(t *testing.T) {
		inDefault, err := NewHost(ctx, Port(0), SecureIO(), MasterKey(t.Name()+"-in-default"))
		require.NoError(t, err)
		defer func() { require.NoError(t, inDefault.Close()) }()
		outDefault, err := NewHost(ctx, Port(0), SecureIO(), MasterKey(t.Name()+"-out-default"))
		require.NoError(t, err)
		defer func() { require.NoError(t, outDefault.Close()) }()
		tlsPeer := newPlainLibp2pHost(t, libp2p.Security(libp2ptls.ID, libp2ptls.New))

		require.NoError(t, inDefault.Connect(ctx, hTLS.Info()))
		require.NoError(t, hTLS.Connect(ctx, outDefault.Info()))
		require.NoError(t, tlsPeer.Connect(ctx, hTLS.Info()))
		require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, hTLS, inDefault.host.ID()))
		require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, hTLS, outDefault.host.ID()))
		require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, hTLS, tlsPeer.ID()))
	})

	t.Run("RejectsNoiseOnlyPeers", func(t *testing.T) {
		nh := newPlainLibp2pHost(t, libp2p.Security(noise.ID, noise.New))
		noiseInfo := peer.AddrInfo{ID: nh.ID(), Addrs: nh.Addrs()}
		for _, tc := range []struct {
			name string
			dial func(context.Context) error
		}{
			{name: "NoiseDialsTLSOnly", dial: func(c context.Context) error { return nh.Connect(c, hTLS.Info()) }},
			{name: "TLSOnlyDialsNoise", dial: func(c context.Context) error { return hTLS.Connect(c, noiseInfo) }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dialCtx, dialCancel := context.WithTimeout(ctx, 5*time.Second)
				defer dialCancel()
				err := tc.dial(dialCtx)
				require.Error(t, err)
				require.NotErrorIs(t, err, context.DeadlineExceeded)
				require.NotErrorIs(t, err, context.Canceled)
			})
		}
	})

	t.Run("MultistreamRefusesNoise", func(t *testing.T) {
		conn, err := net.DialTimeout("tcp", tcpAddr, 2*time.Second)
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.SetDeadline(time.Now().Add(3*time.Second)))
		_, err = multistream.SelectOneOf([]protocol.ID{noise.ID}, conn)
		require.Error(t, err)

		conn2, err := net.DialTimeout("tcp", tcpAddr, 2*time.Second)
		require.NoError(t, err)
		defer conn2.Close()
		require.NoError(t, conn2.SetDeadline(time.Now().Add(3*time.Second)))
		selected, err := multistream.SelectOneOf([]protocol.ID{noise.ID, libp2ptls.ID}, conn2)
		require.NoError(t, err)
		require.Equal(t, protocol.ID(libp2ptls.ID), selected)
	})
}

// TestDisableNoiseMixedConfigRollingUpgrade exercises a mixed deployment of a
// default host (DisableNoise=false) and a hardened host (DisableNoise=true)
// across bidirectional dialing, DHT/bootstrap discovery, gossip pubsub
// broadcast, unicast message delivery, and disconnect + reconnect.
func TestDisableNoiseMixedConfigRollingUpgrade(t *testing.T) {
	t.Run("BidirectionalDial", func(t *testing.T) {
		for _, tc := range []struct {
			name              string
			hardenedInitiates bool
		}{
			{name: "HardenedDialsDefault", hardenedInitiates: true},
			{name: "DefaultDialsHardened", hardenedInitiates: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())

				defaultHost, err := NewHost(ctx, Port(0), SecureIO(), Gossip(), MasterKey(t.Name()+"-default"))
				require.NoError(t, err)
				defer func() { require.NoError(t, defaultHost.Close()) }()

				hardenedHost, err := NewHost(ctx, Port(0), SecureIO(), Gossip(), DisableNoise(), MasterKey(t.Name()+"-hardened"))
				require.NoError(t, err)
				defer func() { require.NoError(t, hardenedHost.Close()) }()
				defer cancel()

				dialer, acceptor := defaultHost, hardenedHost
				if tc.hardenedInitiates {
					dialer, acceptor = hardenedHost, defaultHost
				}

				require.NoError(t, dialer.Connect(ctx, acceptor.Info()))
				require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, dialer, acceptor.host.ID()))
				require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, acceptor, dialer.host.ID()))

				outConns := dialer.host.Network().ConnsToPeer(acceptor.host.ID())
				require.NotEmpty(t, outConns)
				require.Equal(t, network.DirOutbound, outConns[0].Stat().Direction)

				inConns := acceptor.host.Network().ConnsToPeer(dialer.host.ID())
				require.NotEmpty(t, inConns)
				require.Equal(t, network.DirInbound, inConns[0].Stat().Direction)
			})
		}
	})

	t.Run("DiscoveryGossipUnicastAndReconnect", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		const (
			chainID      = 4242
			unicastTopic = "rolling-unicast"
			gossipTopic  = "rolling-gossip"
		)

		bootstrap, err := NewHost(ctx,
			Port(0),
			SecureIO(),
			Gossip(),
			DHTProtocolID(chainID),
			DHTGroupID(chainID),
			MasterKey(t.Name()+"-bootstrap"),
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, bootstrap.Close()) }()

		defaultHost, err := NewHost(ctx,
			Port(0),
			SecureIO(),
			Gossip(),
			DHTProtocolID(chainID),
			DHTGroupID(chainID),
			MasterKey(t.Name()+"-default"),
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, defaultHost.Close()) }()

		hardenedHost, err := NewHost(ctx,
			Port(0),
			SecureIO(),
			Gossip(),
			DisableNoise(),
			DHTProtocolID(chainID),
			DHTGroupID(chainID),
			MasterKey(t.Name()+"-hardened"),
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, hardenedHost.Close()) }()
		defer cancel()

		var (
			uniFromHardened atomic.Int32
			uniFromDefault  atomic.Int32
			bcFromHardened  atomic.Int32
			bcFromDefault   atomic.Int32
		)
		require.NoError(t, defaultHost.AddUnicastPubSub(unicastTopic, func(_ context.Context, from peer.AddrInfo, data []byte) error {
			if from.ID == hardenedHost.host.ID() && string(data) == "uni-to-default" {
				uniFromHardened.Add(1)
			}
			return nil
		}))
		require.NoError(t, hardenedHost.AddUnicastPubSub(unicastTopic, func(_ context.Context, from peer.AddrInfo, data []byte) error {
			if from.ID == defaultHost.host.ID() && string(data) == "uni-to-hardened" {
				uniFromDefault.Add(1)
			}
			return nil
		}))
		require.NoError(t, defaultHost.AddBroadcastPubSub(ctx, gossipTopic, nil, func(_ context.Context, from peer.ID, data []byte) error {
			if from == hardenedHost.host.ID() && string(data) == "gossip-from-hardened" {
				bcFromHardened.Add(1)
			}
			return nil
		}))
		require.NoError(t, hardenedHost.AddBroadcastPubSub(ctx, gossipTopic, nil, func(_ context.Context, from peer.ID, data []byte) error {
			if from == defaultHost.host.ID() && string(data) == "gossip-from-default" {
				bcFromDefault.Add(1)
			}
			return nil
		}))

		// Connect only to bootstrap and discover each other via DHT.
		bootstrapInfo := bootstrap.Info()
		bootstrapAddrs, err := peer.AddrInfoToP2pAddrs(&bootstrapInfo)
		require.NoError(t, err)

		require.NoError(t, defaultHost.Connect(ctx, bootstrapInfo))
		require.NoError(t, hardenedHost.Connect(ctx, bootstrapInfo))
		require.NoError(t, defaultHost.AddBootstrap(bootstrapAddrs))
		require.NoError(t, hardenedHost.AddBootstrap(bootstrapAddrs))

		bootstrap.JoinOverlay()
		defaultHost.JoinOverlay()
		hardenedHost.JoinOverlay()
		require.NoError(t, defaultHost.AdvertiseAsync())
		require.NoError(t, hardenedHost.AdvertiseAsync())

		require.NoError(t, waitUntil(100*time.Millisecond, 10*time.Second, func() bool {
			_ = defaultHost.AdvertiseAsync()
			_ = hardenedHost.AdvertiseAsync()
			_ = defaultHost.FindPeersAsync()
			_ = hardenedHost.FindPeersAsync()
			return defaultHost.host.Network().Connectedness(hardenedHost.host.ID()) == network.Connected &&
				hardenedHost.host.Network().Connectedness(defaultHost.host.ID()) == network.Connected
		}))
		require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, defaultHost, hardenedHost.host.ID()))
		require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, hardenedHost, defaultHost.host.ID()))

		// Unicast delivery in both directions.
		require.NoError(t, defaultHost.Unicast(ctx, hardenedHost.Info(), unicastTopic, []byte("uni-to-hardened")))
		require.NoError(t, hardenedHost.Unicast(ctx, defaultHost.Info(), unicastTopic, []byte("uni-to-default")))
		require.NoError(t, waitUntil(20*time.Millisecond, 3*time.Second, func() bool {
			return uniFromDefault.Load() == 1 && uniFromHardened.Load() == 1
		}))

		// Gossip pubsub broadcast in both directions.
		require.NoError(t, waitUntil(100*time.Millisecond, 5*time.Second, func() bool {
			_ = defaultHost.Broadcast(ctx, gossipTopic, []byte("gossip-from-default"))
			_ = hardenedHost.Broadcast(ctx, gossipTopic, []byte("gossip-from-hardened"))
			return bcFromDefault.Load() >= 1 && bcFromHardened.Load() >= 1
		}))

		// Disconnect the two peers and verify reconnect restores unicast & gossip.
		require.NoError(t, defaultHost.host.Network().ClosePeer(hardenedHost.host.ID()))
		require.NoError(t, waitUntil(20*time.Millisecond, 3*time.Second, func() bool {
			return defaultHost.host.Network().Connectedness(hardenedHost.host.ID()) != network.Connected &&
				hardenedHost.host.Network().Connectedness(defaultHost.host.ID()) != network.Connected
		}))

		require.NoError(t, hardenedHost.Connect(ctx, defaultHost.Info()))
		require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, hardenedHost, defaultHost.host.ID()))
		require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, defaultHost, hardenedHost.host.ID()))

		uniBeforeDefault := uniFromDefault.Load()
		uniBeforeHardened := uniFromHardened.Load()
		require.NoError(t, defaultHost.Unicast(ctx, hardenedHost.Info(), unicastTopic, []byte("uni-to-hardened")))
		require.NoError(t, hardenedHost.Unicast(ctx, defaultHost.Info(), unicastTopic, []byte("uni-to-default")))
		require.NoError(t, waitUntil(20*time.Millisecond, 3*time.Second, func() bool {
			return uniFromDefault.Load() > uniBeforeDefault && uniFromHardened.Load() > uniBeforeHardened
		}))

		bcBeforeDefault := bcFromDefault.Load()
		bcBeforeHardened := bcFromHardened.Load()
		require.NoError(t, waitUntil(100*time.Millisecond, 5*time.Second, func() bool {
			_ = defaultHost.Broadcast(ctx, gossipTopic, []byte("gossip-from-default"))
			_ = hardenedHost.Broadcast(ctx, gossipTopic, []byte("gossip-from-hardened"))
			return bcFromDefault.Load() > bcBeforeDefault && bcFromHardened.Load() > bcBeforeHardened
		}))
	})
}

// dialRawTLS dials tcpAddr, negotiates /tls/1.0.0 via multistream-select and
// runs a libp2p TLS 1.3 client handshake offering the given key exchange groups
// (nil selects Go's defaults).
func dialRawTLS(ctx context.Context, tcpAddr string, remoteID peer.ID, curves []tls.CurveID, deadline time.Duration) (*tls.Conn, error) {
	clientKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		return nil, err
	}
	clientIdentity, err := libp2ptls.NewIdentity(clientKey)
	if err != nil {
		return nil, err
	}

	rawConn, err := net.DialTimeout("tcp", tcpAddr, deadline)
	if err != nil {
		return nil, err
	}
	if err := rawConn.SetDeadline(time.Now().Add(deadline)); err != nil {
		_ = rawConn.Close()
		return nil, err
	}
	selected, err := multistream.SelectOneOf([]protocol.ID{libp2ptls.ID}, rawConn)
	if err != nil {
		_ = rawConn.Close()
		return nil, err
	}
	if selected != libp2ptls.ID {
		_ = rawConn.Close()
		return nil, fmt.Errorf("unexpected protocol %s", selected)
	}

	tlsCfg, _ := clientIdentity.ConfigForPeer(remoteID)
	tlsCfg.MinVersion = tls.VersionTLS13
	tlsCfg.CurvePreferences = curves
	tlsCfg.NextProtos = []string{"/yamux/2.0.0", "libp2p"}

	tlsConn := tls.Client(rawConn, tlsCfg)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = rawConn.Close()
		return nil, err
	}
	return tlsConn, nil
}

// newPlainLibp2pHost starts a bare go-libp2p TCP host with the given security
// option, e.g. to model a peer that only speaks /noise or /tls/1.0.0.
func newPlainLibp2pHost(t *testing.T, security libp2p.Option) host.Host {
	t.Helper()
	h, err := libp2p.New(
		libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"),
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.Muxer("/yamux/2.0.0", yamux.DefaultTransport),
		libp2p.DisableRelay(),
		security,
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func securityProtocolTo(t *testing.T, h *Host, p peer.ID) protocol.ID {
	t.Helper()
	conns := h.host.Network().ConnsToPeer(p)
	require.NotEmpty(t, conns, "no connection to %s", p)
	return conns[0].ConnState().Security
}

func extractTCPAddr(t *testing.T, addrs []multiaddr.Multiaddr) string {
	t.Helper()
	for _, ma := range addrs {
		ip, err := ma.ValueForProtocol(multiaddr.P_IP4)
		if err != nil {
			continue
		}
		port, err := ma.ValueForProtocol(multiaddr.P_TCP)
		if err != nil {
			continue
		}
		return fmt.Sprintf("%s:%s", ip, port)
	}
	t.Fatalf("no IPv4/TCP address found in %v", addrs)
	return ""
}
