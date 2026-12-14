package p2p

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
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

// withPQIdentity enables /iotex-pqtls/1.0.0 (without classical fallback) and
// mutual post-quantum peer authentication.
func withPQIdentity(id PQPeerIdentityConfig) Option {
	return WithPQTLS(PQTLSOptions{PeerIdentity: &id})
}

func TestSecurityOptionsProtocolOrder(t *testing.T) {
	noop := &PQPeerIdentityConfig{
		AlgID:  1,
		PubKey: []byte{1},
		Sign:   func([]byte) ([]byte, error) { return []byte{1}, nil },
		Verify: func(peer.ID, uint32, []byte, []byte, []byte) error { return nil },
	}
	for _, tc := range []struct {
		name    string
		cfg     Config
		want    []protocol.ID
		wantErr bool
	}{
		{name: "Default", cfg: Config{SecureIO: true}, want: []protocol.ID{libp2ptls.ID, noise.ID}},
		{name: "DisableNoise", cfg: Config{SecureIO: true, DisableNoise: true}, want: []protocol.ID{libp2ptls.ID}},
		{name: "PQTLSOnly", cfg: Config{SecureIO: true, PQTLS: &PQTLSOptions{}}, want: []protocol.ID{PQTLSProtocolID}},
		{name: "PQTLSWithIdentity", cfg: Config{SecureIO: true, PQTLS: &PQTLSOptions{PeerIdentity: noop}}, want: []protocol.ID{PQTLSProtocolID}},
		{
			name: "PQTLSDualStack",
			cfg:  Config{SecureIO: true, PQTLS: &PQTLSOptions{AllowClassicalFallback: true}},
			want: []protocol.ID{PQTLSProtocolID, libp2ptls.ID, noise.ID},
		},
		{
			name: "PQTLSDualStackDisableNoise",
			cfg:  Config{SecureIO: true, DisableNoise: true, PQTLS: &PQTLSOptions{AllowClassicalFallback: true}},
			want: []protocol.ID{PQTLSProtocolID, libp2ptls.ID},
		},
		{name: "PQTLSWithoutSecureIO", cfg: Config{PQTLS: &PQTLSOptions{}}, wantErr: true},
		{name: "DisableNoiseWithoutSecureIO", cfg: Config{DisableNoise: true}, wantErr: true},
		{name: "NegativeInboundQuota", cfg: Config{SecureIO: true, PQTLS: &PQTLSOptions{MaxConcurrentInboundAuth: -1}}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			_, ids, err := securityOptions(&cfg, newPQPeerRegistry())
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, ids)
		})
	}
}

// TestDefaultTLSNegotiatesX25519MLKEM768 checks that the unchanged default
// security stack (/tls/1.0.0 from go-libp2p) negotiates the X25519MLKEM768
// hybrid key exchange under Go 1.26, while still accepting classical peers.
func TestDefaultTLSNegotiatesX25519MLKEM768(t *testing.T) {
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
	hA, err := NewHost(ctx, Port(0), SecureIO(), MasterKey(t.Name()+"-A"))
	require.NoError(t, err)
	defer func() { require.NoError(t, hA.Close()) }()
	tcpAddr := extractTCPAddr(t, hA.Addresses())

	t.Run("DefaultHostWithGoDefaultCurves", func(t *testing.T) {
		tlsConn, err := dialRawSecure(ctx, tcpAddr, hA.host.ID(), libp2ptls.ID, nil, 3*time.Second)
		require.NoError(t, err)
		defer tlsConn.Close()
		state := tlsConn.ConnectionState()
		require.Equal(t, uint16(tls.VersionTLS13), state.Version)
		require.Equal(t, tls.X25519MLKEM768, state.CurveID)
	})

	t.Run("DefaultHostStillAcceptsClassicalX25519Peer", func(t *testing.T) {
		tlsConn, err := dialRawSecure(ctx, tcpAddr, hA.host.ID(), libp2ptls.ID, []tls.CurveID{tls.X25519}, 3*time.Second)
		require.NoError(t, err)
		defer tlsConn.Close()
		require.Equal(t, tls.X25519, tlsConn.ConnectionState().CurveID)
	})

	t.Run("DefaultHostsConnectOverTLS", func(t *testing.T) {
		hB, err := NewHost(ctx, Port(0), SecureIO(), MasterKey(t.Name()+"-B"))
		require.NoError(t, err)
		defer func() { require.NoError(t, hB.Close()) }()
		require.NoError(t, hB.Connect(ctx, hA.Info()))
		require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, hB, hA.host.ID()))
		require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, hA, hB.host.ID()))
		_, ok := hB.PeerPQIdentity(hA.host.ID())
		require.False(t, ok)
	})

	t.Run("DefaultHostStillAcceptsNoiseOnlyPeer", func(t *testing.T) {
		nh := newPlainLibp2pHost(t, libp2p.Security(noise.ID, noise.New))
		require.NoError(t, nh.Connect(ctx, hA.Info()))
		require.Equal(t, protocol.ID(noise.ID), securityProtocolTo(t, hA, nh.ID()))
	})
}

