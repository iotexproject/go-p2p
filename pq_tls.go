package p2p

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	ci "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/core/sec"
	tptu "github.com/libp2p/go-libp2p/p2p/net/upgrader"
	libp2ptls "github.com/libp2p/go-libp2p/p2p/security/tls"
)

const (
	// PQTLSProtocolID is the libp2p security protocol ID for post-quantum hybrid TLS 1.3.
	PQTLSProtocolID protocol.ID = "/iotex-pqtls/1.0.0"

	// PQTLSExporterLabel is the RFC 9266 TLS-Exporter label used to derive session-bound
	// channel-binding material for mutual post-quantum peer authentication.
	PQTLSExporterLabel = "EXPORTER-iotex-p2p-pq-v1"

	defaultPQAuthTimeout              = 10 * time.Second
	defaultPQPreAuthReadTimeout       = 5 * time.Second
	defaultMaxConcurrentPQInboundAuth = 32
	pqExporterLen                     = 32
	maxPQAuthFrameSize                = 64 * 1024 // 64 KiB total wire frame bound (including 4-byte length prefix)
	pqAuthFrameHeaderLen              = 4
	minPQAuthPayloadLen               = 12 // algID(4) + pubKeyLen(4) + sigLen(4)
	maxPQAuthPayloadLen               = maxPQAuthFrameSize - pqAuthFrameHeaderLen
	pqAuthAckByte                     = byte(0x01)
)

var (
	errPQFrameTooLarge            = errors.New("pq-tls: auth frame exceeds 64 KiB limit")
	errInvalidPQFrame             = errors.New("pq-tls: invalid auth frame")
	errPQAuthAckFailed            = errors.New("pq-tls: invalid mutual auth acknowledgement")
	errPQInboundAuthQuotaExceeded = errors.New("pq-tls: inbound pre-auth concurrency limit exceeded")
)

// PQPeerIdentityConfig configures optional mutual post-quantum peer authentication
// bound to the live TLS 1.3 session via RFC 9266 ExportKeyingMaterial.
type PQPeerIdentityConfig struct {
	// AlgID identifies the post-quantum signature algorithm for this host's PubKey.
	AlgID uint32
	// PubKey is the local post-quantum public key sent to peers during handshake.
	PubKey []byte
	// Sign signs the 32-byte RFC 9266 TLS exporter channel binding message.
	Sign func(msg []byte) ([]byte, error)
	// Verify verifies the peer's post-quantum signature over the 32-byte channel binding message.
	Verify func(peerID peer.ID, algID uint32, pubKey, msg, sig []byte) error
	// HandshakeTimeout bounds the post-quantum mutual auth exchange. Defaults to 10s when <= 0.
	HandshakeTimeout time.Duration
	// PreAuthReadTimeout bounds inbound pre-authentication reads before the initiator is verified.
	// Defaults to 5s when <= 0 and is always capped by HandshakeTimeout when set.
	PreAuthReadTimeout time.Duration
}

// PQPeerInfo describes the verified post-quantum security state of a connected peer.
type PQPeerInfo struct {
	PeerID          peer.ID
	ProtocolID      protocol.ID
	CurveID         tls.CurveID
	CipherSuite     uint16
	PQAuthenticated bool
	AlgID           uint32
	PQPubKey        []byte
	VerifiedAt      time.Time
}

type pqTLSOptions struct {
	strict               bool
	pqIdentity           *PQPeerIdentityConfig
	registry             *pqPeerRegistry
	maxInboundConcurrent int
}

type pqTLSTransport struct {
	identity       *libp2ptls.Identity
	localPeer      peer.ID
	privKey        ci.PrivKey
	muxers         []protocol.ID
	protocolID     protocol.ID
	strict         bool
	pqIdentity     *PQPeerIdentityConfig
	registry       *pqPeerRegistry
	inboundAuthSem chan struct{}
	connSeq        atomic.Uint64
}

var _ sec.SecureTransport = (*pqTLSTransport)(nil)

