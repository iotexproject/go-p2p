package p2p

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/core/sec"
	"github.com/libp2p/go-libp2p/core/transport"
	tptu "github.com/libp2p/go-libp2p/p2p/net/upgrader"
	noise "github.com/libp2p/go-libp2p/p2p/security/noise"
	libp2ptls "github.com/libp2p/go-libp2p/p2p/security/tls"
	"github.com/multiformats/go-multiaddr"
	"github.com/multiformats/go-multistream"
	"github.com/stretchr/testify/require"
)

var classicalCurveSets = map[string][]tls.CurveID{
	"X25519":  {tls.X25519},
	"P256":    {tls.CurveP256},
	"AllECDH": {tls.X25519, tls.CurveP256, tls.CurveP384, tls.CurveP521},
}

func TestSecurityOptionsRequirePQKeyExchange(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{name: "WithSecureIOAndDisableNoise", cfg: Config{SecureIO: true, DisableNoise: true, RequirePQKeyExchange: true}},
		{name: "WithoutDisableNoise", cfg: Config{SecureIO: true, RequirePQKeyExchange: true}, wantErr: true},
		{name: "WithoutSecureIO", cfg: Config{DisableNoise: true, RequirePQKeyExchange: true}, wantErr: true},
		{name: "Alone", cfg: Config{RequirePQKeyExchange: true}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			opts, ids, err := securityOptions(&cfg)
			if tc.wantErr {
				require.ErrorContains(t, err, "RequirePQKeyExchange requires SecureIO and DisableNoise")
				return
			}
			require.NoError(t, err)
			require.Len(t, opts, 1)
			require.Equal(t, []protocol.ID{libp2ptls.ID}, ids)
		})
	}

	require.False(t, DefaultConfig.RequirePQKeyExchange)

	t.Run("NewHostRejectsContradictoryConfig", func(t *testing.T) {
		for name, opts := range map[string][]Option{
			"WithoutDisableNoise": {SecureIO()},
			"WithoutSecureIO":     {DisableNoise()},
			"Alone":               nil,
		} {
			t.Run(name, func(t *testing.T) {
				opts := append([]Option{Port(0), RequirePQKeyExchange(), MasterKey(t.Name())}, opts...)
				h, err := NewHost(context.Background(), opts...)
				require.ErrorContains(t, err, "RequirePQKeyExchange requires SecureIO and DisableNoise")
				require.Nil(t, h)
			})
		}
	})
}