func TestDisableNoise(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hTLS, err := NewHost(ctx, Port(0), SecureIO(), DisableNoise(), MasterKey(t.Name()+"-tls-only"))
	require.NoError(t, err)
	defer func() { require.NoError(t, hTLS.Close()) }()
	tcpAddr := extractTCPAddr(t, hTLS.Addresses())

	t.Run("AcceptsDefaultTLSPeers", func(t *testing.T) {
		in, err := NewHost(ctx, Port(0), SecureIO(), MasterKey(t.Name()+"-in"))
		require.NoError(t, err)
		defer func() { require.NoError(t, in.Close()) }()
		out, err := NewHost(ctx, Port(0), SecureIO(), MasterKey(t.Name()+"-out"))
		require.NoError(t, err)
		defer func() { require.NoError(t, out.Close()) }()

		require.NoError(t, in.Connect(ctx, hTLS.Info()))
		require.NoError(t, hTLS.Connect(ctx, out.Info()))
		require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, hTLS, in.host.ID()))
		require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, hTLS, out.host.ID()))
	})

	t.Run("NegotiatesX25519MLKEM768", func(t *testing.T) {
		tlsConn, err := dialRawSecure(ctx, tcpAddr, hTLS.host.ID(), libp2ptls.ID, nil, 3*time.Second)
		require.NoError(t, err)
		defer tlsConn.Close()
		require.Equal(t, tls.X25519MLKEM768, tlsConn.ConnectionState().CurveID)
	})

	t.Run("RejectsNoiseOnlyPeers", func(t *testing.T) {
		nh := newPlainLibp2pHost(t, libp2p.Security(noise.ID, noise.New))
		dialCtx, dialCancel := context.WithTimeout(ctx, 3*time.Second)
		defer dialCancel()
		require.Error(t, nh.Connect(dialCtx, hTLS.Info()))
		require.Error(t, hTLS.Connect(dialCtx, peer.AddrInfo{ID: nh.ID(), Addrs: nh.Addrs()}))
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

func TestBuildPQBindingContextDeterminism(t *testing.T) {
	a := peer.ID("peer-ab")
	b := peer.ID("peer-c")
	c1 := buildPQBindingContext(a, b, "client")
	c2 := buildPQBindingContext(a, b, "client")
	require.Equal(t, c1, c2)

	// Length prefixes prevent boundary ambiguity: ("peer-ab","peer-c") vs ("peer-a","bpeer-c")
	ambig := buildPQBindingContext(peer.ID("peer-a"), peer.ID("bpeer-c"), "client")
	require.NotEqual(t, c1, ambig)

	// Role separation and peer ordering separation
	require.NotEqual(t, c1, buildPQBindingContext(a, b, "server"))
	require.NotEqual(t, c1, buildPQBindingContext(b, a, "client"))
}

func TestPQAuthFrameCodecAndBounds(t *testing.T) {
	pub := []byte("pq-pubkey-1234")
	sig := []byte("pq-sig-5678")
	encoded, err := encodePQAuthFrame(42, pub, sig)
	require.NoError(t, err)

	algID, decPub, decSig, err := readPQAuthFrame(bytes.NewReader(encoded))
	require.NoError(t, err)
	require.Equal(t, uint32(42), algID)
	require.Equal(t, pub, decPub)
	require.Equal(t, sig, decSig)

	// Maximum permitted payload fits within the 64 KiB wire frame
	maxSig := make([]byte, maxPQAuthPayloadLen-minPQAuthPayloadLen-len(pub))
	maxEncoded, err := encodePQAuthFrame(1, pub, maxSig)
	require.NoError(t, err)
	require.Equal(t, maxPQAuthFrameSize, len(maxEncoded))
	_, _, _, err = readPQAuthFrame(bytes.NewReader(maxEncoded))
	require.NoError(t, err)

	// Exceeding 64 KiB fails both encode and decode before allocating
	tooBigSig := make([]byte, len(maxSig)+1)
	_, err = encodePQAuthFrame(1, pub, tooBigSig)
	require.ErrorIs(t, err, errPQFrameTooLarge)

	var oversizedHdr [4]byte
	binary.BigEndian.PutUint32(oversizedHdr[:], maxPQAuthPayloadLen+1)
	_, _, _, err = readPQAuthFrame(bytes.NewReader(oversizedHdr[:]))
	require.ErrorIs(t, err, errPQFrameTooLarge)

	// Empty fields rejected
	_, err = encodePQAuthFrame(1, nil, sig)
	require.ErrorIs(t, err, errInvalidPQFrame)
	_, err = encodePQAuthFrame(1, pub, nil)
	require.ErrorIs(t, err, errInvalidPQFrame)

	// Payload smaller than minimum header rejected
	var tinyHdr [4]byte
	binary.BigEndian.PutUint32(tinyHdr[:], minPQAuthPayloadLen-1)
	_, _, _, err = readPQAuthFrame(bytes.NewReader(tinyHdr[:]))
	require.ErrorIs(t, err, errInvalidPQFrame)

	// Mismatched inner field lengths rejected
	badFrame := slices.Clone(encoded)
	binary.BigEndian.PutUint32(badFrame[8:12], uint32(len(pub)+1))
	_, _, _, err = readPQAuthFrame(bytes.NewReader(badFrame))
	require.ErrorIs(t, err, errInvalidPQFrame)
}

func TestPQTLSConnectGossipUnicast(t *testing.T) {
	runPair := func(t *testing.T, optsA, optsB []Option, wantSecurity protocol.ID) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		baseA := []Option{Port(0), SecureIO(), Gossip(), MasterKey(t.Name() + "-A")}
		baseB := []Option{Port(0), SecureIO(), Gossip(), MasterKey(t.Name() + "-B")}
		hA, err := NewHost(ctx, append(baseA, optsA...)...)
		require.NoError(t, err)
		defer func() { require.NoError(t, hA.Close()) }()

		hB, err := NewHost(ctx, append(baseB, optsB...)...)
		require.NoError(t, err)
		defer func() { require.NoError(t, hB.Close()) }()

		var (
			uniA atomic.Int32
			uniB atomic.Int32
			bcB  atomic.Int32
		)
		require.NoError(t, hA.AddUnicastPubSub("pq-uni", func(_ context.Context, _ peer.AddrInfo, data []byte) error {
			if string(data) == "hello-A" {
				uniA.Add(1)
			}
			return nil
		}))
		require.NoError(t, hB.AddUnicastPubSub("pq-uni", func(_ context.Context, _ peer.AddrInfo, data []byte) error {
			if string(data) == "hello-B" {
				uniB.Add(1)
			}
			return nil
		}))
		require.NoError(t, hA.AddBroadcastPubSub(ctx, "pq-bc", nil, func(_ context.Context, _ peer.ID, _ []byte) error {
			return nil
		}))
		require.NoError(t, hB.AddBroadcastPubSub(ctx, "pq-bc", nil, func(_ context.Context, from peer.ID, data []byte) error {
			if from == hA.host.ID() && string(data) == "gossip-pq" {
				bcB.Add(1)
			}
			return nil
		}))

		require.NoError(t, hA.Connect(ctx, hB.Info()))
		require.Equal(t, wantSecurity, securityProtocolTo(t, hA, hB.host.ID()))
		require.Equal(t, wantSecurity, securityProtocolTo(t, hB, hA.host.ID()))

		infoBOnA, okA := hA.PeerPQIdentity(hB.host.ID())
		infoAOnB, okB := hB.PeerPQIdentity(hA.host.ID())
		if wantSecurity == PQTLSProtocolID {
			require.True(t, okA)
			require.True(t, okB)
			require.Equal(t, PQTLSProtocolID, infoBOnA.ProtocolID)
			require.Equal(t, PQTLSProtocolID, infoAOnB.ProtocolID)
			require.Equal(t, tls.X25519MLKEM768, infoBOnA.CurveID)
			require.Equal(t, tls.X25519MLKEM768, infoAOnB.CurveID)
			require.False(t, infoBOnA.PQAuthenticated)
			require.False(t, infoAOnB.PQAuthenticated)
		} else {
			require.False(t, okA)
			require.False(t, okB)
		}

		require.NoError(t, hA.Unicast(ctx, hB.Info(), "pq-uni", []byte("hello-B")))
		require.NoError(t, hB.Unicast(ctx, hA.Info(), "pq-uni", []byte("hello-A")))
		require.NoError(t, waitUntil(20*time.Millisecond, 3*time.Second, func() bool {
			return uniA.Load() == 1 && uniB.Load() == 1
		}))

		// Allow GossipSub mesh subscription propagation, then broadcast
		require.NoError(t, waitUntil(50*time.Millisecond, 5*time.Second, func() bool {
			_ = hA.Broadcast(ctx, "pq-bc", []byte("gossip-pq"))
			return bcB.Load() >= 1
		}))
	}

	pqOnly := []Option{WithPQTLS(PQTLSOptions{})}
	dualStack := []Option{WithPQTLS(PQTLSOptions{AllowClassicalFallback: true})}
	dualStackNoNoise := []Option{WithPQTLS(PQTLSOptions{AllowClassicalFallback: true}), DisableNoise()}

	t.Run("PQTLSOnly", func(t *testing.T) {
		runPair(t, pqOnly, pqOnly, PQTLSProtocolID)
	})
	t.Run("DualStackPrefersPQTLS", func(t *testing.T) {
		runPair(t, dualStack, dualStack, PQTLSProtocolID)
	})
	t.Run("DualStackAndPQOnly", func(t *testing.T) {
		runPair(t, dualStack, pqOnly, PQTLSProtocolID)
	})
	t.Run("DualStackFallsBackToLegacyTLS", func(t *testing.T) {
		runPair(t, dualStack, nil, libp2ptls.ID)
	})
	t.Run("LegacyDialsDualStack", func(t *testing.T) {
		runPair(t, nil, dualStack, libp2ptls.ID)
	})
	t.Run("DualStackDisableNoiseFallsBackToLegacyTLS", func(t *testing.T) {
		runPair(t, dualStackNoNoise, nil, libp2ptls.ID)
	})

	t.Run("PQOnlyRejectsLegacyHost", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		pqHost, err := NewHost(ctx, Port(0), WithPQTLS(PQTLSOptions{}), MasterKey("pq-only"))
		require.NoError(t, err)
		defer func() { require.NoError(t, pqHost.Close()) }()

		classicalHost, err := NewHost(ctx, Port(0), SecureIO(), MasterKey("classical-only"))
		require.NoError(t, err)
		defer func() { require.NoError(t, classicalHost.Close()) }()

		dialCtx, dialCancel := context.WithTimeout(ctx, 2*time.Second)
		defer dialCancel()
		require.Error(t, pqHost.Connect(dialCtx, classicalHost.Info()))
		require.Error(t, classicalHost.Connect(dialCtx, pqHost.Info()))
	})

	for name, opts := range map[string][]Option{
		"PQOnlyRejectsNoiseOnlyPeer":                pqOnly,
		"DualStackDisableNoiseRejectsNoiseOnlyPeer": dualStackNoNoise,
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			h, err := NewHost(ctx, append([]Option{Port(0), MasterKey(t.Name())}, opts...)...)
			require.NoError(t, err)
			defer func() { require.NoError(t, h.Close()) }()

			nh := newPlainLibp2pHost(t, libp2p.Security(noise.ID, noise.New))
			dialCtx, dialCancel := context.WithTimeout(ctx, 3*time.Second)
			defer dialCancel()
			require.Error(t, nh.Connect(dialCtx, h.Info()))
			require.Error(t, h.Connect(dialCtx, peer.AddrInfo{ID: nh.ID(), Addrs: nh.Addrs()}))
		})
	}

	t.Run("DualStackAcceptsNoiseOnlyPeer", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		h, err := NewHost(ctx, append([]Option{Port(0), MasterKey(t.Name())}, dualStack...)...)
		require.NoError(t, err)
		defer func() { require.NoError(t, h.Close()) }()

		nh := newPlainLibp2pHost(t, libp2p.Security(noise.ID, noise.New))
		require.NoError(t, nh.Connect(ctx, h.Info()))
		require.Equal(t, protocol.ID(noise.ID), securityProtocolTo(t, h, nh.ID()))
	})
}