func newPQTLSTransportConstructor(opts pqTLSOptions) func(protocol.ID, ci.PrivKey, []tptu.StreamMuxer) (*pqTLSTransport, error) {
	return func(id protocol.ID, key ci.PrivKey, muxers []tptu.StreamMuxer) (*pqTLSTransport, error) {
		return newPQTLSTransport(id, key, muxers, opts)
	}
}

func newPQTLSTransport(id protocol.ID, key ci.PrivKey, muxers []tptu.StreamMuxer, opts pqTLSOptions) (*pqTLSTransport, error) {
	if opts.pqIdentity != nil {
		if err := validatePQPeerIdentityConfig(opts.pqIdentity); err != nil {
			return nil, err
		}
	}
	if opts.maxInboundConcurrent < 0 {
		return nil, errors.New("pq-tls: max concurrent inbound auth must be non-negative")
	}
	maxInboundConcurrent := opts.maxInboundConcurrent
	if maxInboundConcurrent == 0 {
		maxInboundConcurrent = defaultMaxConcurrentPQInboundAuth
	}
	localPeer, err := peer.IDFromPrivateKey(key)
	if err != nil {
		return nil, err
	}
	identity, err := libp2ptls.NewIdentity(key)
	if err != nil {
		return nil, err
	}
	muxerIDs := make([]protocol.ID, 0, len(muxers))
	for _, m := range muxers {
		muxerIDs = append(muxerIDs, m.ID)
	}
	var pqIDCopy *PQPeerIdentityConfig
	if opts.pqIdentity != nil {
		pqIDCopy = clonePQPeerIdentityConfig(opts.pqIdentity)
	}
	return &pqTLSTransport{
		identity:       identity,
		localPeer:      localPeer,
		privKey:        key,
		muxers:         muxerIDs,
		protocolID:     id,
		strict:         opts.strict,
		pqIdentity:     pqIDCopy,
		registry:       opts.registry,
		inboundAuthSem: make(chan struct{}, maxInboundConcurrent),
	}, nil
}

func (t *pqTLSTransport) ID() protocol.ID {
	return t.protocolID
}

func (t *pqTLSTransport) SecureInbound(ctx context.Context, insecure net.Conn, p peer.ID) (sec.SecureConn, error) {
	release, err := t.acquireInboundAuthSlot()
	if err != nil {
		_ = insecure.Close()
		return nil, err
	}
	defer release()

	config, keyCh := t.newTLSConfig(p)
	muxers := t.muxerStrings()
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
	sconn, err := t.handshake(ctx, tls.Server(insecure, config), keyCh, true)
	if err != nil {
		_ = insecure.Close()
		return nil, err
	}
	return sconn, nil
}

func (t *pqTLSTransport) SecureOutbound(ctx context.Context, insecure net.Conn, p peer.ID) (sec.SecureConn, error) {
	config, keyCh := t.newTLSConfig(p)
	muxers := t.muxerStrings()
	config.NextProtos = append(muxers, config.NextProtos...)
	sconn, err := t.handshake(ctx, tls.Client(insecure, config), keyCh, false)
	if err != nil {
		_ = insecure.Close()
		return nil, err
	}
	return sconn, nil
}

func (t *pqTLSTransport) newTLSConfig(p peer.ID) (*tls.Config, <-chan ci.PubKey) {
	config, keyCh := t.identity.ConfigForPeer(p)
	config.MinVersion = tls.VersionTLS13
	if t.strict {
		config.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
	} else {
		config.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768, tls.X25519}
	}
	return config, keyCh
}

func (t *pqTLSTransport) muxerStrings() []string {
	muxers := make([]string, 0, len(t.muxers))
	for _, m := range t.muxers {
		muxers = append(muxers, string(m))
	}
	return muxers
}

