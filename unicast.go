package p2p

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/libp2p/go-libp2p/core"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/multiformats/go-multiaddr"
	msmux "github.com/multiformats/go-multistream"
	"github.com/multiformats/go-varint"
	"github.com/pkg/errors"
	"go.uber.org/zap"
)

// UnicastConfig bounds the resources used by unicast streams of one host.
// A zero field takes its value from DefaultUnicastConfig.
type UnicastConfig struct {
	// ReadTimeout is the absolute time an inbound stream may take to deliver
	// its whole message. The read slot is also held while the stream is
	// closed or reset after the read, which ReadTimeout does not bound, so a
	// slot may be held somewhat longer; the read limits cover that phase too.
	ReadTimeout time.Duration `yaml:"readTimeout"`
	// WriteTimeout bounds one outbound Unicast call, from connecting through
	// closing the stream. A caller deadline that is earlier takes precedence.
	WriteTimeout time.Duration `yaml:"writeTimeout"`
	// MaxConcurrentReads is the number of inbound streams being read at once,
	// summed over all peers, including streams being closed or reset after
	// their read. Each read buffers at most MaxMessageSize+1 bytes.
	MaxConcurrentReads int `yaml:"maxConcurrentReads"`
	// MaxConcurrentReadsPerPeer is the number of inbound streams of one peer
	// being read at once.
	MaxConcurrentReadsPerPeer int `yaml:"maxConcurrentReadsPerPeer"`
	// MaxConcurrentReadsPerIP is the number of inbound streams being read at
	// once from one remote IPv4 address or IPv6 /64, summed over the peer IDs
	// using it. An IPv4-mapped IPv6 address counts as the IPv4 address.
	// Loopback and private addresses are not exempt. Zero means
	// max(MaxConcurrentReadsPerPeer, MaxConcurrentReads/4) of the final
	// configuration, 64 with the defaults; DefaultUnicastConfig leaves it zero
	// so that a copy with a smaller MaxConcurrentReads stays valid.
	MaxConcurrentReadsPerIP int `yaml:"maxConcurrentReadsPerIP"`
	// MaxConcurrentReadsPerSubnet is the number of inbound streams being read
	// at once from one IPv4 /24 or IPv6 /48. Zero disables the subnet limit,
	// which is the default.
	MaxConcurrentReadsPerSubnet int `yaml:"maxConcurrentReadsPerSubnet"`
	// MaxConcurrentReadsNoIP is the number of inbound streams being read at
	// once over connections without a usable remote IP, such as relayed
	// connections. They all share this one bucket. Zero means the final
	// MaxConcurrentReadsPerIP; DefaultUnicastConfig leaves it zero so that it
	// follows that limit.
	MaxConcurrentReadsNoIP int `yaml:"maxConcurrentReadsNoIP"`
	// HandlerWorkers is the number of unicast callbacks running at once.
	HandlerWorkers int `yaml:"handlerWorkers"`
	// HandlerRunningPerPeer is the number of callbacks of one peer running at
	// once. Workers take messages from peers in turn, so a peer with slow
	// callbacks holds at most this many workers. With more than one worker it
	// must be below HandlerWorkers, so one peer always leaves a worker free.
	// Zero means max(1, min(DefaultUnicastConfig.HandlerRunningPerPeer, HandlerWorkers/2)).
	HandlerRunningPerPeer int `yaml:"handlerRunningPerPeer"`
	// HandlerQueueSize is the number of received messages waiting for a
	// worker. A message that does not fit is dropped and counted.
	HandlerQueueSize int `yaml:"handlerQueueSize"`
	// HandlerQueuePerPeer is the number of messages of one peer that may be
	// waiting or running at once.
	HandlerQueuePerPeer int `yaml:"handlerQueuePerPeer"`
	// HandlerQueueBytes is the total payload size of messages waiting or
	// running. It must be at least MaxMessageSize. Zero means
	// max(DefaultUnicastConfig.HandlerQueueBytes, 8*HandlerQueueBytesPerPeer).
	HandlerQueueBytes int `yaml:"handlerQueueBytes"`
	// HandlerQueueBytesPerPeer is the payload size of messages of one peer
	// waiting or running. It must be at least MaxMessageSize. Zero means
	// max(DefaultUnicastConfig.HandlerQueueBytesPerPeer, 2*MaxMessageSize),
	// capped at HandlerQueueBytes.
	HandlerQueueBytesPerPeer int `yaml:"handlerQueueBytesPerPeer"`
	// CloseTimeout is how long Host.Close waits for running callbacks after
	// cancelling their context.
	CloseTimeout time.Duration `yaml:"closeTimeout"`
}

