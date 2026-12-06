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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	tptu "github.com/libp2p/go-libp2p/p2p/net/upgrader"
	libp2ptls "github.com/libp2p/go-libp2p/p2p/security/tls"
	"github.com/multiformats/go-multiaddr"
	"github.com/multiformats/go-multistream"
	"github.com/stretchr/testify/require"
)

func TestBuildPQBindingContextDeterminism(t *testing.T) {
	a := peer.ID("peer-ab")
	b := peer.ID("peer-c")
	c1 := buildPQBindingContext(a, b, "client")
	c2 := buildPQBindingContext(a, b, "client")
	require.Equal(t, c1, c2)

	// Length prefixes prevent boundary ambiguity: ("peer-ab","peer-c") vs ("peer-a","bpeer-c")
	ambig := buildPQBindingContext(peer.ID("peer-a"), peer.ID("bpeer-c"), "client")
	require.NotEqual(t, c1, ambig)

	// Role separation & peer ordering separation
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

	// Maximum permitted payload fits within 64 KiB total wire frame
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
	badFrame := slicesClone(encoded)
	binary.BigEndian.PutUint32(badFrame[8:12], uint32(len(pub)+1))
	_, _, _, err = readPQAuthFrame(bytes.NewReader(badFrame))
	require.ErrorIs(t, err, errInvalidPQFrame)
}

func TestPQTLSHybridAndStrictConnectGossipUnicast(t *testing.T) {
	runPair := func(t *testing.T, optsA, optsB []Option, expectPQ bool) {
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

		infoBOnA, okA := hA.PeerPQIdentity(hB.host.ID())
		infoAOnB, okB := hB.PeerPQIdentity(hA.host.ID())
		if expectPQ {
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

	t.Run("HybridPQTLS", func(t *testing.T) {
		runPair(t, []Option{WithPQTLS()}, []Option{WithPQTLS()}, true)
	})

	t.Run("StrictPQTLS", func(t *testing.T) {
		runPair(t, []Option{WithStrictPQTLS()}, []Option{WithStrictPQTLS()}, true)
	})

	t.Run("HybridFallbackToClassical", func(t *testing.T) {
		runPair(t, []Option{WithPQTLS()}, nil, false)
	})

	t.Run("StrictRejectsClassicalHost", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		strictHost, err := NewHost(ctx, Port(0), SecureIO(), WithStrictPQTLS(), MasterKey("strict-only"))
		require.NoError(t, err)
		defer func() { require.NoError(t, strictHost.Close()) }()

		classicalHost, err := NewHost(ctx, Port(0), SecureIO(), MasterKey("classical-only"))
		require.NoError(t, err)
		defer func() { require.NoError(t, classicalHost.Close()) }()

		dialCtx, dialCancel := context.WithTimeout(ctx, 2*time.Second)
		defer dialCancel()
		require.Error(t, strictHost.Connect(dialCtx, classicalHost.Info()))
		require.Error(t, classicalHost.Connect(dialCtx, strictHost.Info()))
	})
}

func TestPQPeerIdentityMutualAuth(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const algID uint32 = 0x505101
	pubA, privA, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	pubB, privB, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	keyA, _, err := generateKeyPair("pq-auth-A")
	require.NoError(t, err)
	idA, err := peer.IDFromPrivateKey(keyA)
	require.NoError(t, err)

	keyB, _, err := generateKeyPair("pq-auth-B")
	require.NoError(t, err)
	idB, err := peer.IDFromPrivateKey(keyB)
	require.NoError(t, err)

	expectedPubs := map[peer.ID]ed25519.PublicKey{
		idA: pubA,
		idB: pubB,
	}
	verifyFn := func(peerID peer.ID, gotAlg uint32, gotPub, msg, sig []byte) error {
		if gotAlg != algID {
			return fmt.Errorf("unexpected algID %d", gotAlg)
		}
		wantPub, ok := expectedPubs[peerID]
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

	hA, err := NewHost(ctx,
		Port(0),
		SecureIO(),
		WithStrictPQTLS(),
		MasterKey("pq-auth-A"),
		WithPQPeerIdentity(PQPeerIdentityConfig{
			AlgID:  algID,
			PubKey: pubA,
			Sign: func(msg []byte) ([]byte, error) {
				return ed25519.Sign(privA, msg), nil
			},
			Verify: verifyFn,
		}),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, hA.Close()) }()

	hB, err := NewHost(ctx,
		Port(0),
		SecureIO(),
		WithStrictPQTLS(),
		MasterKey("pq-auth-B"),
		WithPQPeerIdentity(PQPeerIdentityConfig{
			AlgID:  algID,
			PubKey: pubB,
			Sign: func(msg []byte) ([]byte, error) {
				return ed25519.Sign(privB, msg), nil
			},
			Verify: verifyFn,
		}),
	)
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

func TestPQPeerIdentityDisablesClassicalFallback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	// Host with WithPQTLS() + WithPQPeerIdentity() (without WithStrictPQTLS)
	// must NOT allow classical /tls/1.0.0 or /noise downgrade that bypasses Verify.
	pqHost, err := NewHost(ctx,
		Port(0),
		SecureIO(),
		WithPQTLS(),
		MasterKey("pq-no-downgrade"),
		WithPQPeerIdentity(PQPeerIdentityConfig{
			AlgID:  1,
			PubKey: pub,
			Sign:   func(msg []byte) ([]byte, error) { return ed25519.Sign(priv, msg), nil },
			Verify: func(peer.ID, uint32, []byte, []byte, []byte) error { return nil },
		}),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, pqHost.Close()) }()

	classicalHost, err := NewHost(ctx, Port(0), SecureIO(), MasterKey("classical-bypass-attempt"))
	require.NoError(t, err)
	defer func() { require.NoError(t, classicalHost.Close()) }()

	dialCtx, dialCancel := context.WithTimeout(ctx, 2*time.Second)
	defer dialCancel()
	require.Error(t, classicalHost.Connect(dialCtx, pqHost.Info()))
	require.Error(t, pqHost.Connect(dialCtx, classicalHost.Info()))
}