func (t *pqTLSTransport) handshake(ctx context.Context, tlsConn *tls.Conn, keyCh <-chan ci.PubKey, isServer bool) (_sconn sec.SecureConn, err error) {
	defer func() {
		if rerr := recover(); rerr != nil {
			fmt.Fprintf(os.Stderr, "panic in PQ TLS handshake: %s\n%s\n", rerr, debug.Stack())
			err = fmt.Errorf("panic in PQ TLS handshake: %s", rerr)
		}
	}()

	var preAuthDeadline time.Time
	if isServer {
		preAuthDeadline = clampDeadlineToContext(ctx, time.Now().Add(t.preAuthReadTimeout()))
		if err := tlsConn.SetDeadline(preAuthDeadline); err != nil {
			return nil, fmt.Errorf("pq-tls: set pre-auth deadline: %w", err)
		}
	}

	if err := tlsConn.HandshakeContext(ctx); err != nil {
		return nil, err
	}

	var remotePubKey ci.PubKey
	select {
	case remotePubKey = <-keyCh:
	default:
	}
	if remotePubKey == nil {
		return nil, errors.New("pq-tls: expected remote public key from peer certificate")
	}

	remotePeerID, err := peer.IDFromPublicKey(remotePubKey)
	if err != nil {
		return nil, err
	}

	state := tlsConn.ConnectionState()
	if !state.HandshakeComplete {
		return nil, errors.New("pq-tls: TLS handshake did not complete")
	}
	if state.Version != tls.VersionTLS13 {
		return nil, fmt.Errorf("pq-tls: expected TLS 1.3, got 0x%x", state.Version)
	}
	if t.strict && state.CurveID != tls.X25519MLKEM768 {
		return nil, fmt.Errorf("pq-tls: strict mode requires X25519MLKEM768, got %s", state.CurveID)
	}

	var (
		pqAuthenticated bool
		remoteAlgID     uint32
		remotePQPubKey  []byte
	)
	if t.pqIdentity != nil {
		overallDeadline := clampDeadlineToContext(ctx, time.Now().Add(t.authTimeout()))
		if isServer && overallDeadline.Before(preAuthDeadline) {
			preAuthDeadline = overallDeadline
		}
		stopAfter := context.AfterFunc(ctx, func() {
			_ = tlsConn.Close()
		})
		remoteAlgID, remotePQPubKey, err = t.exchangeAndVerifyPQAuth(
			tlsConn,
			&state,
			remotePeerID,
			isServer,
			preAuthDeadline,
			overallDeadline,
		)
		if !stopAfter() {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err != nil {
				return nil, err
			}
			return nil, errors.New("pq-tls: handshake cancelled")
		}
		if err != nil {
			return nil, err
		}
		if err := tlsConn.SetDeadline(time.Time{}); err != nil {
			return nil, fmt.Errorf("pq-tls: clear handshake deadline: %w", err)
		}
		pqAuthenticated = true
	} else if isServer {
		if err := tlsConn.SetDeadline(time.Time{}); err != nil {
			return nil, fmt.Errorf("pq-tls: clear pre-auth deadline: %w", err)
		}
	}

	nextProto := state.NegotiatedProtocol
	if nextProto == "libp2p" {
		nextProto = ""
	}

	connID := t.connSeq.Add(1)
	var onClose func()
	if t.registry != nil {
		t.registry.add(connID, PQPeerInfo{
			PeerID:          remotePeerID,
			ProtocolID:      t.protocolID,
			CurveID:         state.CurveID,
			CipherSuite:     state.CipherSuite,
			PQAuthenticated: pqAuthenticated,
			AlgID:           remoteAlgID,
			PQPubKey:        remotePQPubKey,
			VerifiedAt:      time.Now().UTC(),
		})
		onClose = func() {
			t.registry.remove(remotePeerID, connID)
		}
	}

	return &pqTLSConn{
		Conn:         tlsConn,
		localPeer:    t.localPeer,
		remotePeer:   remotePeerID,
		remotePubKey: remotePubKey,
		connectionState: network.ConnectionState{
			StreamMultiplexer:         protocol.ID(nextProto),
			UsedEarlyMuxerNegotiation: nextProto != "",
		},
		onClose: onClose,
	}, nil
}

func (t *pqTLSTransport) acquireInboundAuthSlot() (func(), error) {
	if t.inboundAuthSem == nil {
		return func() {}, nil
	}
	select {
	case t.inboundAuthSem <- struct{}{}:
		return func() {
			<-t.inboundAuthSem
		}, nil
	default:
		return nil, errPQInboundAuthQuotaExceeded
	}
}

