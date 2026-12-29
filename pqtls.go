package p2p

// The handshake wrapper in this file (SecureInbound, SecureOutbound, handshake
// and setupConn) is adapted from go-libp2p v0.52.0
// p2p/security/tls/transport.go. go-libp2p offers no way to set
// tls.Config.CurvePreferences on its /tls/1.0.0 transport, so this file
// re-implements only that thin wrapper and nothing else: certificate
// generation, the libp2p certificate extension and peer ID verification all go
// through the upstream libp2ptls.Identity.
//
// Re-check this file against p2p/security/tls/transport.go on every go-libp2p
// upgrade. TestPQTLSMatchesUpstreamTransport compares the two implementations.

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"os"
	"runtime/debug"
	"slices"
	"time"

	ci "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/core/sec"
	"github.com/libp2p/go-libp2p/p2p/canonicallog"
	tptu "github.com/libp2p/go-libp2p/p2p/net/upgrader"
	libp2ptls "github.com/libp2p/go-libp2p/p2p/security/tls"
	manet "github.com/multiformats/go-multiaddr/net"
)

// pqKeyExchangeCurves is the only key exchange group offered and accepted when
// RequirePQKeyExchange is enabled.
var pqKeyExchangeCurves = []tls.CurveID{tls.X25519MLKEM768}

// curveTLSTransport is the libp2p /tls/1.0.0 security transport with the TLS
// key exchange groups restricted to curves. On the wire it is identical to
// libp2ptls.Transport apart from the offered and accepted groups.
type curveTLSTransport struct {
	identity   *libp2ptls.Identity
	localPeer  peer.ID
	muxers     []string
	protocolID protocol.ID
	// curves are offered and accepted during the handshake; allowed is what
	// the post-handshake check accepts. They are equal outside of tests.
	curves  []tls.CurveID
	allowed []tls.CurveID
}

var _ sec.SecureTransport = (*curveTLSTransport)(nil)

// newPQTLSTransport has the same signature as libp2ptls.New so it can be passed
// to libp2p.Security. It only negotiates X25519MLKEM768.
func newPQTLSTransport(id protocol.ID, key ci.PrivKey, muxers []tptu.StreamMuxer) (*curveTLSTransport, error) {
	return newCurveTLSTransport(id, key, muxers, pqKeyExchangeCurves)
}

func newCurveTLSTransport(id protocol.ID, key ci.PrivKey, muxers []tptu.StreamMuxer, curves []tls.CurveID) (*curveTLSTransport, error) {
	if len(curves) == 0 {
		return nil, fmt.Errorf("no TLS key exchange curves configured")
	}
	localPeer, err := peer.IDFromPrivateKey(key)
	if err != nil {
		return nil, err
	}
	identity, err := libp2ptls.NewIdentity(key)
	if err != nil {
		return nil, err
	}
	muxerIDs := make([]string, 0, len(muxers))
	for _, m := range muxers {
		muxerIDs = append(muxerIDs, string(m.ID))
	}
	return &curveTLSTransport{
		identity:   identity,
		localPeer:  localPeer,
		muxers:     muxerIDs,
		protocolID: id,
		curves:     slices.Clone(curves),
		allowed:    slices.Clone(curves),
	}, nil
}

// configForPeer returns the upstream per-connection config with the key
// exchange groups pinned. Every other group, classical or hybrid, is refused:
// inbound, a ClientHello sharing none of them gets a handshake_failure alert;
// outbound, the ClientHello offers only these groups, so a peer without them
// aborts and a ServerHello (or HelloRetryRequest) picking another group is
// rejected by crypto/tls. Either way no certificate is sent.
func (t *curveTLSTransport) configForPeer(p peer.ID) (*tls.Config, <-chan ci.PubKey) {
	config, keyCh := t.identity.ConfigForPeer(p)
	config.CurvePreferences = slices.Clone(t.curves)
	return config, keyCh
}

// SecureInbound runs the TLS handshake as a server.
// If p is empty, connections from any peer are accepted.
func (t *curveTLSTransport) SecureInbound(ctx context.Context, insecure net.Conn, p peer.ID) (sec.SecureConn, error) {
	config, keyCh := t.configForPeer(p)
	muxers := slices.Clone(t.muxers)
	// Prefer the client's muxer preference over the server's (early muxer
	// negotiation via ALPN), as upstream does.
	getConfigForClient := config.GetConfigForClient
	config.GetConfigForClient = func(info *tls.ClientHelloInfo) (*tls.Config, error) {
	alpnLoop:
		for _, proto := range info.SupportedProtos {
			for _, m := range muxers {
				if m == proto {
					config.NextProtos = []string{proto}
					break alpnLoop
				}
			}
		}
		if getConfigForClient != nil {
			return getConfigForClient(info)
		}
		return config, nil
	}
	config.NextProtos = append(muxers, config.NextProtos...)
	cs, err := t.handshake(ctx, tls.Server(insecure, config), keyCh)
	if err != nil {
		addr, maErr := manet.FromNetAddr(insecure.RemoteAddr())
		if maErr == nil {
			canonicallog.LogPeerStatus(100, p, addr, "handshake_failure", "tls", "err", err.Error())
		}
		insecure.Close()
	}
	return cs, err
}