// TestPQTLSMatchesUpstreamTransport checks that curveTLSTransport behaves like
// the upstream libp2ptls.Transport it is adapted from, for every combination
// of client and server implementation.
func TestPQTLSMatchesUpstreamTransport(t *testing.T) {
	type impl struct {
		name string
		new  func(key crypto.PrivKey, muxers []tptu.StreamMuxer) (sec.SecureTransport, error)
	}
	impls := []impl{
		{name: "upstream", new: func(key crypto.PrivKey, muxers []tptu.StreamMuxer) (sec.SecureTransport, error) {
			return libp2ptls.New(libp2ptls.ID, key, muxers)
		}},
		{name: "pq", new: func(key crypto.PrivKey, muxers []tptu.StreamMuxer) (sec.SecureTransport, error) {
			return newPQTLSTransport(libp2ptls.ID, key, muxers)
		}},
	}
	muxers := func(ids ...protocol.ID) []tptu.StreamMuxer {
		out := make([]tptu.StreamMuxer, 0, len(ids))
		for _, id := range ids {
			out = append(out, tptu.StreamMuxer{ID: id})
		}
		return out
	}
	const yamuxID, mplexID = protocol.ID("/yamux/2.0.0"), protocol.ID("/mplex/6.7.0")

	t.Run("ALPNAndIdentity", func(t *testing.T) {
		for _, mc := range []struct {
			name          string
			client        []tptu.StreamMuxer
			server        []tptu.StreamMuxer
			wantMuxer     protocol.ID
			wantEarlyMuxN bool
		}{
			{name: "ClientPreferenceWins", client: muxers(yamuxID, mplexID), server: muxers(mplexID, yamuxID), wantMuxer: yamuxID, wantEarlyMuxN: true},
			{name: "SingleCommon", client: muxers(mplexID), server: muxers(yamuxID, mplexID), wantMuxer: mplexID, wantEarlyMuxN: true},
			{name: "NoCommonMuxer", client: muxers(yamuxID), server: muxers(mplexID)},
			{name: "ClientWithoutEarlyMuxer", client: nil, server: muxers(yamuxID)},
		} {
			for _, ci := range impls {
				for _, si := range impls {
					t.Run(fmt.Sprintf("%s/%s-to-%s", mc.name, ci.name, si.name), func(t *testing.T) {
						clientKey, serverKey := newTestKey(t), newTestKey(t)
						clientTP, err := ci.new(clientKey, mc.client)
						require.NoError(t, err)
						serverTP, err := si.new(serverKey, mc.server)
						require.NoError(t, err)
						serverID := peerIDOf(t, serverKey)

						cc, sc, cErr, sErr := secureOverPipe(t, clientTP, serverTP, serverID)
						require.NoError(t, cErr)
						require.NoError(t, sErr)
						for _, c := range []sec.SecureConn{cc, sc} {
							require.Equal(t, mc.wantMuxer, c.ConnState().StreamMultiplexer)
							require.Equal(t, mc.wantEarlyMuxN, c.ConnState().UsedEarlyMuxerNegotiation)
							require.Equal(t, tls.X25519MLKEM768, c.(interface{ ConnectionState() tls.ConnectionState }).ConnectionState().CurveID)
						}
						require.Equal(t, peerIDOf(t, clientKey), cc.LocalPeer())
						require.Equal(t, serverID, cc.RemotePeer())
						require.True(t, serverKey.GetPublic().Equals(cc.RemotePublicKey()))
						require.Equal(t, serverID, sc.LocalPeer())
						require.Equal(t, peerIDOf(t, clientKey), sc.RemotePeer())
						require.True(t, clientKey.GetPublic().Equals(sc.RemotePublicKey()))
					})
				}
			}
		}
	})

	t.Run("RejectsPeerIDMismatch", func(t *testing.T) {
		for _, ci := range impls {
			for _, si := range impls {
				t.Run(ci.name+"-to-"+si.name, func(t *testing.T) {
					clientTP, err := ci.new(newTestKey(t), muxers(yamuxID))
					require.NoError(t, err)
					serverTP, err := si.new(newTestKey(t), muxers(yamuxID))
					require.NoError(t, err)
					wrongID := peerIDOf(t, newTestKey(t))

					_, _, cErr, sErr := secureOverPipe(t, clientTP, serverTP, wrongID)
					var mismatch sec.ErrPeerIDMismatch
					require.ErrorAs(t, cErr, &mismatch)
					require.Equal(t, wrongID, mismatch.Expected)
					require.Error(t, sErr)
				})
			}
		}
	})

	t.Run("RejectsCertificateWithoutLibp2pExtension", func(t *testing.T) {
		errs := map[string]string{}
		for _, si := range impls {
			serverTP, err := si.new(newTestKey(t), muxers(yamuxID))
			require.NoError(t, err)
			clientCfg := &tls.Config{
				MinVersion:         tls.VersionTLS13,
				InsecureSkipVerify: true,
				Certificates:       []tls.Certificate{plainSelfSignedCert(t)},
				NextProtos:         []string{"libp2p"},
			}
			clientPipe, serverPipe := net.Pipe()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			sErrCh := make(chan error, 1)
			go func() {
				sc, err := serverTP.SecureInbound(ctx, serverPipe, "")
				if sc != nil {
					_ = sc.Close()
				}
				sErrCh <- err
			}()
			client := tls.Client(clientPipe, clientCfg)
			if client.HandshakeContext(ctx) == nil {
				// Drain so the server's alert does not block on the pipe.
				go func() { _, _ = io.Copy(io.Discard, client) }()
			}
			sErr := <-sErrCh
			_ = client.Close()
			cancel()
			require.Error(t, sErr, si.name)
			errs[si.name] = sErr.Error()
		}
		require.Contains(t, errs["upstream"], "expected certificate to contain the key extension")
		require.Equal(t, errs["upstream"], errs["pq"])
	})
}