func (t *pqTLSTransport) authTimeout() time.Duration {
	if t.pqIdentity != nil && t.pqIdentity.HandshakeTimeout > 0 {
		return t.pqIdentity.HandshakeTimeout
	}
	return defaultPQAuthTimeout
}

func (t *pqTLSTransport) preAuthReadTimeout() time.Duration {
	timeout := defaultPQPreAuthReadTimeout
	if t.pqIdentity != nil {
		if t.pqIdentity.PreAuthReadTimeout > 0 {
			timeout = t.pqIdentity.PreAuthReadTimeout
		}
		if authTO := t.authTimeout(); authTO < timeout {
			timeout = authTO
		}
	}
	return timeout
}

func clampDeadlineToContext(ctx context.Context, d time.Time) time.Time {
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(d) {
		return ctxDeadline
	}
	return d
}

// exchangeAndVerifyPQAuth enforces strict initiator-first mutual authentication:
// the initiator signs and sends its exporter-bound frame first, and the responder
// reads and verifies the initiator's frame under a pre-auth deadline before
// invoking its local Sign callback.
func (t *pqTLSTransport) exchangeAndVerifyPQAuth(
	tlsConn *tls.Conn,
	state *tls.ConnectionState,
	remotePeerID peer.ID,
	isServer bool,
	preAuthDeadline time.Time,
	overallDeadline time.Time,
) (uint32, []byte, error) {
	if !isServer {
		if err := tlsConn.SetDeadline(overallDeadline); err != nil {
			return 0, nil, fmt.Errorf("pq-tls: set handshake deadline: %w", err)
		}
		if err := t.signAndWritePQAuthFrame(tlsConn, state, remotePeerID, "client"); err != nil {
			return 0, nil, err
		}
		remoteAlgID, remotePubKey, err := t.readAndVerifyPQAuthFrame(tlsConn, state, remotePeerID, "server")
		if err != nil {
			return 0, nil, err
		}
		if err := writeFull(tlsConn, []byte{pqAuthAckByte}); err != nil {
			return 0, nil, fmt.Errorf("pq-tls: write client auth ack: %w", err)
		}
		return remoteAlgID, remotePubKey, nil
	}

	if err := tlsConn.SetDeadline(preAuthDeadline); err != nil {
		return 0, nil, fmt.Errorf("pq-tls: set pre-auth deadline: %w", err)
	}
	remoteAlgID, remotePubKey, err := t.readAndVerifyPQAuthFrame(tlsConn, state, remotePeerID, "client")
	if err != nil {
		return 0, nil, err
	}
	if err := tlsConn.SetDeadline(overallDeadline); err != nil {
		return 0, nil, fmt.Errorf("pq-tls: set handshake deadline: %w", err)
	}
	if err := t.signAndWritePQAuthFrame(tlsConn, state, remotePeerID, "server"); err != nil {
		return 0, nil, err
	}
	var ack [1]byte
	if _, err := io.ReadFull(tlsConn, ack[:]); err != nil {
		return 0, nil, fmt.Errorf("pq-tls: read client auth ack: %w", err)
	}
	if ack[0] != pqAuthAckByte {
		return 0, nil, errPQAuthAckFailed
	}
	return remoteAlgID, remotePubKey, nil
}

func (t *pqTLSTransport) signAndWritePQAuthFrame(
	tlsConn *tls.Conn,
	state *tls.ConnectionState,
	remotePeerID peer.ID,
	localRole string,
) error {
	localCtx := buildPQBindingContext(t.localPeer, remotePeerID, localRole)
	localEKM, err := state.ExportKeyingMaterial(PQTLSExporterLabel, localCtx, pqExporterLen)
	if err != nil {
		return fmt.Errorf("pq-tls: export local keying material: %w", err)
	}
	localSig, err := t.pqIdentity.Sign(localEKM)
	if err != nil {
		return fmt.Errorf("pq-tls: sign channel binding: %w", err)
	}
	localFrame, err := encodePQAuthFrame(t.pqIdentity.AlgID, t.pqIdentity.PubKey, localSig)
	if err != nil {
		return fmt.Errorf("pq-tls: encode auth frame: %w", err)
	}
	if err := writeFull(tlsConn, localFrame); err != nil {
		return fmt.Errorf("pq-tls: write %s auth frame: %w", localRole, err)
	}
	return nil
}