func TestPQPeerIdentityOptionValidation(t *testing.T) {
	ctx := context.Background()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	_, err = NewHost(ctx, Port(0), WithPQPeerIdentity(PQPeerIdentityConfig{
		AlgID:  1,
		PubKey: pub,
		Verify: func(peer.ID, uint32, []byte, []byte, []byte) error { return nil },
	}))
	require.Error(t, err)

	_, err = NewHost(ctx, Port(0), WithPQPeerIdentity(PQPeerIdentityConfig{
		AlgID:  1,
		PubKey: pub,
		Sign:   func(msg []byte) ([]byte, error) { return ed25519.Sign(priv, msg), nil },
	}))
	require.Error(t, err)

	_, err = NewHost(ctx, Port(0), WithPQPeerIdentity(PQPeerIdentityConfig{
		AlgID:  1,
		Sign:   func(msg []byte) ([]byte, error) { return ed25519.Sign(priv, msg), nil },
		Verify: func(peer.ID, uint32, []byte, []byte, []byte) error { return nil },
	}))
	require.Error(t, err)

	// Explicitly turning off SecureIO after WithPQTLS must fail cleanly
	_, err = NewHost(ctx, Port(0), WithPQTLS(), func(cfg *Config) error {
		cfg.SecureIO = false
		return nil
	})
	require.Error(t, err)
}