// TestPostHandshakeCurveCheck drives a real handshake on a group that
// CurvePreferences allows but the post-handshake check does not, on either
// side, and checks the connection is refused and closed.
func TestPostHandshakeCurveCheck(t *testing.T) {
	for _, side := range []string{"Server", "Client"} {
		t.Run(side, func(t *testing.T) {
			serverKey := newTestKey(t)
			classical := []tls.CurveID{tls.X25519}
			clientTP, err := newCurveTLSTransport(libp2ptls.ID, newTestKey(t), testMuxers, classical)
			require.NoError(t, err)
			serverTP, err := newCurveTLSTransport(libp2ptls.ID, serverKey, testMuxers, classical)
			require.NoError(t, err)
			checked := serverTP
			if side == "Client" {
				checked = clientTP
			}
			checked.allowed = pqKeyExchangeCurves

			cc, sc, cErr, sErr := secureOverPipe(t, clientTP, serverTP, peerIDOf(t, serverKey))
			checkedConn, checkedErr, otherConn := sc, sErr, cc
			if side == "Client" {
				checkedConn, checkedErr, otherConn = cc, cErr, sc
			}
			require.Nil(t, checkedConn)
			require.ErrorContains(t, checkedErr, "negotiated key exchange X25519 is not allowed")
			// The rejecting side closed the underlying connection, so the
			// peer's next read fails instead of hanging.
			if otherConn != nil {
				_ = otherConn.SetReadDeadline(time.Now().Add(5 * time.Second))
				_, err := otherConn.Read(make([]byte, 1))
				require.Error(t, err)
				require.False(t, errors.Is(err, os.ErrDeadlineExceeded))
			}
		})
	}

	require.ErrorContains(t, checkNegotiatedCurve(tls.ConnectionState{CurveID: tls.CurveP256}, pqKeyExchangeCurves), "is not allowed")
	require.NoError(t, checkNegotiatedCurve(tls.ConnectionState{CurveID: tls.X25519MLKEM768}, pqKeyExchangeCurves))
	_, err := newCurveTLSTransport(libp2ptls.ID, newTestKey(t), testMuxers, nil)
	require.Error(t, err)
}

// TestRequirePQKeyExchangeRejectsDisabledMLKEM checks that a process where
// crypto/tls cannot use X25519MLKEM768 fails at NewHost instead of starting a
// host that can never connect.
func TestRequirePQKeyExchangeRejectsDisabledMLKEM(t *testing.T) {
	require.NoError(t, checkPQKeyExchangeAvailable(context.Background()))
	t.Setenv("GODEBUG", "tlsmlkem=0")
	require.ErrorContains(t, checkPQKeyExchangeAvailable(context.Background()), "tlsmlkem")
	h, err := NewHost(context.Background(), Port(0), SecureIO(), DisableNoise(), RequirePQKeyExchange(), MasterKey(t.Name()))
	require.ErrorContains(t, err, "cannot negotiate X25519MLKEM768")
	require.Nil(t, h)
	// The default configuration is unaffected.
	h, err = NewHost(context.Background(), Port(0), SecureIO(), DisableNoise(), MasterKey(t.Name()+"-default"))
	require.NoError(t, err)
	require.NoError(t, h.Close())
}