type testPQKeys struct {
	algID uint32
	pubs  map[peer.ID]ed25519.PublicKey
}

func (k *testPQKeys) verify(peerID peer.ID, gotAlg uint32, gotPub, msg, sig []byte) error {
	if gotAlg != k.algID {
		return fmt.Errorf("unexpected algID %d", gotAlg)
	}
	wantPub, ok := k.pubs[peerID]
	if !ok {
		return fmt.Errorf("unknown peer %s", peerID)
	}
	if !bytes.Equal(gotPub, wantPub) {
		return errors.New("pq pubkey mismatch")
	}
	if len(msg) != pqExporterLen {
		return fmt.Errorf("unexpected channel binding len %d", len(msg))
	}
	if !ed25519.Verify(wantPub, msg, sig) {
		return errors.New("invalid pq signature")
	}
	return nil
}

func mustPeerIDForMasterKey(t *testing.T, masterKey string) peer.ID {
	t.Helper()
	key, _, err := generateKeyPair(masterKey)
	require.NoError(t, err)
	id, err := peer.IDFromPrivateKey(key)
	require.NoError(t, err)
	return id
}

func TestPQPeerIdentityMutualAuth(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const algID uint32 = 0x505101
	pubA, privA, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	pubB, privB, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	keys := &testPQKeys{algID: algID, pubs: map[peer.ID]ed25519.PublicKey{
		mustPeerIDForMasterKey(t, "pq-auth-A"): pubA,
		mustPeerIDForMasterKey(t, "pq-auth-B"): pubB,
	}}

	hA, err := NewHost(ctx, Port(0), MasterKey("pq-auth-A"), withPQIdentity(PQPeerIdentityConfig{
		AlgID:  algID,
		PubKey: pubA,
		Sign:   func(msg []byte) ([]byte, error) { return ed25519.Sign(privA, msg), nil },
		Verify: keys.verify,
	}))
	require.NoError(t, err)
	defer func() { require.NoError(t, hA.Close()) }()

	hB, err := NewHost(ctx, Port(0), MasterKey("pq-auth-B"), withPQIdentity(PQPeerIdentityConfig{
		AlgID:  algID,
		PubKey: pubB,
		Sign:   func(msg []byte) ([]byte, error) { return ed25519.Sign(privB, msg), nil },
		Verify: keys.verify,
	}))
	require.NoError(t, err)
	defer func() { require.NoError(t, hB.Close()) }()

	var received atomic.Int32
	require.NoError(t, hB.AddUnicastPubSub("pq-auth-uni", func(_ context.Context, from peer.AddrInfo, data []byte) error {
		info, ok := hB.PeerPQIdentity(from.ID)
		if ok && info.PQAuthenticated && info.CurveID == tls.X25519MLKEM768 && string(data) == "authenticated" {
			received.Add(1)
		}
		return nil
	}))

	require.NoError(t, hA.Connect(ctx, hB.Info()))

	infoB, ok := hA.PeerPQIdentity(hB.host.ID())
	require.True(t, ok)
	require.True(t, infoB.PQAuthenticated)
	require.Equal(t, tls.X25519MLKEM768, infoB.CurveID)
	require.Equal(t, algID, infoB.AlgID)
	require.Equal(t, []byte(pubB), infoB.PQPubKey)
	require.False(t, infoB.VerifiedAt.IsZero())

	infoA, ok := hB.PeerPQIdentity(hA.host.ID())
	require.True(t, ok)
	require.True(t, infoA.PQAuthenticated)
	require.Equal(t, tls.X25519MLKEM768, infoA.CurveID)
	require.Equal(t, algID, infoA.AlgID)
	require.Equal(t, []byte(pubA), infoA.PQPubKey)

	require.NoError(t, hA.Unicast(ctx, hB.Info(), "pq-auth-uni", []byte("authenticated")))
	require.NoError(t, waitUntil(20*time.Millisecond, 3*time.Second, func() bool {
		return received.Load() == 1
	}))

	// Disconnecting clears peer PQ state
	require.NoError(t, hA.host.Network().ClosePeer(hB.host.ID()))
	require.NoError(t, waitUntil(20*time.Millisecond, 3*time.Second, func() bool {
		_, okA := hA.PeerPQIdentity(hB.host.ID())
		_, okB := hB.PeerPQIdentity(hA.host.ID())
		return !okA && !okB
	}))
}