func TestPQPeerIdentityRejectsReplayFromDifferentTLSSession(t *testing.T) {
	const algID uint32 = 7
	pubClient, privClient, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	pubServer, privServer, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	keyClient, _, err := generateKeyPair("replay-client")
	require.NoError(t, err)
	idClient, err := peer.IDFromPrivateKey(keyClient)
	require.NoError(t, err)

	keyServer, _, err := generateKeyPair("replay-server")
	require.NoError(t, err)
	idServer, err := peer.IDFromPrivateKey(keyServer)
	require.NoError(t, err)

	expected := map[peer.ID]ed25519.PublicKey{
		idClient: pubClient,
		idServer: pubServer,
	}
	verifyFn := func(peerID peer.ID, gotAlg uint32, gotPub, msg, sig []byte) error {
		if gotAlg != algID {
			return errors.New("bad alg")
		}
		want := expected[peerID]
		if !bytes.Equal(gotPub, want) || !ed25519.Verify(want, msg, sig) {
			return errors.New("pq channel-binding signature verification failed")
		}
		return nil
	}

	t.Run("ClientReplayRejectedByServer", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var (
			mu          sync.Mutex
			capturedSig []byte
			replayMode  bool
		)
		serverHost, err := NewHost(ctx,
			Port(0),
			SecureIO(),
			WithStrictPQTLS(),
			MasterKey("replay-server"),
			WithPQPeerIdentity(PQPeerIdentityConfig{
				AlgID:  algID,
				PubKey: pubServer,
				Sign:   func(msg []byte) ([]byte, error) { return ed25519.Sign(privServer, msg), nil },
				Verify: verifyFn,
			}),
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, serverHost.Close()) }()

		makeClient := func(master string) *Host {
			h, err := NewHost(ctx,
				Port(0),
				SecureIO(),
				WithStrictPQTLS(),
				MasterKey(master),
				WithPQPeerIdentity(PQPeerIdentityConfig{
					AlgID:  algID,
					PubKey: pubClient,
					Sign: func(msg []byte) ([]byte, error) {
						mu.Lock()
						defer mu.Unlock()
						if replayMode {
							return slicesClone(capturedSig), nil
						}
						sig := ed25519.Sign(privClient, msg)
						capturedSig = slicesClone(sig)
						return sig, nil
					},
					Verify: verifyFn,
				}),
			)
			require.NoError(t, err)
			return h
		}

		// Session 1: legitimate handshake captures valid signature over ekm1
		c1 := makeClient("replay-client")
		require.NoError(t, c1.Connect(ctx, serverHost.Info()))
		require.NotEmpty(t, capturedSig)
		require.NoError(t, c1.Close())

		// Wait until server cleans up Session 1
		require.NoError(t, waitUntil(20*time.Millisecond, 3*time.Second, func() bool {
			_, ok := serverHost.PeerPQIdentity(idClient)
			return !ok
		}))

		// Session 2: same peer IDs, fresh TLS 1.3 X25519MLKEM768 session, replay Session 1 signature
		mu.Lock()
		replayMode = true
		mu.Unlock()

		c2 := makeClient("replay-client")
		defer func() { require.NoError(t, c2.Close()) }()
		dialCtx, dialCancel := context.WithTimeout(ctx, 3*time.Second)
		defer dialCancel()
		err = c2.Connect(dialCtx, serverHost.Info())
		require.Error(t, err)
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
		serverHost, err := NewHost(ctx,
			Port(0),
			SecureIO(),
			WithStrictPQTLS(),
			MasterKey("replay-server"),
			WithPQPeerIdentity(PQPeerIdentityConfig{
				AlgID:  algID,
				PubKey: pubServer,
				Sign: func(msg []byte) ([]byte, error) {
					mu.Lock()
					defer mu.Unlock()
					if replayMode {
						return slicesClone(capturedSig), nil
					}
					sig := ed25519.Sign(privServer, msg)
					capturedSig = slicesClone(sig)
					return sig, nil
				},
				Verify: verifyFn,
			}),
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, serverHost.Close()) }()

		c1, err := NewHost(ctx,
			Port(0),
			SecureIO(),
			WithStrictPQTLS(),
			MasterKey("replay-client"),
			WithPQPeerIdentity(PQPeerIdentityConfig{
				AlgID:  algID,
				PubKey: pubClient,
				Sign:   func(msg []byte) ([]byte, error) { return ed25519.Sign(privClient, msg), nil },
				Verify: verifyFn,
			}),
		)
		require.NoError(t, err)
		require.NoError(t, c1.Connect(ctx, serverHost.Info()))
		require.NotEmpty(t, capturedSig)
		require.NoError(t, c1.Close())

		require.NoError(t, waitUntil(20*time.Millisecond, 3*time.Second, func() bool {
			_, ok := serverHost.PeerPQIdentity(idClient)
			return !ok
		}))

		mu.Lock()
		replayMode = true
		mu.Unlock()

		c2, err := NewHost(ctx,
			Port(0),
			SecureIO(),
			WithStrictPQTLS(),
			MasterKey("replay-client"),
			WithPQPeerIdentity(PQPeerIdentityConfig{
				AlgID:  algID,
				PubKey: pubClient,
				Sign:   func(msg []byte) ([]byte, error) { return ed25519.Sign(privClient, msg), nil },
				Verify: verifyFn,
			}),
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, c2.Close()) }()

		dialCtx, dialCancel := context.WithTimeout(ctx, 3*time.Second)
		defer dialCancel()
		err = c2.Connect(dialCtx, serverHost.Info())
		require.Error(t, err)
		_, ok := c2.PeerPQIdentity(idServer)
		require.False(t, ok)
		_, okServer := serverHost.PeerPQIdentity(idClient)
		require.False(t, okServer)
	})
}