// TestRequirePQKeyExchange runs real go-p2p hosts with RequirePQKeyExchange
// against PQ, classical-only, /noise-only and default peers.
func TestRequirePQKeyExchange(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	newStrict := func(t *testing.T, name string, extra ...Option) *Host {
		opts := append([]Option{Port(0), SecureIO(), DisableNoise(), RequirePQKeyExchange(), MasterKey(t.Name() + "-" + name)}, extra...)
		h, err := NewHost(ctx, opts...)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, h.Close()) })
		return h
	}
	strict := newStrict(t, "strict")
	strictAddr := extractTCPAddr(t, strict.Addresses())
	strictID := strict.host.ID()

	t.Run("StrictHostsConnect", func(t *testing.T) {
		other := newStrict(t, "other")
		require.NoError(t, other.Connect(ctx, strict.Info()))
		require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, other, strictID))
		require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, strict, other.host.ID()))
	})

	t.Run("InboundNegotiatesX25519MLKEM768", func(t *testing.T) {
		res := dialRawTLSObserved(ctx, strictAddr, strictID, nil)
		require.NoError(t, res.err)
		defer res.conn.Close()
		require.Equal(t, tls.X25519MLKEM768, res.conn.ConnectionState().CurveID)
	})

	t.Run("OutboundNegotiatesX25519MLKEM768", func(t *testing.T) {
		srv := startRawTLSServer(t, nil)
		dialCtx, dialCancel := context.WithTimeout(ctx, 3*time.Second)
		defer dialCancel()
		// The raw server closes right after the TLS handshake, so the dial
		// itself fails at muxer negotiation; only the handshake matters here.
		_ = strict.Connect(dialCtx, srv.info)
		res := srv.next(t)
		require.NoError(t, res.err)
		require.Equal(t, []tls.CurveID{tls.X25519MLKEM768}, res.offered)
		require.Equal(t, tls.X25519MLKEM768, res.curve)
	})

	t.Run("RejectsClassicalInboundAtClientHello", func(t *testing.T) {
		for name, curves := range classicalCurveSets {
			t.Run(name, func(t *testing.T) {
				res := dialRawTLSObserved(ctx, strictAddr, strictID, curves)
				require.Error(t, res.err)
				require.NotErrorIs(t, res.err, os.ErrDeadlineExceeded)
				requireOnlyHandshakeFailureAlert(t, res)
			})
		}
	})

	// The strict host only offers X25519MLKEM768, so a classical server finds
	// no common group in the ClientHello and aborts with an alert; it never
	// sends a ServerHello and the strict host never sends its certificate.
	t.Run("RejectsClassicalOutboundNoCommonGroup", func(t *testing.T) {
		for name, curves := range classicalCurveSets {
			t.Run(name, func(t *testing.T) {
				srv := startRawTLSServer(t, curves)
				dialCtx, dialCancel := context.WithTimeout(ctx, 5*time.Second)
				defer dialCancel()
				err := strict.Connect(dialCtx, srv.info)
				require.Error(t, err)
				require.NotErrorIs(t, err, context.DeadlineExceeded)
				require.ErrorContains(t, err, "handshake failure")
				res := srv.next(t)
				require.ErrorContains(t, res.err, "no key exchanges supported by both client and server")
				require.Equal(t, []tls.CurveID{tls.X25519MLKEM768}, res.offered)
				require.False(t, res.sawClientCert)
			})
		}
	})

	t.Run("RejectsClassicalLibp2pHostBothDirections", func(t *testing.T) {
		classical := newClassicalTLSHost(t)
		classicalInfo := peer.AddrInfo{ID: classical.ID(), Addrs: classical.Addrs()}
		for _, tc := range []struct {
			name string
			dial func(context.Context) error
		}{
			{name: "ClassicalDialsStrict", dial: func(c context.Context) error { return classical.Connect(c, strict.Info()) }},
			{name: "StrictDialsClassical", dial: func(c context.Context) error { return strict.Connect(c, classicalInfo) }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dialCtx, dialCancel := context.WithTimeout(ctx, 5*time.Second)
				defer dialCancel()
				err := tc.dial(dialCtx)
				require.Error(t, err)
				require.NotErrorIs(t, err, context.DeadlineExceeded)
				require.NotEqual(t, network.Connected, strict.host.Network().Connectedness(classical.ID()))
			})
		}
	})

	t.Run("RejectsNoiseOnlyPeerBothDirections", func(t *testing.T) {
		nh := newPlainLibp2pHost(t, libp2p.Security(noise.ID, noise.New))
		noiseInfo := peer.AddrInfo{ID: nh.ID(), Addrs: nh.Addrs()}
		for _, tc := range []struct {
			name string
			dial func(context.Context) error
		}{
			{name: "NoiseDialsStrict", dial: func(c context.Context) error { return nh.Connect(c, strict.Info()) }},
			{name: "StrictDialsNoise", dial: func(c context.Context) error { return strict.Connect(c, noiseInfo) }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dialCtx, dialCancel := context.WithTimeout(ctx, 5*time.Second)
				defer dialCancel()
				err := tc.dial(dialCtx)
				require.Error(t, err)
				require.NotErrorIs(t, err, context.DeadlineExceeded)
			})
		}

		conn, err := net.DialTimeout("tcp", strictAddr, 2*time.Second)
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.SetDeadline(time.Now().Add(3*time.Second)))
		_, err = multistream.SelectOneOf([]protocol.ID{noise.ID}, conn)
		require.Error(t, err)
	})

	t.Run("OnlyTCPTransport", func(t *testing.T) {
		for _, a := range strict.Addresses() {
			_, err := a.ValueForProtocol(multiaddr.P_TCP)
			require.NoError(t, err, "unexpected non-TCP listen address %s", a)
		}
		dialer, ok := strict.host.Network().(interface {
			TransportForDialing(multiaddr.Multiaddr) transport.Transport
		})
		require.True(t, ok)
		require.NotNil(t, dialer.TransportForDialing(multiaddr.StringCast("/ip4/127.0.0.1/tcp/1")))
		for _, a := range []string{
			"/ip4/127.0.0.1/udp/1/quic-v1",
			"/ip4/127.0.0.1/udp/1/quic-v1/webtransport",
			"/ip4/127.0.0.1/udp/1/webrtc-direct",
			"/ip4/127.0.0.1/tcp/1/ws",
			"/ip4/127.0.0.1/tcp/1/tls/ws",
		} {
			require.Nil(t, dialer.TransportForDialing(multiaddr.StringCast(a)), a)
		}
		quicPeer := peer.AddrInfo{ID: peerIDOf(t, newTestKey(t)), Addrs: []multiaddr.Multiaddr{multiaddr.StringCast("/ip4/127.0.0.1/udp/1/quic-v1")}}
		require.Error(t, strict.Connect(ctx, quicPeer))
	})

	t.Run("InteroperatesWithDefaultAndUpgradedPeers", func(t *testing.T) {
		// A fresh peer per direction: go-p2p hosts reconnect on their own, so
		// reusing one would not show which side dialed.
		type peerHost struct {
			id      peer.ID
			info    peer.AddrInfo
			connect func(context.Context, peer.AddrInfo) error
		}
		goP2PPeer := func(t *testing.T, opts ...Option) peerHost {
			h, err := NewHost(ctx, append([]Option{Port(0), SecureIO(), MasterKey(t.Name())}, opts...)...)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, h.Close()) })
			return peerHost{id: h.host.ID(), info: h.Info(), connect: h.Connect}
		}
		for _, tc := range []struct {
			name string
			new  func(t *testing.T) peerHost
		}{
			{name: "DefaultConfig", new: func(t *testing.T) peerHost { return goP2PPeer(t) }},
			{name: "DisableNoise", new: func(t *testing.T) peerHost { return goP2PPeer(t, DisableNoise()) }},
			{name: "VanillaLibp2pTLS", new: func(t *testing.T) peerHost {
				h := newPlainLibp2pHost(t, libp2p.Security(libp2ptls.ID, libp2ptls.New))
				return peerHost{id: h.ID(), info: peer.AddrInfo{ID: h.ID(), Addrs: h.Addrs()}, connect: h.Connect}
			}},
		} {
			t.Run(tc.name+"/Inbound", func(t *testing.T) {
				p := tc.new(t)
				require.NoError(t, p.connect(ctx, strict.Info()))
				require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, strict, p.id))
			})
			t.Run(tc.name+"/Outbound", func(t *testing.T) {
				p := tc.new(t)
				require.NoError(t, strict.Connect(ctx, p.info))
				require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, strict, p.id))
			})
		}
	})

	t.Run("DefaultHostStillAcceptsClassicalPeers", func(t *testing.T) {
		defaultHost, err := NewHost(ctx, Port(0), SecureIO(), MasterKey(t.Name()+"-default"))
		require.NoError(t, err)
		defer func() { require.NoError(t, defaultHost.Close()) }()
		classical := newClassicalTLSHost(t)
		require.NoError(t, classical.Connect(ctx, defaultHost.Info()))
		require.NoError(t, defaultHost.host.Network().ClosePeer(classical.ID()))
		require.NoError(t, defaultHost.Connect(ctx, peer.AddrInfo{ID: classical.ID(), Addrs: classical.Addrs()}))
	})
}