func (t *pqTLSTransport) readAndVerifyPQAuthFrame(
	tlsConn *tls.Conn,
	state *tls.ConnectionState,
	remotePeerID peer.ID,
	remoteRole string,
) (uint32, []byte, error) {
	remoteAlgID, remotePubKey, remoteSig, err := readPQAuthFrame(tlsConn)
	if err != nil {
		return 0, nil, fmt.Errorf("pq-tls: read %s auth frame: %w", remoteRole, err)
	}
	remoteCtx := buildPQBindingContext(remotePeerID, t.localPeer, remoteRole)
	remoteEKM, err := state.ExportKeyingMaterial(PQTLSExporterLabel, remoteCtx, pqExporterLen)
	if err != nil {
		return 0, nil, fmt.Errorf("pq-tls: export remote keying material: %w", err)
	}
	if err := t.pqIdentity.Verify(remotePeerID, remoteAlgID, remotePubKey, remoteEKM, remoteSig); err != nil {
		return 0, nil, fmt.Errorf("pq-tls: verify %s identity: %w", remoteRole, err)
	}
	return remoteAlgID, remotePubKey, nil
}

// buildPQBindingContext deterministically encodes (signerPeerID, verifierPeerID, role)
// with length prefixes so channel-binding contexts are unambiguous and role-separated.
func buildPQBindingContext(signer, verifier peer.ID, role string) []byte {
	sBytes := []byte(signer)
	vBytes := []byte(verifier)
	rBytes := []byte(role)
	buf := make([]byte, 0, 12+len(sBytes)+len(vBytes)+len(rBytes))
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(sBytes)))
	buf = append(buf, sBytes...)
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(vBytes)))
	buf = append(buf, vBytes...)
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(rBytes)))
	buf = append(buf, rBytes...)
	return buf
}

func encodePQAuthFrame(algID uint32, pubKey, sig []byte) ([]byte, error) {
	if len(pubKey) == 0 || len(sig) == 0 {
		return nil, errInvalidPQFrame
	}
	payloadLen := uint64(minPQAuthPayloadLen) + uint64(len(pubKey)) + uint64(len(sig))
	if payloadLen > maxPQAuthPayloadLen {
		return nil, errPQFrameTooLarge
	}
	buf := make([]byte, pqAuthFrameHeaderLen+int(payloadLen))
	binary.BigEndian.PutUint32(buf[0:4], uint32(payloadLen))
	binary.BigEndian.PutUint32(buf[4:8], algID)
	binary.BigEndian.PutUint32(buf[8:12], uint32(len(pubKey)))
	copy(buf[12:12+len(pubKey)], pubKey)
	sigLenOffset := 12 + len(pubKey)
	binary.BigEndian.PutUint32(buf[sigLenOffset:sigLenOffset+4], uint32(len(sig)))
	copy(buf[sigLenOffset+4:], sig)
	return buf, nil
}

func readPQAuthFrame(r io.Reader) (uint32, []byte, []byte, error) {
	var hdr [pqAuthFrameHeaderLen]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, nil, err
	}
	payloadLen := binary.BigEndian.Uint32(hdr[:])
	if payloadLen > maxPQAuthPayloadLen {
		return 0, nil, nil, errPQFrameTooLarge
	}
	if payloadLen < minPQAuthPayloadLen {
		return 0, nil, nil, errInvalidPQFrame
	}
	payload := make([]byte, payloadLen)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, nil, err
	}
	algID := binary.BigEndian.Uint32(payload[0:4])
	pubLen := binary.BigEndian.Uint32(payload[4:8])
	if pubLen == 0 || uint64(pubLen) > uint64(payloadLen-minPQAuthPayloadLen) {
		return 0, nil, nil, errInvalidPQFrame
	}
	sigLenOffset := 8 + int(pubLen)
	sigLen := binary.BigEndian.Uint32(payload[sigLenOffset : sigLenOffset+4])
	if sigLen == 0 || uint64(minPQAuthPayloadLen)+uint64(pubLen)+uint64(sigLen) != uint64(payloadLen) {
		return 0, nil, nil, errInvalidPQFrame
	}
	pubKey := slices.Clone(payload[8:sigLenOffset])
	sig := slices.Clone(payload[sigLenOffset+4:])
	return algID, pubKey, sig, nil
}

