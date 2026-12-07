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

func dialRawPQTLS(ctx context.Context, tcpAddr string, remoteID peer.ID, deadline time.Duration) (*tls.Conn, peer.ID, error) {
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

	selected, err := multistream.SelectOneOf([]protocol.ID{PQTLSProtocolID}, rawConn)
	if err != nil {
		_ = rawConn.Close()
		return nil, "", err
	}
	if selected != PQTLSProtocolID {
		_ = rawConn.Close()
		return nil, "", fmt.Errorf("unexpected protocol %s", selected)
	}

	tlsCfg, _ := clientIdentity.ConfigForPeer(remoteID)
	tlsCfg.MinVersion = tls.VersionTLS13
	tlsCfg.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
	tlsCfg.NextProtos = []string{"/yamux/2.0.0", "libp2p"}

	tlsConn := tls.Client(rawConn, tlsCfg)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = rawConn.Close()
		return nil, "", err
	}
	if tlsConn.ConnectionState().CurveID != tls.X25519MLKEM768 {
		_ = rawConn.Close()
		return nil, "", fmt.Errorf("unexpected curve %s", tlsConn.ConnectionState().CurveID)
	}
	return tlsConn, clientID, nil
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
	host, err := NewHost(ctx,
		Port(0),
		SecureIO(),
		WithStrictPQTLS(),
		MasterKey("initiator-first-responder"),
		WithPQPeerIdentity(PQPeerIdentityConfig{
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
		}),
	)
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

	t.Run("ForgedSignatureZeroSign", func(t *testing.T) {
		responderSignCount.Store(0)
		responderVerifyCount.Store(0)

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
		responderSignCount.Store(0)
		responderVerifyCount.Store(0)

		tlsConn, clientID := dialAndHandshake(t)
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], maxPQAuthPayloadLen+1)
		require.NoError(t, writeFull(tlsConn, hdr[:]))

		assertClosedByServer(t, tlsConn, clientID)
		require.Equal(t, int32(0), responderVerifyCount.Load())
		require.Equal(t, int32(0), responderSignCount.Load())
	})

	t.Run("MalformedFrameZeroSign", func(t *testing.T) {
		responderSignCount.Store(0)
		responderVerifyCount.Store(0)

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
		responderSignCount.Store(0)
		responderVerifyCount.Store(0)

		tlsConn, _ := dialAndHandshake(t)
		require.NoError(t, tlsConn.Close())

		// Give the responder a brief moment if still unwinding the closed socket.
		require.NoError(t, waitUntil(10*time.Millisecond, 500*time.Millisecond, func() bool {
			return responderSignCount.Load() == 0
		}))
		require.Equal(t, int32(0), responderVerifyCount.Load())
		require.Equal(t, int32(0), responderSignCount.Load())
	})

	t.Run("StalledInitiatorPreAuthTimeoutZeroSign", func(t *testing.T) {
		responderSignCount.Store(0)
		responderVerifyCount.Store(0)

		start := time.Now()
		tlsConn, clientID := dialAndHandshake(t)
		assertClosedByServer(t, tlsConn, clientID)
		require.Less(t, time.Since(start), 1500*time.Millisecond)
		require.Equal(t, int32(0), responderVerifyCount.Load())
		require.Equal(t, int32(0), responderSignCount.Load())
	})

	t.Run("PartialFrameStallPreAuthTimeoutZeroSign", func(t *testing.T) {
		responderSignCount.Store(0)
		responderVerifyCount.Store(0)

		start := time.Now()
		tlsConn, clientID := dialAndHandshake(t)
		require.NoError(t, writeFull(tlsConn, []byte{0x00, 0x00}))
		assertClosedByServer(t, tlsConn, clientID)
		require.Less(t, time.Since(start), 1500*time.Millisecond)
		require.Equal(t, int32(0), responderVerifyCount.Load())
		require.Equal(t, int32(0), responderSignCount.Load())
	})

	t.Run("StalledBeforeTLSClientHelloZeroSign", func(t *testing.T) {
		responderSignCount.Store(0)
		responderVerifyCount.Store(0)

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

		clientTP, err := newPQTLSTransport(PQTLSProtocolID, clientKey, []tptu.StreamMuxer{{ID: "/yamux/2.0.0"}}, pqTLSOptions{
			strict:   true,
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
		serverTP, err := newPQTLSTransport(PQTLSProtocolID, serverKey, []tptu.StreamMuxer{{ID: "/yamux/2.0.0"}}, pqTLSOptions{
			strict:   true,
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
	t.Run("OptionValidation", func(t *testing.T) {
		ctx := context.Background()
		_, err := NewHost(ctx, Port(0), WithStrictPQTLS(), WithMaxConcurrentPQInboundAuth(0))
		require.Error(t, err)
		_, err = NewHost(ctx, Port(0), WithStrictPQTLS(), WithMaxConcurrentPQInboundAuth(-3))
		require.Error(t, err)
	})

	runQuotaTest := func(t *testing.T, quota int, serverOpts ...Option) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		const algID uint32 = 13
		pubServer, privServer, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		pubClient, privClient, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)

		keyClient, _, err := generateKeyPair(fmt.Sprintf("%s-good-client", t.Name()))
		require.NoError(t, err)
		goodClientID, err := peer.IDFromPrivateKey(keyClient)
		require.NoError(t, err)

		var serverSignCount atomic.Int32
		opts := []Option{
			Port(0),
			SecureIO(),
			WithStrictPQTLS(),
			MasterKey(fmt.Sprintf("%s-server", t.Name())),
			WithPQPeerIdentity(PQPeerIdentityConfig{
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
			}),
		}
		opts = append(opts, serverOpts...)

		serverHost, err := NewHost(ctx, opts...)
		require.NoError(t, err)
		defer func() { require.NoError(t, serverHost.Close()) }()

		tcpAddr := extractTCPAddr(t, serverHost.Addresses())

		// Saturate all inbound pre-auth slots with concurrent stalled TLS handshakes.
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

		// Excess connection beyond quota is rejected immediately without burning responder Sign.
		start := time.Now()
		_, _, excessErr := dialRawPQTLS(ctx, tcpAddr, serverHost.host.ID(), 3*time.Second)
		require.Error(t, excessErr)
		require.Less(t, time.Since(start), time.Second)
		require.Equal(t, int32(0), serverSignCount.Load())

		// Legitimate host dial also fails while slots are saturated.
		blockedHost, err := NewHost(ctx,
			Port(0),
			SecureIO(),
			WithStrictPQTLS(),
			MasterKey(fmt.Sprintf("%s-good-client", t.Name())),
			WithPQPeerIdentity(PQPeerIdentityConfig{
				AlgID:  algID,
				PubKey: pubClient,
				Sign:   func(msg []byte) ([]byte, error) { return ed25519.Sign(privClient, msg), nil },
				Verify: func(_ peer.ID, gotAlg uint32, gotPub, msg, sig []byte) error {
					if gotAlg != algID || !bytes.Equal(gotPub, pubServer) || !ed25519.Verify(pubServer, msg, sig) {
						return errors.New("server verify failed")
					}
					return nil
				},
			}),
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, blockedHost.Close()) }()

		dialCtx, dialCancel := context.WithTimeout(ctx, 2*time.Second)
		defer dialCancel()
		require.Error(t, blockedHost.Connect(dialCtx, serverHost.Info()))
		require.Equal(t, int32(0), serverSignCount.Load())

		// Close all stalled connections to release semaphore slots.
		for i, c := range stalledConns {
			if c != nil {
				_ = c.Close()
				stalledConns[i] = nil
			}
		}

		// Probe directly with pqTLSTransport until slots unwind (avoids libp2p swarm dial backoff),
		// then verify a fresh legitimate Host completes mutual PQ-TLS handshake cleanly.
		probeTP, err := newPQTLSTransport(PQTLSProtocolID, keyClient, []tptu.StreamMuxer{{ID: "/yamux/2.0.0"}}, pqTLSOptions{
			strict: true,
			pqIdentity: &PQPeerIdentityConfig{
				AlgID:  algID,
				PubKey: pubClient,
				Sign:   func(msg []byte) ([]byte, error) { return ed25519.Sign(privClient, msg), nil },
				Verify: func(_ peer.ID, gotAlg uint32, gotPub, msg, sig []byte) error {
					if gotAlg != algID || !bytes.Equal(gotPub, pubServer) || !ed25519.Verify(pubServer, msg, sig) {
						return errors.New("server verify failed")
					}
					return nil
				},
			},
		})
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

		goodHost, err := NewHost(ctx,
			Port(0),
			SecureIO(),
			WithStrictPQTLS(),
			MasterKey(fmt.Sprintf("%s-good-client", t.Name())),
			WithPQPeerIdentity(PQPeerIdentityConfig{
				AlgID:  algID,
				PubKey: pubClient,
				Sign:   func(msg []byte) ([]byte, error) { return ed25519.Sign(privClient, msg), nil },
				Verify: func(_ peer.ID, gotAlg uint32, gotPub, msg, sig []byte) error {
					if gotAlg != algID || !bytes.Equal(gotPub, pubServer) || !ed25519.Verify(pubServer, msg, sig) {
						return errors.New("server verify failed")
					}
					return nil
				},
			}),
		)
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
		runQuotaTest(t, 2, WithMaxConcurrentPQInboundAuth(2))
	})

	t.Run("DefaultQuota32RejectsExcessAndRecovers", func(t *testing.T) {
		require.Equal(t, 32, defaultMaxConcurrentPQInboundAuth)
		runQuotaTest(t, defaultMaxConcurrentPQInboundAuth)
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