// TestRequirePQKeyExchangeFailedHandshakesReleaseInboundSlots floods a strict
// host with classical-only handshakes, far beyond its inbound connection limit
// and the upgrader accept queue, and checks every one is rejected quickly and
// leaves no inbound connection behind.
func TestRequirePQKeyExchangeFailedHandshakesReleaseInboundSlots(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, err := NewHost(ctx, Port(0), SecureIO(), DisableNoise(), RequirePQKeyExchange(),
		WithMaxConnAndStream(4, 64), MasterKey(t.Name()))
	require.NoError(t, err)
	defer func() { require.NoError(t, h.Close()) }()
	addr := extractTCPAddr(t, h.Addresses())

	// Batches no larger than the inbound limit, so every attempt reaches the
	// TLS handshake instead of being refused by the resource manager; in total
	// several times the limit and the upgrader accept queue.
	const batch = 4
	attempts := 3 * tptu.AcceptQueueLength
	var results []rawTLSDialResult
	for len(results) < attempts {
		var (
			wg  sync.WaitGroup
			mu  sync.Mutex
			out []rawTLSDialResult
		)
		for i := 0; i < batch; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res := dialRawTLSObserved(ctx, addr, h.host.ID(), []tls.CurveID{tls.X25519})
				mu.Lock()
				out = append(out, res)
				mu.Unlock()
			}()
		}
		wg.Wait()
		results = append(results, out...)
	}
	for _, res := range results {
		requireOnlyHandshakeFailureAlert(t, res)
	}

	require.NoError(t, waitUntil(20*time.Millisecond, 3*time.Second, func() bool {
		inbound := -1
		require.NoError(t, h.host.Network().ResourceManager().ViewSystem(func(s network.ResourceScope) error {
			inbound = s.Stat().NumConnsInbound
			return nil
		}))
		return inbound == 0
	}))

	other, err := NewHost(ctx, Port(0), SecureIO(), DisableNoise(), RequirePQKeyExchange(), MasterKey(t.Name()+"-other"))
	require.NoError(t, err)
	defer func() { require.NoError(t, other.Close()) }()
	require.NoError(t, other.Connect(ctx, h.Info()))
}