// DefaultUnicastConfig is the default unicast resource configuration. Fields
// whose default derives from other fields (MaxConcurrentReadsPerIP,
// MaxConcurrentReadsNoIP) are zero here and filled in by NewHost.
var DefaultUnicastConfig = UnicastConfig{
	ReadTimeout:               15 * time.Second,
	WriteTimeout:              15 * time.Second,
	MaxConcurrentReads:        256,
	MaxConcurrentReadsPerPeer: 16,
	HandlerWorkers:            16,
	HandlerRunningPerPeer:     4,
	HandlerQueueSize:          1024,
	HandlerQueuePerPeer:       128,
	HandlerQueueBytes:         256 << 20,
	HandlerQueueBytesPerPeer:  32 << 20,
	CloseTimeout:              5 * time.Second,
}

// WithUnicastConfig sets the unicast resource configuration. Zero fields take
// their defaults; the result is validated by NewHost.
func WithUnicastConfig(ucfg UnicastConfig) Option {
	return func(cfg *Config) error {
		cfg.Unicast = ucfg
		return nil
	}
}

// withDefaults fills zero fields. Byte budgets that are not set follow the
// max message size, so that raising only MaxMessageSize keeps a working
// configuration with the default proportions.
func (c UnicastConfig) withDefaults(maxMessageSize int) UnicastConfig {
	d := DefaultUnicastConfig
	if c.ReadTimeout == 0 {
		c.ReadTimeout = d.ReadTimeout
	}
	if c.WriteTimeout == 0 {
		c.WriteTimeout = d.WriteTimeout
	}
	if c.MaxConcurrentReads == 0 {
		c.MaxConcurrentReads = d.MaxConcurrentReads
	}
	if c.MaxConcurrentReadsPerPeer == 0 {
		c.MaxConcurrentReadsPerPeer = d.MaxConcurrentReadsPerPeer
	}
	// One IP may hold a quarter of the pool, and at least what one peer may.
	if c.MaxConcurrentReadsPerIP == 0 {
		c.MaxConcurrentReadsPerIP = max(c.MaxConcurrentReadsPerPeer, c.MaxConcurrentReads/4)
	}
	// Connections without an IP share one bucket, sized like one IP.
	if c.MaxConcurrentReadsNoIP == 0 {
		c.MaxConcurrentReadsNoIP = c.MaxConcurrentReadsPerIP
	}
	if c.HandlerWorkers == 0 {
		c.HandlerWorkers = d.HandlerWorkers
	}
	if c.HandlerQueueSize == 0 {
		c.HandlerQueueSize = d.HandlerQueueSize
	}
	if c.HandlerQueuePerPeer == 0 {
		c.HandlerQueuePerPeer = d.HandlerQueuePerPeer
	}
	if c.CloseTimeout == 0 {
		c.CloseTimeout = d.CloseTimeout
	}
	if c.HandlerRunningPerPeer == 0 {
		c.HandlerRunningPerPeer = max(1, min(d.HandlerRunningPerPeer, c.HandlerWorkers/2))
	}
	// A peer may queue at least two messages of the maximum size, and the
	// total budget covers at least eight such peers.
	perPeerBytes := max(d.HandlerQueueBytesPerPeer, 2*effectiveMaxMessageSize(maxMessageSize))
	if c.HandlerQueueBytes == 0 {
		perPeer := c.HandlerQueueBytesPerPeer
		if perPeer <= 0 {
			perPeer = perPeerBytes
		}
		c.HandlerQueueBytes = max(d.HandlerQueueBytes, 8*perPeer)
	}
	if c.HandlerQueueBytesPerPeer == 0 {
		c.HandlerQueueBytesPerPeer = min(perPeerBytes, c.HandlerQueueBytes)
	}
	return c
}