func TestPQPeerIdentityWithoutFallbackRejectsClassical(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	// Without AllowClassicalFallback, neither /tls/1.0.0 nor /noise may be used
	// to bypass PQ identity verification.
	pqHost, err := NewHost(ctx, Port(0), MasterKey("pq-no-downgrade"), withPQIdentity(PQPeerIdentityConfig{
		AlgID:  1,
		PubKey: pub,
		Sign:   func(msg []byte) ([]byte, error) { return ed25519.Sign(priv, msg), nil },
		Verify: func(peer.ID, uint32, []byte, []byte, []byte) error { return nil },
	}))
	require.NoError(t, err)
	defer func() { require.NoError(t, pqHost.Close()) }()

	classicalHost, err := NewHost(ctx, Port(0), SecureIO(), MasterKey("classical-bypass-attempt"))
	require.NoError(t, err)
	defer func() { require.NoError(t, classicalHost.Close()) }()

	dialCtx, dialCancel := context.WithTimeout(ctx, 2*time.Second)
	defer dialCancel()
	require.Error(t, classicalHost.Connect(dialCtx, pqHost.Info()))
	require.Error(t, pqHost.Connect(dialCtx, classicalHost.Info()))

	nh := newPlainLibp2pHost(t, libp2p.Security(noise.ID, noise.New))
	require.Error(t, nh.Connect(dialCtx, pqHost.Info()))
}

// TestPQPeerIdentityDualStackRollingUpgrade models a rolling upgrade: upgraded
// nodes authenticate each other with PQ identities over /iotex-pqtls/1.0.0 and
// keep talking to legacy nodes over /tls/1.0.0.
func TestPQPeerIdentityDualStackRollingUpgrade(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const algID uint32 = 21
	pubA, privA, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	pubB, privB, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	keys := &testPQKeys{algID: algID, pubs: map[peer.ID]ed25519.PublicKey{
		mustPeerIDForMasterKey(t, "rolling-A"): pubA,
		mustPeerIDForMasterKey(t, "rolling-B"): pubB,
	}}
	upgraded := func(master string, pub ed25519.PublicKey, priv ed25519.PrivateKey) *Host {
		h, err := NewHost(ctx, Port(0), MasterKey(master), DisableNoise(), WithPQTLS(PQTLSOptions{
			AllowClassicalFallback: true,
			PeerIdentity: &PQPeerIdentityConfig{
				AlgID:  algID,
				PubKey: pub,
				Sign:   func(msg []byte) ([]byte, error) { return ed25519.Sign(priv, msg), nil },
				Verify: keys.verify,
			},
		}))
		require.NoError(t, err)
		return h
	}
	hA := upgraded("rolling-A", pubA, privA)
	defer func() { require.NoError(t, hA.Close()) }()
	hB := upgraded("rolling-B", pubB, privB)
	defer func() { require.NoError(t, hB.Close()) }()
	legacy, err := NewHost(ctx, Port(0), SecureIO(), MasterKey("rolling-legacy"))
	require.NoError(t, err)
	defer func() { require.NoError(t, legacy.Close()) }()

	require.NoError(t, hA.Connect(ctx, hB.Info()))
	require.Equal(t, PQTLSProtocolID, securityProtocolTo(t, hA, hB.host.ID()))
	info, ok := hA.PeerPQIdentity(hB.host.ID())
	require.True(t, ok)
	require.True(t, info.PQAuthenticated)
	require.Equal(t, []byte(pubB), info.PQPubKey)
	info, ok = hB.PeerPQIdentity(hA.host.ID())
	require.True(t, ok)
	require.True(t, info.PQAuthenticated)

	require.NoError(t, legacy.Connect(ctx, hA.Info()))
	require.NoError(t, hB.Connect(ctx, legacy.Info()))
	require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, hA, legacy.host.ID()))
	require.Equal(t, protocol.ID(libp2ptls.ID), securityProtocolTo(t, hB, legacy.host.ID()))
	_, ok = hA.PeerPQIdentity(legacy.host.ID())
	require.False(t, ok)
	_, ok = hB.PeerPQIdentity(legacy.host.ID())
	require.False(t, ok)
}

func TestPQTLSOptionValidation(t *testing.T) {
	ctx := context.Background()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	sign := func(msg []byte) ([]byte, error) { return ed25519.Sign(priv, msg), nil }
	verify := func(peer.ID, uint32, []byte, []byte, []byte) error { return nil }

	_, err = NewHost(ctx, Port(0), withPQIdentity(PQPeerIdentityConfig{AlgID: 1, PubKey: pub, Verify: verify}))
	require.Error(t, err)
	_, err = NewHost(ctx, Port(0), withPQIdentity(PQPeerIdentityConfig{AlgID: 1, PubKey: pub, Sign: sign}))
	require.Error(t, err)
	_, err = NewHost(ctx, Port(0), withPQIdentity(PQPeerIdentityConfig{AlgID: 1, Sign: sign, Verify: verify}))
	require.Error(t, err)
	_, err = NewHost(ctx, Port(0), WithPQTLS(PQTLSOptions{MaxConcurrentInboundAuth: -3}))
	require.Error(t, err)

	// Explicitly turning off SecureIO after WithPQTLS must fail cleanly
	_, err = NewHost(ctx, Port(0), WithPQTLS(PQTLSOptions{}), func(cfg *Config) error {
		cfg.SecureIO = false
		return nil
	})
	require.Error(t, err)
	_, err = NewHost(ctx, Port(0), DisableNoise())
	require.Error(t, err)

	// Options are copied: mutating the caller's struct after NewHost has no effect.
	idCfg := &PQPeerIdentityConfig{AlgID: 1, PubKey: slices.Clone([]byte(pub)), Sign: sign, Verify: verify}
	h, err := NewHost(ctx, Port(0), MasterKey(t.Name()), WithPQTLS(PQTLSOptions{PeerIdentity: idCfg}))
	require.NoError(t, err)
	defer func() { require.NoError(t, h.Close()) }()
	idCfg.PubKey[0] ^= 0xFF
	require.Equal(t, []byte(pub), h.cfg.PQTLS.PeerIdentity.PubKey)
}