type rawTLSDialResult struct {
	conn          *tls.Conn
	err           error
	sawServerCert bool
	serverBytes   []byte // bytes read from the server after multistream-select
}

// requireOnlyHandshakeFailureAlert checks that the server answered the
// ClientHello with nothing but a fatal handshake_failure alert record: no
// ServerHello, no certificate.
func requireOnlyHandshakeFailureAlert(t *testing.T, res rawTLSDialResult) {
	t.Helper()
	require.ErrorContains(t, res.err, "handshake failure")
	require.False(t, res.sawServerCert)
	b := res.serverBytes
	require.GreaterOrEqual(t, len(b), 5, "no TLS record received")
	const recordTypeAlert, alertLevelFatal, alertHandshakeFailure = 21, 2, 40
	require.EqualValues(t, recordTypeAlert, b[0], "first record is not an alert")
	length := int(b[3])<<8 | int(b[4])
	require.Equal(t, 2, length)
	require.Len(t, b, 5+length, "server sent more than the alert record")
	require.EqualValues(t, alertLevelFatal, b[5])
	require.EqualValues(t, alertHandshakeFailure, b[6])
}

// dialRawTLSObserved is dialRawTLS that also reports whether the server sent
// a certificate and how many bytes it sent during the TLS handshake.
func dialRawTLSObserved(ctx context.Context, tcpAddr string, remoteID peer.ID, curves []tls.CurveID) rawTLSDialResult {
	const deadline = 3 * time.Second
	identity, err := libp2ptls.NewIdentity(newTestKeyNoT())
	if err != nil {
		return rawTLSDialResult{err: err}
	}
	rawConn, err := net.DialTimeout("tcp", tcpAddr, deadline)
	if err != nil {
		return rawTLSDialResult{err: err}
	}
	_ = rawConn.SetDeadline(time.Now().Add(deadline))
	if _, err := multistream.SelectOneOf([]protocol.ID{libp2ptls.ID}, rawConn); err != nil {
		_ = rawConn.Close()
		return rawTLSDialResult{err: err}
	}
	counted := &countingConn{Conn: rawConn}
	cfg, _ := identity.ConfigForPeer(remoteID)
	var sawCert atomic.Bool
	verify := cfg.VerifyPeerCertificate
	cfg.VerifyPeerCertificate = func(raw [][]byte, chains [][]*x509.Certificate) error {
		sawCert.Store(true)
		return verify(raw, chains)
	}
	cfg.CurvePreferences = curves
	cfg.NextProtos = []string{"/yamux/2.0.0", "libp2p"}
	tlsConn := tls.Client(counted, cfg)
	err = tlsConn.HandshakeContext(ctx)
	res := rawTLSDialResult{err: err, sawServerCert: sawCert.Load(), serverBytes: counted.bytes()}
	if err != nil {
		_ = rawConn.Close()
		return res
	}
	res.conn = tlsConn
	return res
}