func TestStrictPQTLSRejectsClassicalOnlyX25519(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	strictHost, err := NewHost(ctx, Port(0), SecureIO(), WithStrictPQTLS(), MasterKey("strict-host"))
	require.NoError(t, err)
	defer func() { require.NoError(t, strictHost.Close()) }()

	tcpAddr := extractTCPAddr(t, strictHost.Addresses())

	clientKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	clientIdentity, err := libp2ptls.NewIdentity(clientKey)
	require.NoError(t, err)

	rawConn, err := net.DialTimeout("tcp", tcpAddr, 2*time.Second)
	require.NoError(t, err)
	defer rawConn.Close()
	require.NoError(t, rawConn.SetDeadline(time.Now().Add(3*time.Second)))

	// Negotiate /iotex-pqtls/1.0.0 via multistream, then attempt classical-only X25519 TLS 1.3
	selected, err := multistream.SelectOneOf([]protocol.ID{PQTLSProtocolID}, rawConn)
	require.NoError(t, err)
	require.Equal(t, PQTLSProtocolID, selected)

	tlsCfg, _ := clientIdentity.ConfigForPeer(strictHost.host.ID())
	tlsCfg.MinVersion = tls.VersionTLS13
	tlsCfg.CurvePreferences = []tls.CurveID{tls.X25519} // Classical-only!
	tlsCfg.NextProtos = []string{"/yamux/2.0.0", "libp2p"}

	tlsClient := tls.Client(rawConn, tlsCfg)
	err = tlsClient.HandshakeContext(ctx)
	require.Error(t, err)

	// Also test strict transport outbound rejecting classical-only TLS 1.3 server
	serverKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	serverID, err := peer.IDFromPrivateKey(serverKey)
	require.NoError(t, err)
	serverIdentity, err := libp2ptls.NewIdentity(serverKey)
	require.NoError(t, err)

	clientPipe, serverPipe := net.Pipe()
	defer clientPipe.Close()
	defer serverPipe.Close()

	clientTP, err := newPQTLSTransport(PQTLSProtocolID, clientKey, []tptu.StreamMuxer{{ID: "/yamux/2.0.0"}}, pqTLSOptions{strict: true})
	require.NoError(t, err)

	errCh := make(chan error, 1)
	go func() {
		cfg, _ := serverIdentity.ConfigForPeer("")
		cfg.MinVersion = tls.VersionTLS13
		cfg.CurvePreferences = []tls.CurveID{tls.X25519}
		cfg.NextProtos = []string{"/yamux/2.0.0", "libp2p"}
		srv := tls.Server(serverPipe, cfg)
		errCh <- srv.HandshakeContext(ctx)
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

	host, err := NewHost(ctx,
		Port(0),
		SecureIO(),
		WithStrictPQTLS(),
		MasterKey("frame-test-host"),
		WithPQPeerIdentity(PQPeerIdentityConfig{
			AlgID:  algID,
			PubKey: pubHost,
			Sign:   func(msg []byte) ([]byte, error) { return ed25519.Sign(privHost, msg), nil },
			Verify: func(peerID peer.ID, gotAlg uint32, gotPub, msg, sig []byte) error {
				if gotAlg != algID || !bytes.Equal(gotPub, pubClient) || !ed25519.Verify(pubClient, msg, sig) {
					return errors.New("forged pq auth frame")
				}
				return nil
			},
			HandshakeTimeout: 2 * time.Second,
		}),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, host.Close()) }()

	tcpAddr := extractTCPAddr(t, host.Addresses())

	dialAndHandshakeTLS := func(t *testing.T) (*tls.Conn, peer.ID) {
		t.Helper()
		clientKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
		require.NoError(t, err)
		clientID, err := peer.IDFromPrivateKey(clientKey)
		require.NoError(t, err)
		clientIdentity, err := libp2ptls.NewIdentity(clientKey)
		require.NoError(t, err)

		rawConn, err := net.DialTimeout("tcp", tcpAddr, 2*time.Second)
		require.NoError(t, err)
		t.Cleanup(func() { _ = rawConn.Close() })
		require.NoError(t, rawConn.SetDeadline(time.Now().Add(3*time.Second)))

		selected, err := multistream.SelectOneOf([]protocol.ID{PQTLSProtocolID}, rawConn)
		require.NoError(t, err)
		require.Equal(t, PQTLSProtocolID, selected)

		tlsCfg, _ := clientIdentity.ConfigForPeer(host.host.ID())
		tlsCfg.MinVersion = tls.VersionTLS13
		tlsCfg.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
		tlsCfg.NextProtos = []string{"/yamux/2.0.0", "libp2p"}

		tlsConn := tls.Client(rawConn, tlsCfg)
		require.NoError(t, tlsConn.HandshakeContext(ctx))
		require.Equal(t, tls.X25519MLKEM768, tlsConn.ConnectionState().CurveID)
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

		clientTP, err := newPQTLSTransport(PQTLSProtocolID, clientKey, []tptu.StreamMuxer{{ID: "/yamux/2.0.0"}}, pqTLSOptions{
			strict: true,
			pqIdentity: &PQPeerIdentityConfig{
				AlgID:            1,
				PubKey:           pub,
				Sign:             func(msg []byte) ([]byte, error) { return ed25519.Sign(priv, msg), nil },
				Verify:           func(peer.ID, uint32, []byte, []byte, []byte) error { return nil },
				HandshakeTimeout: 5 * time.Second,
			},
		})
		require.NoError(t, err)

		// Server completes TLS 1.3 X25519MLKEM768 handshake, then stalls without sending PQ frame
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
			// Drain client frame so client advances to waiting for server frame, then stall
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

func slicesClone(b []byte) []byte {
	if b == nil {
		return nil
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	return cp
}