func TestPQPeerIdentityRejectsReplayFromDifferentTLSSession(t *testing.T) {
	const algID uint32 = 7
	pubClient, privClient, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	pubServer, privServer, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	idClient := mustPeerIDForMasterKey(t, "replay-client")
	idServer := mustPeerIDForMasterKey(t, "replay-server")
	keys := &testPQKeys{algID: algID, pubs: map[peer.ID]ed25519.PublicKey{
		idClient: pubClient,
		idServer: pubServer,
	}}

	t.Run("ClientReplayRejectedByServer", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var (
			mu          sync.Mutex
			capturedSig []byte
			replayMode  bool
		)
		serverHost, err := NewHost(ctx, Port(0), MasterKey("replay-server"), withPQIdentity(PQPeerIdentityConfig{
			AlgID:  algID,
			PubKey: pubServer,
			Sign:   func(msg []byte) ([]byte, error) { return ed25519.Sign(privServer, msg), nil },
			Verify: keys.verify,
		}))
		require.NoError(t, err)
		defer func() { require.NoError(t, serverHost.Close()) }()

		makeClient := func() *Host {
			h, err := NewHost(ctx, Port(0), MasterKey("replay-client"), withPQIdentity(PQPeerIdentityConfig{
				AlgID:  algID,
				PubKey: pubClient,
				Sign: func(msg []byte) ([]byte, error) {
					mu.Lock()
					defer mu.Unlock()
					if replayMode {
						return slices.Clone(capturedSig), nil
					}
					sig := ed25519.Sign(privClient, msg)
					capturedSig = slices.Clone(sig)
					return sig, nil
				},
				Verify: keys.verify,
			}))
			require.NoError(t, err)
			return h
		}

		// Session 1: legitimate handshake captures a valid signature over ekm1
		c1 := makeClient()
		require.NoError(t, c1.Connect(ctx, serverHost.Info()))
		mu.Lock()
		require.NotEmpty(t, capturedSig)
		mu.Unlock()
		require.NoError(t, c1.Close())

		require.NoError(t, waitUntil(20*time.Millisecond, 3*time.Second, func() bool {
			_, ok := serverHost.PeerPQIdentity(idClient)
			return !ok
		}))

		// Session 2: same peer IDs, fresh TLS session, replayed Session 1 signature
		mu.Lock()
		replayMode = true
		mu.Unlock()

		c2 := makeClient()
		defer func() { require.NoError(t, c2.Close()) }()
		dialCtx, dialCancel := context.WithTimeout(ctx, 3*time.Second)
		defer dialCancel()
		require.Error(t, c2.Connect(dialCtx, serverHost.Info()))
		_, ok := serverHost.PeerPQIdentity(idClient)
		require.False(t, ok)
	})

	t.Run("ServerReplayRejectedByClient", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var (
			mu          sync.Mutex
			capturedSig []byte
			replayMode  bool
		)
		serverHost, err := NewHost(ctx, Port(0), MasterKey("replay-server"), withPQIdentity(PQPeerIdentityConfig{
			AlgID:  algID,
			PubKey: pubServer,
			Sign: func(msg []byte) ([]byte, error) {
				mu.Lock()
				defer mu.Unlock()
				if replayMode {
					return slices.Clone(capturedSig), nil
				}
				sig := ed25519.Sign(privServer, msg)
				capturedSig = slices.Clone(sig)
				return sig, nil
			},
			Verify: keys.verify,
		}))
		require.NoError(t, err)
		defer func() { require.NoError(t, serverHost.Close()) }()

		makeClient := func() *Host {
			h, err := NewHost(ctx, Port(0), MasterKey("replay-client"), withPQIdentity(PQPeerIdentityConfig{
				AlgID:  algID,
				PubKey: pubClient,
				Sign:   func(msg []byte) ([]byte, error) { return ed25519.Sign(privClient, msg), nil },
				Verify: keys.verify,
			}))
			require.NoError(t, err)
			return h
		}

		c1 := makeClient()
		require.NoError(t, c1.Connect(ctx, serverHost.Info()))
		mu.Lock()
		require.NotEmpty(t, capturedSig)
		mu.Unlock()
		require.NoError(t, c1.Close())

		require.NoError(t, waitUntil(20*time.Millisecond, 3*time.Second, func() bool {
			_, ok := serverHost.PeerPQIdentity(idClient)
			return !ok
		}))

		mu.Lock()
		replayMode = true
		mu.Unlock()

		c2 := makeClient()
		defer func() { require.NoError(t, c2.Close()) }()
		dialCtx, dialCancel := context.WithTimeout(ctx, 3*time.Second)
		defer dialCancel()
		require.Error(t, c2.Connect(dialCtx, serverHost.Info()))
		_, ok := c2.PeerPQIdentity(idServer)
		require.False(t, ok)
		_, okServer := serverHost.PeerPQIdentity(idClient)
		require.False(t, okServer)
	})
}

func TestPQTLSRejectsClassicalOnlyX25519(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pqHost, err := NewHost(ctx, Port(0), WithPQTLS(PQTLSOptions{AllowClassicalFallback: true}), MasterKey("pq-host"))
	require.NoError(t, err)
	defer func() { require.NoError(t, pqHost.Close()) }()
	tcpAddr := extractTCPAddr(t, pqHost.Addresses())

	// Inbound: negotiating /iotex-pqtls/1.0.0 and then offering only classical
	// X25519 fails, even though the host allows classical fallback protocols.
	_, err = dialRawSecure(ctx, tcpAddr, pqHost.host.ID(), PQTLSProtocolID, []tls.CurveID{tls.X25519}, 3*time.Second)
	require.Error(t, err)

	// Outbound: the PQ-TLS transport rejects a classical-only TLS 1.3 server.
	clientKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	serverKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	serverID, err := peer.IDFromPrivateKey(serverKey)
	require.NoError(t, err)
	serverIdentity, err := libp2ptls.NewIdentity(serverKey)
	require.NoError(t, err)

	clientPipe, serverPipe := net.Pipe()
	defer clientPipe.Close()
	defer serverPipe.Close()

	clientTP, err := newPQTLSTransport(PQTLSProtocolID, clientKey, testMuxers, pqTLSOptions{})
	require.NoError(t, err)

	errCh := make(chan error, 1)
	go func() {
		cfg, _ := serverIdentity.ConfigForPeer("")
		cfg.MinVersion = tls.VersionTLS13
		cfg.CurvePreferences = []tls.CurveID{tls.X25519}
		cfg.NextProtos = []string{"/yamux/2.0.0", "libp2p"}
		errCh <- tls.Server(serverPipe, cfg).HandshakeContext(ctx)
	}()

	dialCtx, dialCancel := context.WithTimeout(ctx, 2*time.Second)
	defer dialCancel()
	_, outErr := clientTP.SecureOutbound(dialCtx, clientPipe, serverID)
	require.Error(t, outErr)
	require.Error(t, <-errCh)
}