// effectiveMaxMessageSize returns the max message size the host enforces.
func effectiveMaxMessageSize(size int) int {
	if size <= 0 {
		return DefaultConfig.MaxMessageSize
	}
	return size
}

func (c UnicastConfig) validate(maxMessageSize int) error {
	maxMessageSize = effectiveMaxMessageSize(maxMessageSize)
	switch {
	case c.ReadTimeout < 0, c.WriteTimeout < 0, c.CloseTimeout < 0:
		return errors.New("unicast timeouts must not be negative")
	case c.MaxConcurrentReads < 0, c.MaxConcurrentReadsPerPeer < 0,
		c.MaxConcurrentReadsPerIP < 0, c.MaxConcurrentReadsPerSubnet < 0, c.MaxConcurrentReadsNoIP < 0,
		c.HandlerWorkers < 0, c.HandlerRunningPerPeer < 0, c.HandlerQueueSize < 0, c.HandlerQueuePerPeer < 0,
		c.HandlerQueueBytes < 0, c.HandlerQueueBytesPerPeer < 0:
		return errors.New("unicast limits must not be negative")
	case c.MaxConcurrentReadsPerPeer > c.MaxConcurrentReads:
		return errors.New("unicast per-peer read limit exceeds the total read limit")
	case c.MaxConcurrentReadsPerIP > c.MaxConcurrentReads,
		c.MaxConcurrentReadsPerSubnet > c.MaxConcurrentReads,
		c.MaxConcurrentReadsNoIP > c.MaxConcurrentReads:
		return errors.New("unicast per-source read limit exceeds the total read limit")
	case c.HandlerQueuePerPeer > c.HandlerWorkers+c.HandlerQueueSize:
		return errors.New("unicast per-peer handler limit exceeds the handler capacity")
	case c.HandlerRunningPerPeer > c.HandlerWorkers,
		c.HandlerWorkers > 1 && c.HandlerRunningPerPeer >= c.HandlerWorkers:
		return errors.New("unicast per-peer running limit must leave a worker for other peers")
	case c.HandlerQueueBytesPerPeer > c.HandlerQueueBytes:
		return errors.New("unicast per-peer handler byte budget exceeds the total byte budget")
	case c.HandlerQueueBytes < maxMessageSize, c.HandlerQueueBytesPerPeer < maxMessageSize:
		return errors.New("unicast handler byte budget is smaller than the max message size")
	}
	return nil
}

// UnicastStats reports inbound unicast counters and gauges. Counters only
// grow; gauges are current values. Every field is read from an atomic, so
// UnicastStats takes no lock and can be polled for metrics at any rate.
// ReadsActive, IPBuckets and SubnetBuckets come from one snapshot; the other
// fields are sampled independently and may be a moment apart.
type UnicastStats struct {
	// ReadRejected counts streams reset because a read limit was reached. It
	// is the sum of the ReadRejected* counters by reason.
	ReadRejected uint64
	// ReadRejectedGlobal counts rejections by MaxConcurrentReads.
	ReadRejectedGlobal uint64
	// ReadRejectedPeer counts rejections by MaxConcurrentReadsPerPeer.
	ReadRejectedPeer uint64
	// ReadRejectedIP counts rejections by MaxConcurrentReadsPerIP.
	ReadRejectedIP uint64
	// ReadRejectedSubnet counts rejections by MaxConcurrentReadsPerSubnet.
	ReadRejectedSubnet uint64
	// ReadRejectedNoIP counts rejections by MaxConcurrentReadsNoIP.
	ReadRejectedNoIP uint64
	// ReadTimeouts counts streams reset because the message was not read
	// within ReadTimeout.
	ReadTimeouts uint64
	// HandlerDropped counts fully read messages dropped because the handler
	// budget was full or the host was closing.
	HandlerDropped uint64

	// ReadsActive is the number of inbound streams being read (read slots
	// in use, all sources).
	ReadsActive int64
	// IPBuckets is the number of IP buckets holding a read slot. It is at
	// most ReadsActive of the same snapshot.
	IPBuckets int64
	// SubnetBuckets is the number of subnet buckets holding a read slot. It
	// is at most ReadsActive of the same snapshot and stays zero while the
	// subnet limit is disabled.
	SubnetBuckets int64
	// HandlerQueued is the number of read messages waiting for a handler
	// worker.
	HandlerQueued int64
}