type rawTLSServerResult struct {
	offered       []tls.CurveID
	curve         tls.CurveID
	err           error
	sawClientCert bool
}

type rawTLSServer struct {
	info    peer.AddrInfo
	results chan rawTLSServerResult
}

func (s *rawTLSServer) next(t *testing.T) rawTLSServerResult {
	t.Helper()
	select {
	case r := <-s.results:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("raw TLS server saw no handshake")
		return rawTLSServerResult{}
	}
}

// startRawTLSServer accepts /tls/1.0.0 over TCP with a stock crypto/tls server
// limited to curves (nil selects Go's defaults), records the handshake and
// closes the connection.
func startRawTLSServer(t *testing.T, curves []tls.CurveID) *rawTLSServer {
	t.Helper()
	key := newTestKey(t)
	identity, err := libp2ptls.NewIdentity(key)
	require.NoError(t, err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	srv := &rawTLSServer{
		info: peer.AddrInfo{
			ID:    peerIDOf(t, key),
			Addrs: []multiaddr.Multiaddr{multiaddr.StringCast(fmt.Sprintf("/ip4/127.0.0.1/tcp/%d", ln.Addr().(*net.TCPAddr).Port))},
		},
		results: make(chan rawTLSServerResult, 16),
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				mux := multistream.NewMultistreamMuxer[protocol.ID]()
				mux.AddHandler(libp2ptls.ID, nil)
				if _, _, err := mux.Negotiate(conn); err != nil {
					return
				}
				var res rawTLSServerResult
				cfg, _ := identity.ConfigForPeer("")
				verify := cfg.VerifyPeerCertificate
				cfg.VerifyPeerCertificate = func(raw [][]byte, chains [][]*x509.Certificate) error {
					res.sawClientCert = true
					return verify(raw, chains)
				}
				cfg.CurvePreferences = curves
				cfg.GetConfigForClient = func(info *tls.ClientHelloInfo) (*tls.Config, error) {
					res.offered = append([]tls.CurveID(nil), info.SupportedCurves...)
					return nil, nil
				}
				tlsConn := tls.Server(conn, cfg)
				res.err = tlsConn.HandshakeContext(context.Background())
				res.curve = tlsConn.ConnectionState().CurveID
				select {
				case srv.results <- res:
				default:
				}
			}()
		}
	}()
	return srv
}