// SecureOutbound runs the TLS handshake as a client.
func (t *curveTLSTransport) SecureOutbound(ctx context.Context, insecure net.Conn, p peer.ID) (sec.SecureConn, error) {
	config, keyCh := t.configForPeer(p)
	config.NextProtos = append(slices.Clone(t.muxers), config.NextProtos...)
	cs, err := t.handshake(ctx, tls.Client(insecure, config), keyCh)
	if err != nil {
		insecure.Close()
	}
	return cs, err
}

// ID returns the security protocol ID.
func (t *curveTLSTransport) ID() protocol.ID {
	return t.protocolID
}

func (t *curveTLSTransport) handshake(ctx context.Context, tlsConn *tls.Conn, keyCh <-chan ci.PubKey) (_ sec.SecureConn, err error) {
	defer func() {
		if rerr := recover(); rerr != nil {
			fmt.Fprintf(os.Stderr, "panic in TLS handshake: %s\n%s\n", rerr, debug.Stack())
			err = fmt.Errorf("panic in TLS handshake: %s", rerr)
		}
	}()

	if err := tlsConn.HandshakeContext(ctx); err != nil {
		return nil, err
	}
	// Defense in depth: CurvePreferences already restricts the negotiation,
	// but never hand out a connection keyed with any other group. The caller
	// closes the underlying connection; no close_notify is attempted.
	if err := checkNegotiatedCurve(tlsConn.ConnectionState(), t.allowed); err != nil {
		return nil, err
	}

	var remotePubKey ci.PubKey
	select {
	case remotePubKey = <-keyCh:
	default:
	}
	if remotePubKey == nil {
		return nil, fmt.Errorf("tls: expected remote public key to be set")
	}
	return t.setupConn(tlsConn, remotePubKey)
}

// checkPQKeyExchangeAvailable runs an in-memory handshake between two
// throwaway PQ transports, so that a process where crypto/tls cannot use
// X25519MLKEM768 (e.g. GODEBUG=tlsmlkem=0) fails at startup instead of failing
// every connection.
func checkPQKeyExchangeAvailable(ctx context.Context) error {
	newTP := func() (*curveTLSTransport, peer.ID, error) {
		key, _, err := ci.GenerateEd25519Key(rand.Reader)
		if err != nil {
			return nil, "", err
		}
		id, err := peer.IDFromPrivateKey(key)
		if err != nil {
			return nil, "", err
		}
		tp, err := newPQTLSTransport(protocol.ID(libp2ptls.ID), key, nil)
		return tp, id, err
	}
	clientTP, _, err := newTP()
	if err != nil {
		return err
	}
	serverTP, serverID, err := newTP()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	serverErr := make(chan error, 1)
	go func() {
		sc, err := serverTP.SecureInbound(ctx, serverConn, "")
		if err == nil {
			// Wait for the client's close, so the client never blocks
			// writing to the pipe.
			_, _ = io.Copy(io.Discard, sc)
		}
		serverErr <- err
	}()
	cc, err := clientTP.SecureOutbound(ctx, clientConn, serverID)
	if err == nil {
		_ = cc.Close()
	} else {
		_ = clientConn.Close()
	}
	if sErr := <-serverErr; err == nil {
		err = sErr
	}
	if err != nil {
		return fmt.Errorf("RequirePQKeyExchange: crypto/tls cannot negotiate X25519MLKEM768 in this process (check GODEBUG tlsmlkem): %w", err)
	}
	return nil
}

func checkNegotiatedCurve(state tls.ConnectionState, allowed []tls.CurveID) error {
	if !slices.Contains(allowed, state.CurveID) {
		return fmt.Errorf("tls: negotiated key exchange %s is not allowed", state.CurveID)
	}
	return nil
}

func (t *curveTLSTransport) setupConn(tlsConn *tls.Conn, remotePubKey ci.PubKey) (sec.SecureConn, error) {
	remotePeerID, err := peer.IDFromPublicKey(remotePubKey)
	if err != nil {
		return nil, err
	}
	nextProto := tlsConn.ConnectionState().NegotiatedProtocol
	// "libp2p" is selected by peers without early muxer negotiation.
	if nextProto == "libp2p" {
		nextProto = ""
	}
	return &curveTLSConn{
		Conn:         tlsConn,
		localPeer:    t.localPeer,
		remotePeer:   remotePeerID,
		remotePubKey: remotePubKey,
		connectionState: network.ConnectionState{
			StreamMultiplexer:         protocol.ID(nextProto),
			UsedEarlyMuxerNegotiation: nextProto != "",
		},
	}, nil
}

// curveTLSConn mirrors the unexported libp2ptls conn type.
type curveTLSConn struct {
	*tls.Conn

	localPeer       peer.ID
	remotePeer      peer.ID
	remotePubKey    ci.PubKey
	connectionState network.ConnectionState
}

var _ sec.SecureConn = (*curveTLSConn)(nil)

func (c *curveTLSConn) LocalPeer() peer.ID                 { return c.localPeer }
func (c *curveTLSConn) RemotePeer() peer.ID                { return c.remotePeer }
func (c *curveTLSConn) RemotePublicKey() ci.PubKey         { return c.remotePubKey }
func (c *curveTLSConn) ConnState() network.ConnectionState { return c.connectionState }