// UnicastStats returns the inbound unicast counters and gauges.
func (h *Host) UnicastStats() UnicastStats {
	r := &h.unicastReads
	s := UnicastStats{
		ReadRejectedGlobal: r.rejected[rejectGlobal].Load(),
		ReadRejectedPeer:   r.rejected[rejectPeer].Load(),
		ReadRejectedIP:     r.rejected[rejectIP].Load(),
		ReadRejectedSubnet: r.rejected[rejectSubnet].Load(),
		ReadRejectedNoIP:   r.rejected[rejectNoIP].Load(),
		ReadTimeouts:       r.timeouts.Load(),
	}
	s.ReadsActive, s.IPBuckets, s.SubnetBuckets = r.readGauges()
	s.ReadRejected = s.ReadRejectedGlobal + s.ReadRejectedPeer + s.ReadRejectedIP + s.ReadRejectedSubnet + s.ReadRejectedNoIP
	if h.unicastHandlers != nil {
		s.HandlerDropped = h.unicastHandlers.dropped.Load()
		s.HandlerQueued = h.unicastHandlers.queued.Load()
	}
	return s
}

// handleUnicastStream reads one message from an inbound stream and hands it to
// the handler pool. The read slot is held while reading and closing the stream.
func (h *Host) handleUnicastStream(stream core.Stream, callback HandleUnicast) {
	remotePeer := stream.Conn().RemotePeer()
	if h.peerManager != nil && h.peerManager.Blocked(remotePeer) {
		_ = stream.Reset()
		return
	}
	src := remotePeer.String()
	if !h.allowUnicast(src) {
		Logger().Warn("Drop unicast stream due to high traffic volume.", zap.String("peer", src))
		_ = stream.Reset()
		return
	}
	remoteAddr := stream.Conn().RemoteMultiaddr()
	releaseSlot, reject := h.unicastReads.acquire(&h.cfg.Unicast, remotePeer, unicastSourceOf(remoteAddr))
	if reject != rejectNone {
		Logger().Warn("Drop unicast stream due to concurrent read limit.",
			zap.String("peer", src), zap.Stringer("limit", reject))
		_ = stream.Reset()
		return
	}
	// The slot is returned when the read ends, also if it panics, and covers
	// the Close or Reset of the stream.
	data, ok := func() ([]byte, bool) {
		defer releaseSlot()
		return h.readUnicastStream(stream)
	}()
	if !ok {
		return
	}
	addr := peer.AddrInfo{
		ID:    remotePeer,
		Addrs: []multiaddr.Multiaddr{remoteAddr},
	}
	if !h.unicastHandlers.submit(remotePeer, len(data), func(ctx context.Context) {
		// Messages queued before the peer was blocked are not delivered.
		if h.peerManager != nil && h.peerManager.Blocked(remotePeer) {
			return
		}
		if err := callback(ctx, addr, data); err != nil {
			Logger().Error("Error when processing a unicast message.", zap.Error(err))
		}
	}) {
		Logger().Warn("Drop unicast message due to handler budget.", zap.String("peer", src))
	}
}

func (h *Host) readUnicastStream(stream core.Stream) ([]byte, bool) {
	if err := stream.SetReadDeadline(time.Now().Add(h.cfg.Unicast.ReadTimeout)); err != nil {
		_ = stream.Reset()
		return nil, false
	}
	maxMsgSize := effectiveMaxMessageSize(h.cfg.MaxMessageSize)
	data, err := io.ReadAll(io.LimitReader(stream, int64(maxMsgSize)+1))
	if err != nil {
		if isTimeout(err) {
			h.unicastReads.timeouts.Add(1)
		}
		Logger().Error("Error when subscribing a unicast message.", zap.Error(err))
		_ = stream.Reset()
		return nil, false
	}
	if len(data) > maxMsgSize {
		_ = stream.Reset()
		return nil, false
	}
	if err := stream.Close(); err != nil {
		_ = stream.Reset()
	}
	return data, true
}

// isTimeout reports whether err is a deadline error, as returned by a stream
// whose read deadline passed.
func isTimeout(err error) bool {
	var te interface{ Timeout() bool }
	return errors.Is(err, os.ErrDeadlineExceeded) || (errors.As(err, &te) && te.Timeout())
}