func TestPQAuthRejectsOversizedAndForgedFrames(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const algID uint32 = 9
	pubHost, privHost, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	pubClient, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	host, err := NewHost(ctx, Port(0), MasterKey("frame-test-host"), withPQIdentity(PQPeerIdentityConfig{
		AlgID:  algID,
		PubKey: pubHost,
		Sign:   func(msg []byte) ([]byte, error) { return ed25519.Sign(privHost, msg), nil },
		Verify: func(_ peer.ID, gotAlg uint32, gotPub, msg, sig []byte) error {
			if gotAlg != algID || !bytes.Equal(gotPub, pubClient) || !ed25519.Verify(pubClient, msg, sig) {
				return errors.New("forged pq auth frame")
			}
			return nil
		},
		HandshakeTimeout: 2 * time.Second,
	}))
	require.NoError(t, err)
	defer func() { require.NoError(t, host.Close()) }()

	tcpAddr := extractTCPAddr(t, host.Addresses())

	dialAndHandshakeTLS := func(t *testing.T) (*tls.Conn, peer.ID) {
		t.Helper()
		tlsConn, clientID, err := dialRawPQTLS(ctx, tcpAddr, host.host.ID(), 3*time.Second)
		require.NoError(t, err)
		t.Cleanup(func() { _ = tlsConn.Close() })
		return tlsConn, clientID
	}

	assertRejectedAndClosed := func(t *testing.T, tlsConn *tls.Conn, clientID peer.ID) {
		t.Helper()
		var buf [1]byte
		_, err := io.ReadFull(tlsConn, buf[:])
		require.Error(t, err)
		_, ok := host.PeerPQIdentity(clientID)
		require.False(t, ok)
	}

	t.Run("OversizedFrame", func(t *testing.T) {
		tlsConn, clientID := dialAndHandshakeTLS(t)
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], maxPQAuthPayloadLen+1)
		require.NoError(t, writeFull(tlsConn, hdr[:]))
		assertRejectedAndClosed(t, tlsConn, clientID)
	})

	t.Run("TruncatedTinyHeader", func(t *testing.T) {
		tlsConn, clientID := dialAndHandshakeTLS(t)
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], 4)
		require.NoError(t, writeFull(tlsConn, hdr[:]))
		assertRejectedAndClosed(t, tlsConn, clientID)
	})

	t.Run("ForgedSignature", func(t *testing.T) {
		tlsConn, clientID := dialAndHandshakeTLS(t)
		forgedSig := bytes.Repeat([]byte{0xAA}, ed25519.SignatureSize)
		frame, err := encodePQAuthFrame(algID, pubClient, forgedSig)
		require.NoError(t, err)
		require.NoError(t, writeFull(tlsConn, frame))
		assertRejectedAndClosed(t, tlsConn, clientID)
	})

	t.Run("ContextCancellationOnStalledPeer", func(t *testing.T) {
		clientKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
		require.NoError(t, err)
		serverKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
		require.NoError(t, err)
		serverID, err := peer.IDFromPrivateKey(serverKey)
		require.NoError(t, err)

		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)

		clientPipe, serverPipe := net.Pipe()
		defer clientPipe.Close()
		defer serverPipe.Close()

		clientTP, err := newPQTLSTransport(PQTLSProtocolID, clientKey, testMuxers, pqTLSOptions{
			pqIdentity: &PQPeerIdentityConfig{
				AlgID:            1,
				PubKey:           pub,
				Sign:             func(msg []byte) ([]byte, error) { return ed25519.Sign(priv, msg), nil },
				Verify:           func(peer.ID, uint32, []byte, []byte, []byte) error { return nil },
				HandshakeTimeout: 5 * time.Second,
			},
		})
		require.NoError(t, err)

		// Server completes the X25519MLKEM768 TLS handshake, then stalls without sending its PQ frame
		serverIdentity, err := libp2ptls.NewIdentity(serverKey)
		require.NoError(t, err)
		srvDone := make(chan error, 1)
		go func() {
			cfg, _ := serverIdentity.ConfigForPeer("")
			cfg.MinVersion = tls.VersionTLS13
			cfg.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
			cfg.NextProtos = []string{"/yamux/2.0.0", "libp2p"}
			srv := tls.Server(serverPipe, cfg)
			if err := srv.HandshakeContext(ctx); err != nil {
				srvDone <- err
				return
			}
			// Drain the client frame so the client waits for the server frame, then stall
			_, _, _, err := readPQAuthFrame(srv)
			srvDone <- err
		}()

		stallCtx, stallCancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer stallCancel()
		_, err = clientTP.SecureOutbound(stallCtx, clientPipe, serverID)
		require.Error(t, err)
		require.NoError(t, <-srvDone)
	})
}

