package p2p

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/libp2p/go-libp2p/core"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/multiformats/go-multiaddr"
	msmux "github.com/multiformats/go-multistream"
	"github.com/pkg/errors"
	"go.uber.org/zap"
)

// UnicastConfig bounds the resources used by unicast streams of one host.
// A zero field takes its value from DefaultUnicastConfig.
type UnicastConfig struct {
	// ReadTimeout is the absolute time an inbound stream may take to deliver
	// its whole message.
	ReadTimeout time.Duration `yaml:"readTimeout"`
	// WriteTimeout bounds one outbound Unicast call, from connecting through
	// closing the stream. A caller deadline that is earlier takes precedence.
	WriteTimeout time.Duration `yaml:"writeTimeout"`
	// MaxConcurrentReads is the number of inbound streams being read at once,
	// summed over all peers. Each read buffers at most MaxMessageSize+1 bytes.
	MaxConcurrentReads int `yaml:"maxConcurrentReads"`
	// MaxConcurrentReadsPerPeer is the number of inbound streams of one peer
	// being read at once.
	MaxConcurrentReadsPerPeer int `yaml:"maxConcurrentReadsPerPeer"`
	// HandlerWorkers is the number of unicast callbacks running at once.
	HandlerWorkers int `yaml:"handlerWorkers"`
	// HandlerQueueSize is the number of received messages waiting for a
	// worker. A message that does not fit is dropped and counted.
	HandlerQueueSize int `yaml:"handlerQueueSize"`
	// HandlerQueuePerPeer is the number of messages of one peer that may be
	// waiting or running at once.
	HandlerQueuePerPeer int `yaml:"handlerQueuePerPeer"`
	// HandlerQueueBytes is the total payload size of messages waiting or
	// running. It must be at least MaxMessageSize.
	HandlerQueueBytes int `yaml:"handlerQueueBytes"`
	// CloseTimeout is how long Host.Close waits for running callbacks after
	// cancelling their context.
	CloseTimeout time.Duration `yaml:"closeTimeout"`
}