// UnicastPhase identifies the step of Unicast that failed.
type UnicastPhase string

// Unicast phases, in the order they run.
const (
	UnicastPhaseConnect   UnicastPhase = "connect"
	UnicastPhaseOpen      UnicastPhase = "open stream"
	UnicastPhaseNegotiate UnicastPhase = "negotiate protocol"
	UnicastPhaseWrite     UnicastPhase = "write"
	UnicastPhaseClose     UnicastPhase = "close stream"
)

// NegotiationFailure classifies an answer from the remote peer during
// protocol negotiation that shows it does not follow the protocol.
type NegotiationFailure string

// Negotiation failures. They are only reported when the remote peer sent
// complete data; I/O errors such as resets, EOF and timeouts are not.
const (
	// NegotiationNotSupported: the peer answered "na" for the protocol.
	NegotiationNotSupported NegotiationFailure = "protocol not supported"
	// NegotiationUnexpectedProtocol: the peer confirmed a different protocol.
	NegotiationUnexpectedProtocol NegotiationFailure = "unexpected protocol"
	// NegotiationBadHeader: the peer sent a different multistream header.
	NegotiationBadHeader NegotiationFailure = "unexpected multistream header"
	// NegotiationMalformed: a negotiation message was too long, had an
	// invalid length prefix or lacked the trailing newline.
	NegotiationMalformed NegotiationFailure = "malformed message"
)

// UnicastError is returned by Unicast. Phase tells which step failed;
// Negotiation is set only when the remote peer answered the protocol
// negotiation with a failure, as opposed to an I/O error.
type UnicastError struct {
	Phase       UnicastPhase
	Negotiation NegotiationFailure
	// PeerFault reports that the failure was a negotiation answer received on
	// a direct, authenticated connection to the target peer. Only such
	// failures count towards blocking the peer.
	PeerFault bool
	Err       error
}

func (e *UnicastError) Error() string {
	if e.Negotiation != "" {
		return fmt.Sprintf("unicast %s: %s: %v", e.Phase, e.Negotiation, e.Err)
	}
	return fmt.Sprintf("unicast %s: %v", e.Phase, e.Err)
}

func (e *UnicastError) Unwrap() error { return e.Err }