func TestPQAuthInitiatorFirstZeroResponderSignOnInvalidOrStalledInitiator(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const algID uint32 = 11
	pubHost, privHost, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	pubClient, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	var (
		responderSignCount   atomic.Int32
		responderVerifyCount atomic.Int32
	)
	host, err := NewHost(ctx, Port(0), MasterKey("initiator-first-responder"), withPQIdentity(PQPeerIdentityConfig{
		AlgID:  algID,
		PubKey: pubHost,
		Sign: func(msg []byte) ([]byte, error) {
			responderSignCount.Add(1)
			return ed25519.Sign(privHost, msg), nil
		},
		Verify: func(_ peer.ID, gotAlg uint32, gotPub, msg, sig []byte) error {
			responderVerifyCount.Add(1)
			if gotAlg != algID || !bytes.Equal(gotPub, pubClient) || !ed25519.Verify(pubClient, msg, sig) {
				return errors.New("invalid initiator pq signature")
			}
			return nil
		},
		HandshakeTimeout:   5 * time.Second,
		PreAuthReadTimeout: 150 * time.Millisecond,
	}))
	require.NoError(t, err)
	defer func() { require.NoError(t, host.Close()) }()

	tcpAddr := extractTCPAddr(t, host.Addresses())

	dialAndHandshake := func(t *testing.T) (*tls.Conn, peer.ID) {
		t.Helper()
		tlsConn, clientID, err := dialRawPQTLS(ctx, tcpAddr, host.host.ID(), 3*time.Second)
		require.NoError(t, err)
		t.Cleanup(func() { _ = tlsConn.Close() })
		return tlsConn, clientID
	}

	assertClosedByServer := func(t *testing.T, conn net.Conn, clientID peer.ID) {
		t.Helper()
		require.NoError(t, conn.SetDeadline(time.Now().Add(2*time.Second)))
		var buf [1]byte
		_, err := io.ReadFull(conn, buf[:])
		require.Error(t, err)
		var netErr net.Error
		if errors.As(err, &netErr) {
			require.False(t, netErr.Timeout(), "expected server-initiated close before client read timeout, got %v", err)
		}
		if clientID != "" {
			_, ok := host.PeerPQIdentity(clientID)
			require.False(t, ok)
		}
	}

	resetCounters := func() {
		responderSignCount.Store(0)
		responderVerifyCount.Store(0)
	}

	t.Run("ForgedSignatureZeroSign", func(t *testing.T) {
		resetCounters()
		tlsConn, clientID := dialAndHandshake(t)
		forgedSig := bytes.Repeat([]byte{0x5A}, ed25519.SignatureSize)
		frame, err := encodePQAuthFrame(algID, pubClient, forgedSig)
		require.NoError(t, err)
		require.NoError(t, writeFull(tlsConn, frame))

		assertClosedByServer(t, tlsConn, clientID)
		require.Equal(t, int32(1), responderVerifyCount.Load())
		require.Equal(t, int32(0), responderSignCount.Load())
	})

	t.Run("OversizedFrameZeroSign", func(t *testing.T) {
		resetCounters()
		tlsConn, clientID := dialAndHandshake(t)
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], maxPQAuthPayloadLen+1)
		require.NoError(t, writeFull(tlsConn, hdr[:]))

		assertClosedByServer(t, tlsConn, clientID)
		require.Equal(t, int32(0), responderVerifyCount.Load())
		require.Equal(t, int32(0), responderSignCount.Load())
	})

	t.Run("MalformedFrameZeroSign", func(t *testing.T) {
		resetCounters()
		tlsConn, clientID := dialAndHandshake(t)
		var bad [24]byte
		binary.BigEndian.PutUint32(bad[0:4], 20)
		binary.BigEndian.PutUint32(bad[4:8], algID)
		binary.BigEndian.PutUint32(bad[8:12], 19) // leaves no room for sigLen + sig
		require.NoError(t, writeFull(tlsConn, bad[:]))

		assertClosedByServer(t, tlsConn, clientID)
		require.Equal(t, int32(0), responderVerifyCount.Load())
		require.Equal(t, int32(0), responderSignCount.Load())
	})

	t.Run("ImmediateEOFZeroSign", func(t *testing.T) {
		resetCounters()
		tlsConn, _ := dialAndHandshake(t)
		require.NoError(t, tlsConn.Close())

		// Give the responder a brief moment to unwind the closed socket.
		require.NoError(t, waitUntil(10*time.Millisecond, 500*time.Millisecond, func() bool {
			return responderSignCount.Load() == 0
		}))
		require.Equal(t, int32(0), responderVerifyCount.Load())
		require.Equal(t, int32(0), responderSignCount.Load())
	})

	t.Run("StalledInitiatorPreAuthTimeoutZeroSign", func(t *testing.T) {
		resetCounters()
		start := time.Now()
		tlsConn, clientID := dialAndHandshake(t)
		assertClosedByServer(t, tlsConn, clientID)
		require.Less(t, time.Since(start), 1500*time.Millisecond)
		require.Equal(t, int32(0), responderVerifyCount.Load())
		require.Equal(t, int32(0), responderSignCount.Load())
	})

	t.Run("PartialFrameStallPreAuthTimeoutZeroSign", func(t *testing.T) {
		resetCounters()
		start := time.Now()
		tlsConn, clientID := dialAndHandshake(t)
		require.NoError(t, writeFull(tlsConn, []byte{0x00, 0x00}))
		assertClosedByServer(t, tlsConn, clientID)
		require.Less(t, time.Since(start), 1500*time.Millisecond)
		require.Equal(t, int32(0), responderVerifyCount.Load())
		require.Equal(t, int32(0), responderSignCount.Load())
	})

	t.Run("StalledBeforeTLSClientHelloZeroSign", func(t *testing.T) {
		resetCounters()
		start := time.Now()
		rawConn, err := net.DialTimeout("tcp", tcpAddr, 2*time.Second)
		require.NoError(t, err)
		defer func() { _ = rawConn.Close() }()
		require.NoError(t, rawConn.SetDeadline(time.Now().Add(3*time.Second)))
		selected, err := multistream.SelectOneOf([]protocol.ID{PQTLSProtocolID}, rawConn)
		require.NoError(t, err)
		require.Equal(t, PQTLSProtocolID, selected)

		assertClosedByServer(t, rawConn, "")
		require.Less(t, time.Since(start), 1500*time.Millisecond)
		require.Equal(t, int32(0), responderVerifyCount.Load())
		require.Equal(t, int32(0), responderSignCount.Load())
	})

	t.Run("StrictInitiatorFirstOrderingEventTrace", func(t *testing.T) {
		clientKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
		require.NoError(t, err)
		clientID, err := peer.IDFromPrivateKey(clientKey)
		require.NoError(t, err)
		serverKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
		require.NoError(t, err)
		serverID, err := peer.IDFromPrivateKey(serverKey)
		require.NoError(t, err)

		pubC, privC, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		pubS, privS, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)

		var (
			eventsMu sync.Mutex
			events   []string
		)
		record := func(ev string) {
			eventsMu.Lock()
			events = append(events, ev)
			eventsMu.Unlock()
		}

		clientTP, err := newPQTLSTransport(PQTLSProtocolID, clientKey, testMuxers, pqTLSOptions{
			registry: newPQPeerRegistry(),
			pqIdentity: &PQPeerIdentityConfig{
				AlgID:  algID,
				PubKey: pubC,
				Sign: func(msg []byte) ([]byte, error) {
					record("client-sign")
					return ed25519.Sign(privC, msg), nil
				},
				Verify: func(pid peer.ID, gotAlg uint32, gotPub, msg, sig []byte) error {
					record("client-verify")
					if pid != serverID || gotAlg != algID || !bytes.Equal(gotPub, pubS) || !ed25519.Verify(pubS, msg, sig) {
						return errors.New("server verify failed")
					}
					return nil
				},
			},
		})
		require.NoError(t, err)

		serverReg := newPQPeerRegistry()
		serverTP, err := newPQTLSTransport(PQTLSProtocolID, serverKey, testMuxers, pqTLSOptions{
			registry: serverReg,
			pqIdentity: &PQPeerIdentityConfig{
				AlgID:  algID,
				PubKey: pubS,
				Sign: func(msg []byte) ([]byte, error) {
					record("server-sign")
					return ed25519.Sign(privS, msg), nil
				},
				Verify: func(pid peer.ID, gotAlg uint32, gotPub, msg, sig []byte) error {
					record("server-verify")
					if pid != clientID || gotAlg != algID || !bytes.Equal(gotPub, pubC) || !ed25519.Verify(pubC, msg, sig) {
						return errors.New("client verify failed")
					}
					return nil
				},
			},
		})
		require.NoError(t, err)

		clientPipe, serverPipe := net.Pipe()
		defer clientPipe.Close()
		defer serverPipe.Close()

		srvErrCh := make(chan error, 1)
		go func() {
			sc, err := serverTP.SecureInbound(ctx, serverPipe, "")
			if err == nil && sc == nil {
				err = errors.New("nil server secure conn")
			}
			srvErrCh <- err
		}()

		cc, err := clientTP.SecureOutbound(ctx, clientPipe, serverID)
		require.NoError(t, err)
		require.NotNil(t, cc)
		require.NoError(t, <-srvErrCh)

		eventsMu.Lock()
		gotEvents := slices.Clone(events)
		eventsMu.Unlock()
		require.Equal(t, []string{"client-sign", "server-verify", "server-sign", "client-verify"}, gotEvents)

		info, ok := serverReg.get(clientID)
		require.True(t, ok)
		require.True(t, info.PQAuthenticated)
	})
}