// DefaultUnicastConfig is the default unicast resource configuration.
var DefaultUnicastConfig = UnicastConfig{
	ReadTimeout:               15 * time.Second,
	WriteTimeout:              15 * time.Second,
	MaxConcurrentReads:        256,
	MaxConcurrentReadsPerPeer: 16,
	HandlerWorkers:            16,
	HandlerQueueSize:          1024,
	HandlerQueuePerPeer:       128,
	HandlerQueueBytes:         256 << 20,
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

func (c UnicastConfig) withDefaults() UnicastConfig {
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
	if c.HandlerWorkers == 0 {
		c.HandlerWorkers = d.HandlerWorkers
	}
	if c.HandlerQueueSize == 0 {
		c.HandlerQueueSize = d.HandlerQueueSize
	}
	if c.HandlerQueuePerPeer == 0 {
		c.HandlerQueuePerPeer = d.HandlerQueuePerPeer
	}
	if c.HandlerQueueBytes == 0 {
		c.HandlerQueueBytes = d.HandlerQueueBytes
	}
	if c.CloseTimeout == 0 {
		c.CloseTimeout = d.CloseTimeout
	}
	return c
}

func (c UnicastConfig) validate(maxMessageSize int) error {
	switch {
	case c.ReadTimeout < 0, c.WriteTimeout < 0, c.CloseTimeout < 0:
		return errors.New("unicast timeouts must not be negative")
	case c.MaxConcurrentReads < 0, c.MaxConcurrentReadsPerPeer < 0,
		c.HandlerWorkers < 0, c.HandlerQueueSize < 0, c.HandlerQueuePerPeer < 0, c.HandlerQueueBytes < 0:
		return errors.New("unicast limits must not be negative")
	case c.MaxConcurrentReadsPerPeer > c.MaxConcurrentReads:
		return errors.New("unicast per-peer read limit exceeds the total read limit")
	case c.HandlerQueuePerPeer > c.HandlerWorkers+c.HandlerQueueSize:
		return errors.New("unicast per-peer handler limit exceeds the handler capacity")
	case c.HandlerQueueBytes < maxMessageSize:
		return errors.New("unicast handler byte budget is smaller than the max message size")
	}
	return nil
}

// UnicastStats reports counters of inbound unicast messages that were not
// delivered to the callback because a local limit was reached.
type UnicastStats struct {
	// ReadRejected counts streams reset because the read limits were reached.
	ReadRejected uint64
	// HandlerDropped counts fully read messages dropped because the handler
	// budget was full or the host was closing.
	HandlerDropped uint64
}

// UnicastStats returns the inbound unicast drop counters.
func (h *Host) UnicastStats() UnicastStats {
	s := UnicastStats{ReadRejected: h.unicastReadRejected.Load()}
	if h.unicastHandlers != nil {
		s.HandlerDropped = h.unicastHandlers.dropped.Load()
	}
	return s
}

// handleUnicastStream reads one message from an inbound stream and hands it to
// the handler pool. The read slot is held only while reading.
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
	releaseSlot, ok := h.acquireUnicastSlot(remotePeer)
	if !ok {
		h.unicastReadRejected.Add(1)
		Logger().Warn("Drop unicast stream due to concurrent read limit.", zap.String("peer", src))
		_ = stream.Reset()
		return
	}
	data, ok := h.readUnicastStream(stream)
	releaseSlot()
	if !ok {
		return
	}
	addr := peer.AddrInfo{
		ID:    remotePeer,
		Addrs: []multiaddr.Multiaddr{stream.Conn().RemoteMultiaddr()},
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
	maxMsgSize := h.cfg.MaxMessageSize
	if maxMsgSize <= 0 {
		maxMsgSize = DefaultConfig.MaxMessageSize
	}
	data, err := io.ReadAll(io.LimitReader(stream, int64(maxMsgSize)+1))
	if err != nil {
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

func (h *Host) acquireUnicastSlot(p peer.ID) (func(), bool) {
	h.unicastMutex.Lock()
	defer h.unicastMutex.Unlock()
	if h.activeUnicast >= h.cfg.Unicast.MaxConcurrentReads {
		return nil, false
	}
	if h.activeUnicastByPeer == nil {
		h.activeUnicastByPeer = make(map[peer.ID]int)
	}
	if h.activeUnicastByPeer[p] >= h.cfg.Unicast.MaxConcurrentReadsPerPeer {
		return nil, false
	}
	h.activeUnicast++
	h.activeUnicastByPeer[p]++
	return func() {
		h.unicastMutex.Lock()
		h.activeUnicast--
		if n := h.activeUnicastByPeer[p] - 1; n <= 0 {
			delete(h.activeUnicastByPeer, p)
		} else {
			h.activeUnicastByPeer[p] = n
		}
		h.unicastMutex.Unlock()
	}, true
}

// unicast sends data on a new stream. The whole call is bounded by the earlier
// of the caller's deadline and WriteTimeout, and cancelling ctx resets the
// stream at any point.
func (h *Host) unicast(ctx context.Context, target core.PeerAddrInfo, topic string, data []byte) error {
	deadline := time.Now().Add(h.cfg.Unicast.WriteTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if err := h.host.Connect(ctx, target); err != nil {
		return errors.Wrap(contextCause(ctx, err), "failed to connect the peer")
	}
	stream, err := h.host.NewStream(ctx, target.ID, protocol.ID(topic))
	if err != nil {
		return errors.Wrap(contextCause(ctx, err), "failed to build stream with the peer")
	}
	// Reset the stream as soon as ctx ends, so that a blocked Write or Close
	// returns without waiting for the stream deadline.
	stop := context.AfterFunc(ctx, func() { _ = stream.Reset() })
	// The deadline also covers the read of the lazy protocol handshake in Close.
	if err = stream.SetDeadline(deadline); err != nil {
		stop()
		_ = stream.Reset()
		return errors.Wrap(err, "failed to set stream deadline")
	}
	if _, err = stream.Write(data); err != nil {
		stop()
		_ = stream.Reset()
		return errors.Wrap(contextCause(ctx, err), "failed to write stream")
	}
	if err = stream.Close(); err != nil {
		stop()
		_ = stream.Reset()
		return errors.Wrap(contextCause(ctx, err), "failed to close stream")
	}
	if !stop() {
		// ctx ended while closing and the stream may have been reset.
		return errors.Wrap(ctx.Err(), "unicast interrupted")
	}
	return nil
}

// contextCause attaches the context error when ctx has ended, because libp2p
// and a stream reset by the context report it as a plain stream error.
func contextCause(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return errors.Wrap(ctxErr, err.Error())
	}
	return err
}

// countsTowardsBlock reports whether a send error is attributable to the
// remote peer. Only failures of the protocol negotiation on an authenticated
// connection count: the peer answered that it does not serve the protocol, or
// answered with malformed negotiation data. Local cancellation, timeouts,
// resets, dial failures and resource limits do not count.
func (h *Host) countsTowardsBlock(err error) bool {
	if err == nil || !h.cfg.SecureIO {
		// Without secure IO the remote identity is not authenticated.
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var unrecognized msmux.ErrUnrecognizedResponse[protocol.ID]
	return errors.Is(err, msmux.ErrNotSupported[protocol.ID]{}) ||
		errors.As(err, &unrecognized) ||
		errors.Is(err, msmux.ErrTooLarge)
}

type unicastJob struct {
	peer peer.ID
	size int
	run  func(context.Context)
}

// unicastHandlerPool runs unicast callbacks on a fixed number of workers with a
// bounded queue. Admission is limited by message count, per-peer count and
// payload bytes; messages that do not fit are dropped and counted.
type unicastHandlerPool struct {
	cfg    UnicastConfig
	ctx    context.Context
	cancel context.CancelFunc
	jobs   chan unicastJob
	wg     sync.WaitGroup

	mu      sync.Mutex
	closed  bool
	pending int // queued or running
	bytes   int
	byPeer  map[peer.ID]int

	dropped atomic.Uint64
}

func newUnicastHandlerPool(cfg UnicastConfig) *unicastHandlerPool {
	ctx, cancel := context.WithCancel(context.Background())
	p := &unicastHandlerPool{
		cfg:    cfg,
		ctx:    ctx,
		cancel: cancel,
		// Admission keeps pending <= workers+queue, so a send never blocks.
		jobs:   make(chan unicastJob, cfg.HandlerWorkers+cfg.HandlerQueueSize),
		byPeer: make(map[peer.ID]int),
	}
	p.wg.Add(cfg.HandlerWorkers)
	for i := 0; i < cfg.HandlerWorkers; i++ {
		go p.worker()
	}
	return p
}

func (p *unicastHandlerPool) submit(from peer.ID, size int, run func(context.Context)) bool {
	job := unicastJob{peer: from, size: size, run: run}
	p.mu.Lock()
	if p.closed ||
		p.pending >= p.cfg.HandlerWorkers+p.cfg.HandlerQueueSize ||
		p.byPeer[from] >= p.cfg.HandlerQueuePerPeer ||
		p.bytes+size > p.cfg.HandlerQueueBytes {
		p.mu.Unlock()
		p.dropped.Add(1)
		return false
	}
	p.pending++
	p.bytes += size
	p.byPeer[from]++
	p.mu.Unlock()
	select {
	case p.jobs <- job:
		return true
	default:
		p.release(job)
		p.dropped.Add(1)
		return false
	}
}

func (p *unicastHandlerPool) release(job unicastJob) {
	p.mu.Lock()
	p.pending--
	p.bytes -= job.size
	if n := p.byPeer[job.peer] - 1; n <= 0 {
		delete(p.byPeer, job.peer)
	} else {
		p.byPeer[job.peer] = n
	}
	p.mu.Unlock()
}

func (p *unicastHandlerPool) worker() {
	defer p.wg.Done()
	for {
		select {
		case <-p.ctx.Done():
			return
		case job := <-p.jobs:
			p.runJob(job)
		}
	}
}

func (p *unicastHandlerPool) runJob(job unicastJob) {
	defer p.release(job)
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

// close stops admission, cancels the callback context and waits up to
// CloseTimeout for running callbacks. Queued messages are dropped.
func (p *unicastHandlerPool) close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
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
	// Workers have stopped taking jobs; account for what is left in the queue.
	for {
		select {
		case job := <-p.jobs:
			p.release(job)
			p.dropped.Add(1)
		default:
			return
		}
	}
}