// unicast sends data on a new stream. The whole call is bounded by the earlier
// of the caller's deadline and WriteTimeout, and cancelling ctx resets the
// stream at any point. Every error is a *UnicastError.
func (h *Host) unicast(ctx context.Context, target core.PeerAddrInfo, topic string, data []byte) error {
	deadline := time.Now().Add(h.cfg.Unicast.WriteTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	fail := func(phase UnicastPhase, err error) error {
		return &UnicastError{Phase: phase, Err: contextCause(ctx, err)}
	}
	// Dial errors are never attributed to the target: security negotiation
	// runs before the remote identity is authenticated.
	if err := h.host.Connect(ctx, target); err != nil {
		return fail(UnicastPhaseConnect, err)
	}
	// Open the stream on the existing connection only. A redial here would
	// mix dial errors into the stream phase.
	stream, err := h.host.Network().NewStream(network.WithNoDial(ctx, "unicast"), target.ID)
	if err != nil {
		return fail(UnicastPhaseOpen, err)
	}
	// Reset the stream as soon as ctx ends, so that a blocked negotiation,
	// Write or Close returns without waiting for the stream deadline.
	stop := context.AfterFunc(ctx, func() { _ = stream.Reset() })
	abort := func(phase UnicastPhase, err error) error {
		stop()
		_ = stream.Reset()
		return fail(phase, err)
	}
	if err = stream.SetDeadline(deadline); err != nil {
		return abort(UnicastPhaseOpen, err)
	}
	if err = stream.SetProtocol(protocol.ID(topic)); err != nil {
		return abort(UnicastPhaseOpen, err)
	}
	// The protocol answer is always checked before the message is reported
	// as sent, whatever the peerstore has cached for the peer.
	proto := protocol.ID(topic)
	if _, err = stream.Write(negotiationProposal(proto)); err != nil {
		return abort(UnicastPhaseNegotiate, err)
	}
	answer := make(chan negotiationResult, 1)
	readAnswer := func() {
		failure, err := readNegotiationAnswer(stream, proto)
		answer <- negotiationResult{failure, err}
	}
	negotiationFailed := func(res negotiationResult) error {
		uerr := abort(UnicastPhaseNegotiate, res.err).(*UnicastError)
		if res.failure != "" && ctx.Err() == nil {
			uerr.Negotiation = res.failure
			uerr.PeerFault = h.authenticatedDirect(stream.Conn(), target.ID)
		}
		return uerr
	}
	if len(data) <= eagerNegotiationMaxPayload {
		// A small payload is written in one go, so waiting for the answer
		// first costs no more than the go-multistream lazy client, whose
		// Close waits for the answer too. The answer is then read before the
		// peer can react to the payload, for example with a reset.
		readAnswer()
		res := <-answer
		if res.err != nil {
			return negotiationFailed(res)
		}
		answer <- res
	} else {
		// A large payload is written while the answer is read, so that the
		// handshake round trip overlaps the transfer as with the lazy
		// client. A peer that rejects the protocol and resets the stream
		// before the answer is read is reported as an I/O error and not
		// counted.
		go readAnswer()
	}
	if _, err = stream.Write(data); err != nil {
		// The peer may have rejected the protocol and then closed the
		// stream; report the rejection if it was received in full. The
		// reset in abort ends the reader if it is still waiting.
		werr := abort(UnicastPhaseWrite, err)
		if res := <-answer; res.err != nil && res.failure != "" {
			return negotiationFailed(res)
		}
		return werr
	}
	// The read side must stay open until the answer is read, so wait for it
	// before closing. The stream deadline and the ctx reset bound the wait.
	if res := <-answer; res.err != nil {
		return negotiationFailed(res)
	}
	if err = stream.Close(); err != nil {
		return abort(UnicastPhaseClose, err)
	}
	if !stop() {
		// ctx ended while closing and the stream may have been reset.
		return fail(UnicastPhaseClose, errors.New("unicast interrupted"))
	}
	return nil
}

// eagerNegotiationMaxPayload is the largest payload for which Unicast waits
// for the protocol answer before writing it.
const eagerNegotiationMaxPayload = 64 << 10

// plaintextSecurityID is the protocol ID of libp2p's insecure transport. It is
// spelled out because the package that declares it moved between versions.
const plaintextSecurityID = "/plaintext/2.0.0"

// authenticatedDirect reports whether conn is a direct connection whose remote
// identity was authenticated as target.
func (h *Host) authenticatedDirect(conn network.Conn, target peer.ID) bool {
	if !h.cfg.SecureIO || conn == nil || conn.RemotePeer() != target {
		return false
	}
	if sec := conn.ConnState().Security; sec == "" || sec == plaintextSecurityID {
		return false
	}
	if conn.Stat().Limited {
		return false
	}
	if _, err := conn.RemoteMultiaddr().ValueForProtocol(multiaddr.P_CIRCUIT); err == nil {
		return false
	}
	return true
}

// negotiateUnicastProtocol runs the multistream-select handshake as the
// initiator and waits for the answer. On failure it returns a non-empty
// NegotiationFailure only when the peer sent a complete answer that rejects
// the protocol or is malformed; I/O errors leave it empty.
func negotiateUnicastProtocol(rw io.ReadWriter, proto protocol.ID) (NegotiationFailure, error) {
	if _, err := rw.Write(negotiationProposal(proto)); err != nil {
		return "", err
	}
	return readNegotiationAnswer(rw, proto)
}

type negotiationResult struct {
	failure NegotiationFailure
	err     error
}

// negotiationProposal is the multistream header followed by the protocol.
func negotiationProposal(proto protocol.ID) []byte {
	var buf bytes.Buffer
	writeDelimited(&buf, msmux.ProtocolID)
	writeDelimited(&buf, string(proto))
	return buf.Bytes()
}

// readNegotiationAnswer reads the responder's header and its answer to the
// proposal. See negotiateUnicastProtocol for the meaning of the results.
func readNegotiationAnswer(r io.Reader, proto protocol.ID) (NegotiationFailure, error) {
	nr := &negotiationReader{r: r}
	header, failure, err := nr.readToken()
	if err != nil {
		return failure, err
	}
	if header != msmux.ProtocolID {
		return NegotiationBadHeader, errors.Errorf("got header %q", header)
	}
	answer, failure, err := nr.readToken()
	if err != nil {
		return failure, err
	}
	switch answer {
	case string(proto):
		return "", nil
	case "na":
		return NegotiationNotSupported, msmux.ErrNotSupported[protocol.ID]{Protos: []protocol.ID{proto}}
	default:
		return NegotiationUnexpectedProtocol, msmux.ErrUnrecognizedResponse[protocol.ID]{Actual: protocol.ID(answer), Expected: proto}
	}
}

// maxNegotiationMessage matches the limit of go-multistream.
const maxNegotiationMessage = 1024

func writeDelimited(buf *bytes.Buffer, msg string) {
	var lenBuf [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(lenBuf[:], uint64(len(msg)+1))
	buf.Write(lenBuf[:n])
	buf.WriteString(msg)
	buf.WriteByte('\n')
}

// negotiationReader reads length-prefixed negotiation messages byte by byte,
// so that it never consumes data beyond the negotiation and can tell I/O
// errors from malformed content.
type negotiationReader struct {
	r io.Reader
}

func (n *negotiationReader) ReadByte() (byte, error) {
	var b [1]byte
	if _, err := io.ReadFull(n.r, b[:]); err != nil {
		return 0, err
	}
	return b[0], nil
}

// readLength reads the uvarint length prefix of a negotiation message with
// the same rules as go-multistream: minimal encoding, at most 63 bits.
func (n *negotiationReader) readLength() (uint64, NegotiationFailure, error) {
	length, err := varint.ReadUvarint(n)
	if errors.Is(err, varint.ErrOverflow) || errors.Is(err, varint.ErrNotMinimal) {
		return 0, NegotiationMalformed, err
	}
	return length, "", err
}

func (n *negotiationReader) readToken() (string, NegotiationFailure, error) {
	length, failure, err := n.readLength()
	if err != nil {
		return "", failure, err
	}
	if length > maxNegotiationMessage {
		return "", NegotiationMalformed, msmux.ErrTooLarge
	}
	msg := make([]byte, length)
	if _, err := io.ReadFull(n.r, msg); err != nil {
		return "", "", err
	}
	if length == 0 || msg[length-1] != '\n' {
		return "", NegotiationMalformed, errors.New("negotiation message without trailing newline")
	}
	return string(msg[:length-1]), "", nil
}

// contextCause attaches the context error when ctx has ended, because libp2p
// and a stream reset by the context report it as a plain stream error.
func contextCause(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return errors.Wrap(ctxErr, err.Error())
	}
	return err
}

// countsTowardsBlock reports whether a send error counts towards blocking the
// target: only a negotiation answer received on a direct, authenticated
// connection to the target does. Dial, open, write and close errors, I/O
// errors during negotiation, relayed connections and errors from anything
// other than unicast never count, whatever their wrapped causes are.
func (h *Host) countsTowardsBlock(err error) bool {
	var uerr *UnicastError
	return errors.As(err, &uerr) && uerr.PeerFault
}

type unicastJob struct {
	size int
	run  func(context.Context)
}

// peerHandlerQueue holds the messages of one peer. It exists while the peer
// has messages waiting or running.
type peerHandlerQueue struct {
	id      peer.ID
	jobs    []unicastJob // waiting, oldest first
	running int
	pending int // waiting or running
	bytes   int // payload of waiting or running messages
	ready   bool
}

// unicastHandlerPool runs unicast callbacks on a fixed number of workers.
// Messages wait in per-peer queues, and workers take them from the peers in
// turn (round robin). A peer is only offered to workers while it has fewer
// than HandlerRunningPerPeer callbacks running, so workers never wait on one
// peer's quota and a peer with slow callbacks cannot hold every worker.
// Admission is limited by total and per-peer message counts and payload
// bytes; messages that do not fit are dropped and counted. Admission and
// queueing happen under one lock, so close sees every admitted message.
type unicastHandlerPool struct {
	cfg    UnicastConfig
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	cond    *sync.Cond
	closed  bool
	pending int // waiting or running, all peers
	bytes   int
	peers   map[peer.ID]*peerHandlerQueue
	ready   []*peerHandlerQueue // peers with waiting messages and a free running slot

	dropped atomic.Uint64
	queued  atomic.Int64 // messages waiting for a worker
}

func newUnicastHandlerPool(cfg UnicastConfig) *unicastHandlerPool {
	ctx, cancel := context.WithCancel(context.Background())
	p := &unicastHandlerPool{
		cfg:    cfg,
		ctx:    ctx,
		cancel: cancel,
		peers:  make(map[peer.ID]*peerHandlerQueue),
	}
	p.cond = sync.NewCond(&p.mu)
	p.wg.Add(cfg.HandlerWorkers)
	for i := 0; i < cfg.HandlerWorkers; i++ {
		go p.worker()
	}
	return p
}

func (p *unicastHandlerPool) submit(from peer.ID, size int, run func(context.Context)) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	q := p.peers[from]
	if p.closed ||
		p.pending >= p.cfg.HandlerWorkers+p.cfg.HandlerQueueSize ||
		p.bytes+size > p.cfg.HandlerQueueBytes ||
		(q != nil && (q.pending >= p.cfg.HandlerQueuePerPeer || q.bytes+size > p.cfg.HandlerQueueBytesPerPeer)) {
		p.dropped.Add(1)
		return false
	}
	if q == nil {
		q = &peerHandlerQueue{id: from}
		p.peers[from] = q
	}
	q.jobs = append(q.jobs, unicastJob{size: size, run: run})
	p.queued.Add(1)
	q.pending++
	q.bytes += size
	p.pending++
	p.bytes += size
	p.markReadyLocked(q)
	return true
}