func TestPQInboundPreAuthConcurrencyQuota(t *testing.T) {
	runQuotaTest := func(t *testing.T, quota, configured int) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		const algID uint32 = 13
		pubServer, privServer, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		pubClient, privClient, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)

		goodClientMaster := fmt.Sprintf("%s-good-client", t.Name())
		keyClient, _, err := generateKeyPair(goodClientMaster)
		require.NoError(t, err)
		goodClientID, err := peer.IDFromPrivateKey(keyClient)
		require.NoError(t, err)

		var serverSignCount atomic.Int32
		serverHost, err := NewHost(ctx, Port(0), MasterKey(t.Name()+"-server"), WithPQTLS(PQTLSOptions{
			MaxConcurrentInboundAuth: configured,
			PeerIdentity: &PQPeerIdentityConfig{
				AlgID:  algID,
				PubKey: pubServer,
				Sign: func(msg []byte) ([]byte, error) {
					serverSignCount.Add(1)
					return ed25519.Sign(privServer, msg), nil
				},
				Verify: func(pid peer.ID, gotAlg uint32, gotPub, msg, sig []byte) error {
					if pid != goodClientID || gotAlg != algID || !bytes.Equal(gotPub, pubClient) || !ed25519.Verify(pubClient, msg, sig) {
						return errors.New("unauthorized client")
					}
					return nil
				},
				HandshakeTimeout:   6 * time.Second,
				PreAuthReadTimeout: 4 * time.Second,
			},
		}))
		require.NoError(t, err)
		defer func() { require.NoError(t, serverHost.Close()) }()

		tcpAddr := extractTCPAddr(t, serverHost.Addresses())

		clientIdentity := PQPeerIdentityConfig{
			AlgID:  algID,
			PubKey: pubClient,
			Sign:   func(msg []byte) ([]byte, error) { return ed25519.Sign(privClient, msg), nil },
			Verify: func(_ peer.ID, gotAlg uint32, gotPub, msg, sig []byte) error {
				if gotAlg != algID || !bytes.Equal(gotPub, pubServer) || !ed25519.Verify(pubServer, msg, sig) {
					return errors.New("server verify failed")
				}
				return nil
			},
		}

		// Saturate all inbound pre-auth slots with concurrent stalled handshakes.
		stalledConns := make([]*tls.Conn, quota)
		var (
			wg      sync.WaitGroup
			dialErr atomic.Int32
		)
		for i := 0; i < quota; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				conn, _, err := dialRawPQTLS(ctx, tcpAddr, serverHost.host.ID(), 5*time.Second)
				if err != nil {
					dialErr.Add(1)
					return
				}
				stalledConns[idx] = conn
			}(i)
		}
		wg.Wait()
		require.Equal(t, int32(0), dialErr.Load())
		t.Cleanup(func() {
			for _, c := range stalledConns {
				if c != nil {
					_ = c.Close()
				}
			}
		})

		// An excess connection is rejected immediately without the responder signing.
		start := time.Now()
		_, _, excessErr := dialRawPQTLS(ctx, tcpAddr, serverHost.host.ID(), 3*time.Second)
		require.Error(t, excessErr)
		require.Less(t, time.Since(start), time.Second)
		require.Equal(t, int32(0), serverSignCount.Load())

		// A legitimate host dial also fails while slots are saturated.
		blockedHost, err := NewHost(ctx, Port(0), MasterKey(goodClientMaster), withPQIdentity(clientIdentity))
		require.NoError(t, err)
		defer func() { require.NoError(t, blockedHost.Close()) }()

		dialCtx, dialCancel := context.WithTimeout(ctx, 2*time.Second)
		defer dialCancel()
		require.Error(t, blockedHost.Connect(dialCtx, serverHost.Info()))
		require.Equal(t, int32(0), serverSignCount.Load())

		// Close all stalled connections to release the slots.
		for i, c := range stalledConns {
			if c != nil {
				_ = c.Close()
				stalledConns[i] = nil
			}
		}

		// Probe with the transport directly until slots unwind (avoids swarm dial
		// backoff), then check a fresh legitimate host authenticates cleanly.
		probeTP, err := newPQTLSTransport(PQTLSProtocolID, keyClient, testMuxers, pqTLSOptions{pqIdentity: &clientIdentity})
		require.NoError(t, err)

		require.NoError(t, waitUntil(20*time.Millisecond, 3*time.Second, func() bool {
			rawConn, err := net.DialTimeout("tcp", tcpAddr, time.Second)
			if err != nil {
				return false
			}
			_ = rawConn.SetDeadline(time.Now().Add(2 * time.Second))
			selected, err := multistream.SelectOneOf([]protocol.ID{PQTLSProtocolID}, rawConn)
			if err != nil || selected != PQTLSProtocolID {
				_ = rawConn.Close()
				return false
			}
			sconn, err := probeTP.SecureOutbound(ctx, rawConn, serverHost.host.ID())
			if err != nil {
				_ = rawConn.Close()
				return false
			}
			_ = sconn.Close()
			return true
		}))
		require.Equal(t, int32(1), serverSignCount.Load())

		goodHost, err := NewHost(ctx, Port(0), MasterKey(goodClientMaster), withPQIdentity(clientIdentity))
		require.NoError(t, err)
		defer func() { require.NoError(t, goodHost.Close()) }()

		require.NoError(t, goodHost.Connect(ctx, serverHost.Info()))
		infoS, okS := goodHost.PeerPQIdentity(serverHost.host.ID())
		require.True(t, okS)
		require.True(t, infoS.PQAuthenticated)
		infoC, okC := serverHost.PeerPQIdentity(goodHost.host.ID())
		require.True(t, okC)
		require.True(t, infoC.PQAuthenticated)
		require.Equal(t, int32(2), serverSignCount.Load())
	}

	t.Run("ConfiguredLimitRejectsExcessAndRecovers", func(t *testing.T) {
		runQuotaTest(t, 2, 2)
	})

	t.Run("DefaultQuota32RejectsExcessAndRecovers", func(t *testing.T) {
		require.Equal(t, 32, defaultMaxConcurrentPQInboundAuth)
		runQuotaTest(t, defaultMaxConcurrentPQInboundAuth, 0)
	})
}

// dialRawSecure dials tcpAddr, negotiates proto via multistream-select and runs
// a libp2p TLS 1.3 client handshake offering the given key exchange groups
// (nil selects Go's defaults).
func dialRawSecure(ctx context.Context, tcpAddr string, remoteID peer.ID, proto protocol.ID, curves []tls.CurveID, deadline time.Duration) (*tls.Conn, error) {
	conn, _, err := dialRawSecureWithID(ctx, tcpAddr, remoteID, proto, curves, deadline)
	return conn, err
}

func dialRawSecureWithID(ctx context.Context, tcpAddr string, remoteID peer.ID, proto protocol.ID, curves []tls.CurveID, deadline time.Duration) (*tls.Conn, peer.ID, error) {
	clientKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		return nil, "", err
	}
	clientID, err := peer.IDFromPrivateKey(clientKey)
	if err != nil {
		return nil, "", err
	}
	clientIdentity, err := libp2ptls.NewIdentity(clientKey)
	if err != nil {
		return nil, "", err
	}

	rawConn, err := net.DialTimeout("tcp", tcpAddr, deadline)
	if err != nil {
		return nil, "", err
	}
	if err := rawConn.SetDeadline(time.Now().Add(deadline)); err != nil {
		_ = rawConn.Close()
		return nil, "", err
	}
	selected, err := multistream.SelectOneOf([]protocol.ID{proto}, rawConn)
	if err != nil {
		_ = rawConn.Close()
		return nil, "", err
	}
	if selected != proto {
		_ = rawConn.Close()
		return nil, "", fmt.Errorf("unexpected protocol %s", selected)
	}

	tlsCfg, _ := clientIdentity.ConfigForPeer(remoteID)
	tlsCfg.MinVersion = tls.VersionTLS13
	tlsCfg.CurvePreferences = curves
	tlsCfg.NextProtos = []string{"/yamux/2.0.0", "libp2p"}

	tlsConn := tls.Client(rawConn, tlsCfg)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = rawConn.Close()
		return nil, "", err
	}
	return tlsConn, clientID, nil
}

func dialRawPQTLS(ctx context.Context, tcpAddr string, remoteID peer.ID, deadline time.Duration) (*tls.Conn, peer.ID, error) {
	tlsConn, clientID, err := dialRawSecureWithID(ctx, tcpAddr, remoteID, PQTLSProtocolID, []tls.CurveID{tls.X25519MLKEM768}, deadline)
	if err != nil {
		return nil, "", err
	}
	if curve := tlsConn.ConnectionState().CurveID; curve != tls.X25519MLKEM768 {
		_ = tlsConn.Close()
		return nil, "", fmt.Errorf("unexpected curve %s", curve)
	}
	return tlsConn, clientID, nil
}

// newPlainLibp2pHost starts a bare go-libp2p TCP host with the given security
// option, e.g. to model a peer that only speaks /noise.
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