func writeFull(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func validatePQPeerIdentityConfig(cfg *PQPeerIdentityConfig) error {
	if cfg == nil {
		return nil
	}
	if cfg.Sign == nil {
		return errors.New("pq-tls: PQPeerIdentityConfig.Sign must not be nil")
	}
	if cfg.Verify == nil {
		return errors.New("pq-tls: PQPeerIdentityConfig.Verify must not be nil")
	}
	if len(cfg.PubKey) == 0 {
		return errors.New("pq-tls: PQPeerIdentityConfig.PubKey must not be empty")
	}
	if uint64(len(cfg.PubKey)) > uint64(maxPQAuthPayloadLen-minPQAuthPayloadLen-1) {
		return errPQFrameTooLarge
	}
	return nil
}

func clonePQPeerIdentityConfig(cfg *PQPeerIdentityConfig) *PQPeerIdentityConfig {
	if cfg == nil {
		return nil
	}
	cp := *cfg
	cp.PubKey = slices.Clone(cfg.PubKey)
	return &cp
}

type pqTLSConn struct {
	*tls.Conn

	localPeer       peer.ID
	remotePeer      peer.ID
	remotePubKey    ci.PubKey
	connectionState network.ConnectionState

	closeOnce sync.Once
	onClose   func()
}

var _ sec.SecureConn = (*pqTLSConn)(nil)

func (c *pqTLSConn) LocalPeer() peer.ID {
	return c.localPeer
}

func (c *pqTLSConn) RemotePeer() peer.ID {
	return c.remotePeer
}

func (c *pqTLSConn) RemotePublicKey() ci.PubKey {
	return c.remotePubKey
}

func (c *pqTLSConn) ConnState() network.ConnectionState {
	return c.connectionState
}

func (c *pqTLSConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		if c.onClose != nil {
			c.onClose()
		}
		err = c.Conn.Close()
	})
	return err
}

type pqPeerRegistry struct {
	mu    sync.RWMutex
	peers map[peer.ID]map[uint64]PQPeerInfo
}

func newPQPeerRegistry() *pqPeerRegistry {
	return &pqPeerRegistry{
		peers: make(map[peer.ID]map[uint64]PQPeerInfo),
	}
}

func (r *pqPeerRegistry) add(connID uint64, info PQPeerInfo) {
	info.PQPubKey = slices.Clone(info.PQPubKey)
	r.mu.Lock()
	defer r.mu.Unlock()
	conns, ok := r.peers[info.PeerID]
	if !ok {
		conns = make(map[uint64]PQPeerInfo)
		r.peers[info.PeerID] = conns
	}
	conns[connID] = info
}

func (r *pqPeerRegistry) remove(peerID peer.ID, connID uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	conns, ok := r.peers[peerID]
	if !ok {
		return
	}
	delete(conns, connID)
	if len(conns) == 0 {
		delete(r.peers, peerID)
	}
}

func (r *pqPeerRegistry) get(peerID peer.ID) (PQPeerInfo, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	conns := r.peers[peerID]
	if len(conns) == 0 {
		return PQPeerInfo{}, false
	}
	var (
		bestID uint64
		best   PQPeerInfo
		found  bool
	)
	for id, info := range conns {
		if !found || id > bestID {
			bestID = id
			best = info
			found = true
		}
	}
	best.PQPubKey = slices.Clone(best.PQPubKey)
	return best, true
}