// markReadyLocked offers q to the workers if it has waiting messages and a
// free running slot.
func (p *unicastHandlerPool) markReadyLocked(q *peerHandlerQueue) {
	if q.ready || len(q.jobs) == 0 || q.running >= p.cfg.HandlerRunningPerPeer {
		return
	}
	q.ready = true
	p.ready = append(p.ready, q)
	p.cond.Signal()
}

// takeLocked removes the next message, taking peers in turn.
func (p *unicastHandlerPool) takeLocked() (*peerHandlerQueue, unicastJob) {
	q := p.ready[0]
	p.ready[0] = nil
	p.ready = p.ready[1:]
	q.ready = false
	job := q.jobs[0]
	q.jobs[0] = unicastJob{}
	q.jobs = q.jobs[1:]
	p.queued.Add(-1)
	q.running++
	p.markReadyLocked(q)
	return q, job
}

func (p *unicastHandlerPool) releaseLocked(q *peerHandlerQueue, job unicastJob) {
	q.pending--
	q.bytes -= job.size
	p.pending--
	p.bytes -= job.size
	if q.pending == 0 {
		delete(p.peers, q.id)
	}
}

func (p *unicastHandlerPool) worker() {
	defer p.wg.Done()
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		for len(p.ready) == 0 && !p.closed {
			p.cond.Wait()
		}
		if p.closed {
			return
		}
		q, job := p.takeLocked()
		p.mu.Unlock()
		p.runJob(job)
		p.mu.Lock()
		q.running--
		p.releaseLocked(q, job)
		p.markReadyLocked(q)
	}
}

func (p *unicastHandlerPool) runJob(job unicastJob) {
	if p.ctx.Err() != nil {
		p.dropped.Add(1)
		return
	}
	defer func() {
		if r := recover(); r != nil {
			Logger().Error("Panic when processing a unicast message.", zap.Any("panic", r))
		}
	}()
	job.run(p.ctx)
}

// close stops admission, drops waiting messages, cancels the callback
// context and waits up to CloseTimeout for running callbacks. A callback that
// ignores its context keeps running after close returns.
func (p *unicastHandlerPool) close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	for _, q := range p.peers {
		for _, job := range q.jobs {
			p.releaseLocked(q, job)
			p.queued.Add(-1)
			p.dropped.Add(1)
		}
		q.jobs = nil
		q.ready = false
	}
	p.ready = nil
	p.cond.Broadcast()
	p.mu.Unlock()
	p.cancel()
	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(p.cfg.CloseTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		Logger().Warn("Unicast callbacks did not return before close timeout.")
	}
}