// newClassicalTLSHost starts a go-libp2p host whose /tls/1.0.0 transport only
// offers and accepts classical key exchange groups, modelling a peer built
// without X25519MLKEM768 support.
func newClassicalTLSHost(t *testing.T) interface {
	ID() peer.ID
	Addrs() []multiaddr.Multiaddr
	Connect(context.Context, peer.AddrInfo) error
} {
	classical := []tls.CurveID{tls.X25519, tls.CurveP256}
	return newPlainLibp2pHost(t, libp2p.Security(libp2ptls.ID,
		func(id protocol.ID, key crypto.PrivKey, muxers []tptu.StreamMuxer) (*curveTLSTransport, error) {
			return newCurveTLSTransport(id, key, muxers, classical)
		}))
}

// secureOverPipe runs clientTP.SecureOutbound and serverTP.SecureInbound
// against each other over an in-memory pipe.
func secureOverPipe(t *testing.T, clientTP, serverTP sec.SecureTransport, serverID peer.ID) (cc, sc sec.SecureConn, cErr, sErr error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	clientPipe, serverPipe := net.Pipe()
	t.Cleanup(func() { _ = clientPipe.Close(); _ = serverPipe.Close() })
	type result struct {
		c   sec.SecureConn
		err error
	}
	srvCh := make(chan result, 1)
	go func() {
		c, err := serverTP.SecureInbound(ctx, serverPipe, "")
		srvCh <- result{c, err}
	}()
	cc, cErr = clientTP.SecureOutbound(ctx, clientPipe, serverID)
	if cErr != nil {
		_ = clientPipe.Close()
	} else {
		// In TLS 1.3 the server verifies the client certificate after the
		// client has finished; read once so a server-side rejection reaches
		// the client and both sides settle.
		go func() { _, _ = cc.Read(make([]byte, 1)) }()
	}
	srv := <-srvCh
	return cc, srv.c, cErr, srv.err
}

// countingConn records the bytes read through it.
type countingConn struct {
	net.Conn
	mu   sync.Mutex
	read []byte
}

func (c *countingConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.mu.Lock()
	c.read = append(c.read, b[:n]...)
	c.mu.Unlock()
	return n, err
}

func (c *countingConn) bytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.read...)
}

func newTestKey(t *testing.T) crypto.PrivKey {
	t.Helper()
	key, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	return key
}

func newTestKeyNoT() crypto.PrivKey {
	key, _, err := crypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		panic(err)
	}
	return key
}

func peerIDOf(t *testing.T, key crypto.PrivKey) peer.ID {
	t.Helper()
	id, err := peer.IDFromPrivateKey(key)
	require.NoError(t, err)
	return id
}

// plainSelfSignedCert returns a TLS certificate without the libp2p public key
// extension.
func plainSelfSignedCert(t *testing.T) tls.Certificate {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "not-libp2p"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
}
