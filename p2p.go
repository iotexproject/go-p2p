package p2p

import (
	"context"
	"crypto/sha1"
	"encoding/binary"
	stderrors "errors"
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"sync"
	"time"

	lru "github.com/hashicorp/golang-lru"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multiaddr"
	"github.com/multiformats/go-multihash"
	"github.com/pkg/errors"
	"go.uber.org/zap"
	"golang.org/x/time/rate"

	"github.com/libp2p/go-libp2p"
	dht "github.com/libp2p/go-libp2p-kad-dht"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/pnet"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/core/transport"
	"github.com/libp2p/go-libp2p/p2p/discovery/routing"
	rcmgr "github.com/libp2p/go-libp2p/p2p/host/resource-manager"
	yamux "github.com/libp2p/go-libp2p/p2p/muxer/yamux"
	connmgr "github.com/libp2p/go-libp2p/p2p/net/connmgr"
	noise "github.com/libp2p/go-libp2p/p2p/security/noise"
	libp2ptls "github.com/libp2p/go-libp2p/p2p/security/tls"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
)

type (
	// HandleBroadcast defines the callback function triggered when a broadcast message reaches a host
	HandleBroadcast func(ctx context.Context, peerID peer.ID, data []byte) error

	// HandleUnicast defines the callback function triggered when a unicast message reaches a host.
	// Callbacks run on a bounded worker pool (see UnicastConfig). The context is cancelled when
	// the host closes, not when the callback returns, so it may be kept with queued work.
	HandleUnicast func(context.Context, peer.AddrInfo, []byte) error

	// Config enumerates the configs required by a host
	Config struct {
		ProtocolID               protocol.ID     `yaml:"protocolID "`
		HostName                 string          `yaml:"hostName"`
		Port                     int             `yaml:"port"`
		ExternalHostName         string          `yaml:"externalHostName"`
		ExternalPort             int             `yaml:"externalPort"`
		SecureIO                 bool            `yaml:"secureIO"`
		Gossip                   bool            `yaml:"gossip"`
		ConnectTimeout           time.Duration   `yaml:"connectTimeout"`
		BlackListTimeout         time.Duration   `yaml:"blackListTimeout"`
		MasterKey                string          `yaml:"masterKey"`
		Relay                    string          `yaml:"relay"` // could be `active`, `nat`, `disable`
		ConnLowWater             int             `yaml:"connLowWater"`
		ConnHighWater            int             `yaml:"connHighWater"`
		RateLimiterLRUSize       int             `yaml:"rateLimiterLRUSize"`
		BlockListLRUSize         int             `yaml:"blockListLRUSize"`
		BlockListErrorThreshold  int             `yaml:"blockListErrorThreshold"`
		BlockListCleanupInterval time.Duration   `yaml:"blockListCleanupInterval"`
		ConnGracePeriod          time.Duration   `yaml:"connGracePeriod"`
		EnableRateLimit          bool            `yaml:"enableRateLimit"`
		RateLimit                RateLimitConfig `yaml:"rateLimit"`
		PrivateNetworkPSK        string          `yaml:"privateNetworkPSK"`
		GroupID                  string          `yaml:"groupID"`
		MaxPeer                  int             `yaml:"maxPeer"`
		MaxMessageSize           int             `yaml:"maxMessageSize"`
		BlacklistTolerance       int             `yaml:"blacklistTolerance"`
		MaxConn                  int             `yaml:"maxConn"`
		MaxStreamPerPeer         int             `yaml:"maxStreamPerPeer"`
		// PeerBlockListSize is the number of peers the connection-level block
		// list tracks, including peers below the block threshold.
		PeerBlockListSize int           `yaml:"peerBlockListSize"`
		Unicast           UnicastConfig `yaml:"unicast"`
		// DisableNoise stops offering the /noise security protocol (classical
		// X25519 only), so peers cannot downgrade to it. Requires SecureIO.
		// Leaving only /tls/1.0.0 preserves Go 1.24+'s default X25519MLKEM768
		// hybrid key exchange between upgraded peers without allowing fallback
		// to /noise.
		DisableNoise bool `yaml:"disableNoise"`
		// RequirePQKeyExchange restricts the /tls/1.0.0 key exchange to the
		// X25519MLKEM768 hybrid group, inbound and outbound. Every other group
		// is refused, so a peer that only offers classical groups (X25519,
		// P-256, ...) cannot downgrade it; such peers fail at the TLS hello,
		// before certificates are exchanged. Go's TLS already prefers
		// X25519MLKEM768; this only removes the fallback. Requires SecureIO and
		// DisableNoise, and a crypto/tls with X25519MLKEM768 enabled (not
		// GODEBUG=tlsmlkem=0); otherwise NewHost fails.
		RequirePQKeyExchange bool `yaml:"requirePQKeyExchange"`
		// GossipSub overrides GossipSub router parameters. Unset fields keep
		// the go-libp2p-pubsub defaults. Requires Gossip.
		GossipSub GossipSubParams `yaml:"gossipSub"`
	}

	// RateLimitConfig all numbers are per second value.
	RateLimitConfig struct {
		GlobalUnicastAvg   int `yaml:"globalUnicastAvg"`
		GlobalUnicastBurst int `yaml:"globalUnicastBurst"`
		PeerAvg            int `yaml:"peerAvg"`
		PeerBurst          int `yaml:"peerBurst"`
	}
)

var (
	// DefaultConfig is a set of default configs
	DefaultConfig = Config{
		HostName:                 "127.0.0.1",
		Port:                     30001,
		ExternalHostName:         "",
		ExternalPort:             30001,
		SecureIO:                 false,
		Gossip:                   false,
		ConnectTimeout:           time.Minute,
		BlackListTimeout:         10 * time.Minute,
		MasterKey:                "",
		Relay:                    "disable",
		ConnLowWater:             200,
		ConnHighWater:            500,
		RateLimiterLRUSize:       1000,
		BlockListLRUSize:         1000,
		BlockListErrorThreshold:  3,
		BlockListCleanupInterval: 600 * time.Second,
		ConnGracePeriod:          0,
		EnableRateLimit:          false,
		RateLimit:                DefaultRatelimitConfig,
		PrivateNetworkPSK:        "",
		ProtocolID:               "/iotex",
		GroupID:                  "iotex",
		MaxPeer:                  30,
		MaxMessageSize:           12582912, // 12MB
		BlacklistTolerance:       3,
		PeerBlockListSize:        defaultMaxBlacklistEntries,
		// Zero fields of Unicast take their defaults in NewHost; byte budgets
		// are derived from MaxMessageSize there.
		Unicast: UnicastConfig{},
	}

	// DefaultRatelimitConfig is the default rate limit config
	DefaultRatelimitConfig = RateLimitConfig{
		GlobalUnicastAvg:   300,
		GlobalUnicastBurst: 500,
		PeerAvg:            300,
		PeerBurst:          500,
	}
)

// Option defines the option function to modify the config for a host
type Option func(cfg *Config) error

// HostName is the option to override the host name or IP address
func HostName(hostName string) Option {
	return func(cfg *Config) error {
		cfg.HostName = hostName
		return nil
	}
}

// Port is the option to override the port number
func Port(port int) Option {
	return func(cfg *Config) error {
		cfg.Port = port
		return nil
	}
}

// ExternalHostName is the option to set the host name or IP address seen from external
func ExternalHostName(externalHostName string) Option {
	return func(cfg *Config) error {
		cfg.ExternalHostName = externalHostName
		return nil
	}
}

// ExternalPort is the option to set the port number seen from external
func ExternalPort(externalPort int) Option {
	return func(cfg *Config) error {
		cfg.ExternalPort = externalPort
		return nil
	}
}

// SecureIO is to indicate using secured I/O
func SecureIO() Option {
	return func(cfg *Config) error {
		cfg.SecureIO = true
		return nil
	}
}

// Gossip is to indicate using gossip protocol
func Gossip() Option {
	return func(cfg *Config) error {
		cfg.Gossip = true
		return nil
	}
}

// ConnectTimeout is the option to override the connect timeout
func ConnectTimeout(timout time.Duration) Option {
	return func(cfg *Config) error {
		cfg.ConnectTimeout = timout
		return nil
	}
}

// MasterKey is to determine network identifier
func MasterKey(masterKey string) Option {
	return func(cfg *Config) error {
		cfg.MasterKey = masterKey
		return nil
	}
}

// WithRateLimit is to indicate limiting msg rate from peers
func WithRateLimit(rcfg RateLimitConfig) Option {
	return func(cfg *Config) error {
		cfg.EnableRateLimit = true
		cfg.RateLimit = rcfg
		return nil
	}
}

// WithRelay config relay option.
func WithRelay(relayType string) Option {
	return func(cfg *Config) error {
		cfg.Relay = relayType
		return nil
	}
}

// WithConnectionManagerConfig set configuration for connection manager.
func WithConnectionManagerConfig(lo, hi int, grace time.Duration) Option {
	return func(cfg *Config) error {
		cfg.ConnLowWater = lo
		cfg.ConnHighWater = hi
		cfg.ConnGracePeriod = grace
		return nil
	}
}

// PrivateNetworkPSK is to determine network identifier
func PrivateNetworkPSK(privateNetworkPSK string) Option {
	return func(cfg *Config) error {
		cfg.PrivateNetworkPSK = privateNetworkPSK
		return nil
	}
}

// DHTProtocolID returns the prefix of dht protocol.
// MainNet uses "/iotex", while other networks use "/iotex*"(e.g. "/iotex2", "iotex3")
func DHTProtocolID(chainID uint32) Option {
	return func(cfg *Config) error {
		if chainID != 1 {
			cfg.ProtocolID = protocol.ID("/iotex" + strconv.Itoa(int(chainID)))
		}
		return nil
	}
}

// DHTGroupID helps node finds peers of the same GroupID in dht discovering.
// MainNet uses "iotex", while other networks use "iotex*"(e.g. "iotex2", "iotex3")
func DHTGroupID(chainID uint32) Option {
	return func(cfg *Config) error {
		if chainID != 1 {
			cfg.GroupID = "iotex" + strconv.Itoa(int(chainID))
		}
		return nil
	}
}

// WithMaxPeer config MaxPeer option.
func WithMaxPeer(num uint32) Option {
	return func(cfg *Config) error {
		cfg.MaxPeer = int(num)
		return nil
	}
}

// WithMaxMessageSize config MaxMessageSize option.
func WithMaxMessageSize(size int) Option {
	return func(cfg *Config) error {
		cfg.MaxMessageSize = size
		return nil
	}
}

// WithMaxConnAndStream config MaxConn and MaxStreamPerPeer option.
func WithMaxConnAndStream(conn, stream uint32) Option {
	return func(cfg *Config) error {
		if conn == 0 || stream == 0 {
			panic("conn and stream should be greater than 0")
		}
		cfg.MaxConn = int(conn)
		cfg.MaxStreamPerPeer = int(stream)
		return nil
	}
}

// WithPeerBlockListSize sets the number of peers tracked by the connection-level block list.
func WithPeerBlockListSize(size int) Option {
	return func(cfg *Config) error {
		cfg.PeerBlockListSize = size
		return nil
	}
}

// DisableNoise stops offering the /noise security protocol. See Config.DisableNoise.
func DisableNoise() Option {
	return func(cfg *Config) error {
		cfg.DisableNoise = true
		return nil
	}
}

// RequirePQKeyExchange only accepts TLS connections keyed with X25519MLKEM768.
// See Config.RequirePQKeyExchange. It must be combined with SecureIO and
// DisableNoise.
func RequirePQKeyExchange() Option {
	return func(cfg *Config) error {
		cfg.RequirePQKeyExchange = true
		return nil
	}
}

// Host is the main struct that represents a host that communicating with the rest of the P2P networks
type Host struct {
	host   core.Host
	cfg    Config
	topics map[string]bool
	kad    *dht.IpfsDHT
	kadKey cid.Cid
	pubsub *pubsub.PubSub
	// pubsubCancel stops the pubsub router (event loop and heartbeat).
	pubsubCancel    context.CancelFunc
	pubs            map[string]*pubsub.Topic
	blacklist       *LRUBlacklist
	subs            map[string]*pubsub.Subscription
	close           chan interface{}
	closeOnce       sync.Once
	closeErr        error
	ctx             context.Context
	peersLimiters   *lru.Cache
	unicastLimiter  *lru.Cache
	unicastMutex    sync.Mutex
	unicastReads    unicastReadSlots
	unicastHandlers *unicastHandlerPool
	peerManager     *peerManager
}

func p2pMessageInspector(h *Host) func(peerID peer.ID, msg *pubsub.RPC) error {
	return func(peerID peer.ID, msg *pubsub.RPC) error {
		if !h.allowSource(peerID) {
			return errors.New("drop message")
		}
		return nil
	}
}

// NewHost constructs a host struct
func NewHost(ctx context.Context, options ...Option) (*Host, error) {
	cfg := DefaultConfig
	for _, option := range options {
		if err := option(&cfg); err != nil {
			return nil, err
		}
	}
	cfg.Unicast = cfg.Unicast.withDefaults(cfg.MaxMessageSize)
	if err := cfg.Unicast.validate(cfg.MaxMessageSize); err != nil {
		return nil, err
	}
	if cfg.PeerBlockListSize == 0 {
		cfg.PeerBlockListSize = defaultMaxBlacklistEntries
	}
	if cfg.PeerBlockListSize < 0 {
		return nil, errors.New("peer block list size must not be negative")
	}
	securityOpts, securityIDs, err := securityOptions(&cfg)
	if err != nil {
		return nil, err
	}
	if cfg.RequirePQKeyExchange {
		if err := checkPQKeyExchangeAvailable(ctx); err != nil {
			return nil, err
		}
	}
	// Checked before any listener is opened.
	gossipSubOpts, err := gossipSubOptions(&cfg)
	if err != nil {
		return nil, err
	}
	ip, err := EnsureIPv4(cfg.HostName)
	if err != nil {
		return nil, err
	}
	var (
		extMultiAddr multiaddr.Multiaddr
		masterKey    = cfg.MasterKey
	)
	// Set external address and replace private key it external host name is given
	if cfg.ExternalHostName != "" {
		// If ID is not given use network address instead
		if masterKey == "" {
			masterKey = fmt.Sprintf("%s:%d", cfg.ExternalHostName, cfg.ExternalPort)
		}
		extIP, err := EnsureIPv4(cfg.ExternalHostName)
		if err != nil {
			return nil, err
		}
		extMultiAddr, err = multiaddr.NewMultiaddr(fmt.Sprintf("/ip4/%s/tcp/%d", extIP, cfg.ExternalPort))
		if err != nil {
			return nil, err
		}
	} else {
		// If ID is not given use network address instead
		if masterKey == "" {
			masterKey = fmt.Sprintf("%s:%d", ip, cfg.Port)
		}
	}
	prikey, _, err := generateKeyPair(masterKey)
	if err != nil {
		return nil, err
	}
	connMgr, err := connmgr.NewConnManager(cfg.ConnLowWater, cfg.ConnHighWater, connmgr.WithGracePeriod(cfg.ConnGracePeriod))
	if err != nil {
		return nil, err
	}
	pm := newPeerManager(nil, nil, cfg.GroupID,
		withMaxPeers(cfg.MaxPeer), withBlacklistTolerance(cfg.BlacklistTolerance), withBlacklistTimeout(cfg.BlackListTimeout),
		withMaxBlacklistEntries(cfg.PeerBlockListSize))
	opts := []libp2p.Option{
		libp2p.ConnectionGater(&peerConnectionGater{pm: pm}),
		libp2p.ListenAddrStrings(fmt.Sprintf("/ip4/%s/tcp/%d", ip, cfg.Port)),
		libp2p.AddrsFactory(func(addrs []multiaddr.Multiaddr) []multiaddr.Multiaddr {
			if extMultiAddr != nil {
				return append(addrs, extMultiAddr)
			}
			return addrs
		}),
		libp2p.Identity(prikey),
		libp2p.Transport(func(upgrader transport.Upgrader) *tcp.TcpTransport {
			tp, err := tcp.NewTCPTransport(upgrader, &network.NullResourceManager{}, nil, tcp.WithConnectionTimeout(cfg.ConnectTimeout))
			if err != nil {
				Logger().Panic("failed to new tcp transport", zap.Error(err))
			}
			return tp
		}),
		libp2p.Muxer("/yamux/2.0.0", yamux.DefaultTransport),
		libp2p.ConnectionManager(connMgr),
		libp2p.DefaultPrometheusRegisterer,
	}

	if cfg.MaxConn > 0 {
		// Set limits for libp2p services
		scalingLimits := rcmgr.DefaultLimits
		libp2p.SetDefaultServiceLimits(&scalingLimits)
		scaledDefaultLimits := scalingLimits.AutoScale()
		rcmgrCfg := rcmgr.PartialLimitConfig{
			System: rcmgr.ResourceLimits{
				Conns:         rcmgr.LimitVal(2 * cfg.MaxConn),
				ConnsInbound:  rcmgr.LimitVal(cfg.MaxConn),
				ConnsOutbound: rcmgr.LimitVal(cfg.MaxConn),
			},
			PeerDefault: rcmgr.ResourceLimits{
				Streams:         rcmgr.LimitVal(2 * cfg.MaxStreamPerPeer),
				StreamsInbound:  rcmgr.LimitVal(cfg.MaxStreamPerPeer),
				StreamsOutbound: rcmgr.LimitVal(cfg.MaxStreamPerPeer),
			},
		}
		rm, err := rcmgr.NewResourceManager(
			rcmgr.NewFixedLimiter(rcmgrCfg.Build(scaledDefaultLimits)),
			rcmgr.WithMetricsDisabled(),
		)
		if err != nil {
			return nil, err
		}
		opts = append(opts, libp2p.ResourceManager(rm))
	}

	opts = append(opts, securityOpts...)

	// relay option
	if cfg.Relay == "active" {
		opts = append(opts, libp2p.EnableRelay())
	} else if cfg.Relay == "nat" {
		opts = append(opts, libp2p.EnableRelay(), libp2p.NATPortMap())
	} else {
		opts = append(opts, libp2p.DisableRelay())
	}

	// private p2p network
	if cfg.PrivateNetworkPSK != "" {
		f, err := os.Open(cfg.PrivateNetworkPSK)
		if err != nil {
			return nil, err
		}
		p, err := pnet.DecodeV1PSK(f)
		if err != nil {
			return nil, err
		}
		opts = append(opts, libp2p.PrivateNetwork(p))
	}

	host, err := libp2p.New(opts...)
	if err != nil {
		return nil, err
	}
	// From here on the libp2p host listens. Undo what has been started if a
	// later step fails.
	var (
		kad          *dht.IpfsDHT
		pubsubCancel context.CancelFunc
		started      bool
	)
	defer func() {
		if started {
			return
		}
		if pubsubCancel != nil {
			pubsubCancel()
		}
		if kad != nil {
			if err := kad.Close(); err != nil {
				Logger().Warn("failed to close DHT after a failed start", zap.Error(err))
			}
		}
		if err := host.Close(); err != nil {
			Logger().Warn("failed to close libp2p host after a failed start", zap.Error(err))
		}
	}()
	kad, err = dht.New(host, dht.ProtocolPrefix(cfg.ProtocolID), dht.Mode(dht.ModeServer))
	if err != nil {
		return nil, err
	}
	if err := kad.Bootstrap(ctx); err != nil {
		return nil, err
	}
	newPubSub := pubsub.NewFloodSub
	if cfg.Gossip {
		newPubSub = pubsub.NewGossipSub
	}
	v1b := cid.V1Builder{Codec: cid.Raw, MhType: multihash.SHA2_256}
	cid, err := v1b.Sum([]byte(masterKey))
	if err != nil {
		return nil, err
	}
	unicastLimiters, err := lru.New(cfg.RateLimiterLRUSize)
	if err != nil {
		return nil, err
	}
	limiters, err := lru.New(cfg.RateLimiterLRUSize)
	if err != nil {
		return nil, err
	}
	blacklist, err := NewLRUBlacklist(cfg.BlockListLRUSize)
	if err != nil {
		return nil, err
	}
	blacklist.extra = pm.Blocked
	pm.host = host
	pm.routing = routing.NewRoutingDiscovery(kad)
	myHost := Host{
		host:           host,
		cfg:            cfg,
		topics:         make(map[string]bool),
		kad:            kad,
		kadKey:         cid,
		pubs:           make(map[string]*pubsub.Topic),
		blacklist:      blacklist,
		subs:           make(map[string]*pubsub.Subscription),
		close:          make(chan interface{}),
		ctx:            ctx,
		peersLimiters:  limiters,
		unicastLimiter: unicastLimiters,
		peerManager:    pm,
	}
	// The router gets its own context so that Close stops it even when the
	// caller's context lives on.
	var pubsubCtx context.Context
	pubsubCtx, pubsubCancel = context.WithCancel(ctx)
	myHost.pubsubCancel = pubsubCancel
	myHost.pubsub, err = newPubSub(pubsubCtx, host, append([]pubsub.Option{
		pubsub.WithBlacklist(blacklist),
		pubsub.WithMaxMessageSize(cfg.MaxMessageSize),
		pubsub.WithAppSpecificRpcInspector(p2pMessageInspector(&myHost)),
	}, gossipSubOpts...)...)
	if err != nil {
		return nil, err
	}
	myHost.unicastHandlers = newUnicastHandlerPool(cfg.Unicast)
	addrs := make([]string, 0)
	for _, ma := range myHost.Addresses() {
		addrs = append(addrs, ma.String())
	}
	Logger().Info("P2p host started.",
		zap.Strings("address", addrs),
		zap.Bool("secureIO", myHost.cfg.SecureIO),
		zap.Bool("gossip", myHost.cfg.Gossip),
		zap.Any("security", securityIDs),
		zap.Bool("requirePQKeyExchange", myHost.cfg.RequirePQKeyExchange))
	started = true
	return &myHost, nil
}

// JoinOverlay triggers the host to join the DHT overlay
func (h *Host) JoinOverlay() {
	h.peerManager.JoinOverlay()
}

// AdvertiseAsync publish the groupID of host to the dht network
func (h *Host) AdvertiseAsync() error {
	return h.peerManager.Advertise()
}

// FindPeersAsync connect host to the peers with the same groupID
func (h *Host) FindPeersAsync() error {
	return h.peerManager.ConnectPeers()
}

// AddUnicastPubSub adds a unicast topic that the host will pay attention to
func (h *Host) AddUnicastPubSub(topic string, callback HandleUnicast) error {
	if h.topics[topic] {
		return nil
	}
	h.host.SetStreamHandler(protocol.ID(topic), func(stream core.Stream) {
		h.handleUnicastStream(stream, callback)
	})
	h.topics[topic] = true
	return nil
}

// AddBroadcastPubSub adds a broadcast topic that the host will pay attention to. This need to be called before using
// Connect/JoinOverlay. Otherwise, pubsub may not be aware of the existing overlay topology
func (h *Host) AddBroadcastPubSub(ctx context.Context, topic string, validator interface{}, callback HandleBroadcast) error {
	if _, ok := h.pubs[topic]; ok {
		return nil
	}
	top, err := h.pubsub.Join(topic)
	if err != nil {
		return err
	}
	if validator != nil {
		if err := h.pubsub.RegisterTopicValidator(topic, validator); err != nil {
			return err
		}
	}
	sub, err := top.Subscribe()
	if err != nil {
		return err
	}
	h.pubs[topic] = top
	h.subs[topic] = sub
	go func() {
		for {
			select {
			case <-h.close:
				return
			case <-ctx.Done():
				return
			default:
				msg, err := sub.Next(ctx)
				if err != nil {
					Logger().Error("Error when subscribing a broadcast message.", zap.Error(err))
					continue
				}
				src := msg.GetFrom()
				if !h.allowSource(src) {
					h.blacklist.Add(src)
					Logger().Warn("Blacklist a peer", zap.Any("id", src))
					continue
				}
				h.blacklist.Remove(src)
				if err := callback(ctx, msg.GetFrom(), msg.Data); err != nil {
					Logger().Error("Error when processing a broadcast message.", zap.Error(err))
				}
			}
		}
	}()
	go func() {
		for {
			select {
			case <-h.close:
				return
			case <-ctx.Done():
				return
			default:
				time.Sleep(h.cfg.BlockListCleanupInterval)
				h.blacklist.RemoveOldest()
			}
		}
	}()
	return nil
}

// ConnectWithMultiaddr connects a peer given the multi address
func (h *Host) ConnectWithMultiaddr(ctx context.Context, ma multiaddr.Multiaddr) error {
	target, err := peer.AddrInfoFromP2pAddr(ma)
	if err != nil {
		return err
	}
	if err := h.host.Connect(ctx, *target); err != nil {
		return err
	}
	Logger().Debug(
		"P2P peer connected.",
		zap.String("multiAddress", ma.String()),
	)
	return nil
}

// Connect connects a peer.
func (h *Host) Connect(ctx context.Context, target core.PeerAddrInfo) error {
	if err := h.host.Connect(ctx, target); err != nil {
		return err
	}
	Logger().Debug(
		"P2P peer connected.",
		zap.String("peer", fmt.Sprintf("%+v", target)),
	)
	return nil
}

// Broadcast sends a message to the hosts who subscribe the topic
func (h *Host) Broadcast(ctx context.Context, topic string, data []byte) error {
	pub, ok := h.pubs[topic]
	if !ok {
		return nil
	}
	return pub.Publish(ctx, data)
}

// Unicast sends a message to a peer on the given address. Only errors that
// are attributable to the peer count towards blocking it; see
// countsTowardsBlock. A successful send clears the peer's failure count.
func (h *Host) Unicast(ctx context.Context, target core.PeerAddrInfo, topic string, data []byte) error {
	if err := h.unicast(ctx, target, topic, data); err != nil {
		counted := h.countsTowardsBlock(err)
		Logger().Error("Error when sending a unicast message.", zap.Error(err), zap.Bool("countedTowardsBlock", counted))
		if counted {
			h.peerManager.TryBlockPeer(target.ID)
		}
		return err
	}
	h.peerManager.ClearFailures(target.ID)
	return nil
}

// ClearBlocklist clears the blocklist
func (h *Host) ClearBlocklist() {
	h.peerManager.ClearBlockList()
	if h.blacklist != nil {
		h.blacklist.Purge()
	}
}

// BlockPeer add the peer into the blocklist
func (h *Host) BlockPeer(id peer.ID) {
	h.peerManager.BlockPeer(id)
}

// AddBootstrap adds bootnode into peermanager
func (h *Host) AddBootstrap(bootNodeAddrs []multiaddr.Multiaddr) error {
	for _, node := range bootNodeAddrs {
		addr, err := peer.AddrInfoFromP2pAddr(node)
		if err != nil {
			return err
		}
		h.peerManager.AddBootstrap(addr.ID)
	}
	return nil
}

// HostIdentity returns the host identity string
func (h *Host) HostIdentity() string { return h.host.ID().String() }

// OverlayIdentity returns the overlay identity string
func (h *Host) OverlayIdentity() string { return h.kadKey.String() }

// Addresses returns the multi address
func (h *Host) Addresses() []multiaddr.Multiaddr {
	hostID, _ := multiaddr.NewMultiaddr(fmt.Sprintf("/ipfs/%s", h.HostIdentity()))
	addrs := make([]multiaddr.Multiaddr, 0)
	for _, addr := range h.host.Addrs() {
		addrs = append(addrs, addr.Encapsulate(hostID))
	}
	return addrs
}

// Info returns host's perr info.
func (h *Host) Info() core.PeerAddrInfo {
	return core.PeerAddrInfo{ID: h.host.ID(), Addrs: h.host.Addrs()}
}

// Neighbors returns the closest peer addresses
func (h *Host) Neighbors(ctx context.Context) []core.PeerAddrInfo {
	var (
		dedup     = make(map[string]bool)
		neighbors = make([]core.PeerAddrInfo, 0)
	)
	for _, p := range h.host.Peerstore().Peers() {
		idStr := p.String()
		if dedup[idStr] || idStr == h.host.ID().String() || idStr == "" {
			continue
		}
		dedup[idStr] = true
		peer := h.kad.FindLocal(ctx, p)
		if peer.ID != "" && len(peer.Addrs) > 0 && !h.peerManager.Blocked(peer.ID) {
			neighbors = append(neighbors, peer)
		}
	}
	return neighbors
}

// ConnectedPeers returns the connected peers' addrinfo
func (h *Host) ConnectedPeers() []core.PeerAddrInfo {
	return h.peerManager.ConnectedPeers()
}

// ConnectedPeersOrBootstrap returns the same peers as ConnectedPeers when at
// least one non-bootstrap, non-blocked peer is connected; otherwise it returns
// the connected, non-blocked bootstrap peers. Use it where bootnodes are acceptable fallback targets (e.g.
// block sync of a freshly started node); keep using ConnectedPeers where the
// result is a peer count or must never include bootnodes.
func (h *Host) ConnectedPeersOrBootstrap() []core.PeerAddrInfo {
	return h.peerManager.ConnectedPeersOrBootstrap()
}

// securityOptions returns the libp2p security options for cfg, together with
// the offered security protocol IDs in preference order.
func securityOptions(cfg *Config) ([]libp2p.Option, []protocol.ID, error) {
	if cfg.RequirePQKeyExchange {
		// Every security protocol on offer must pin the key exchange, so
		// /noise (classical X25519) and insecure mode are refused here rather
		// than silently left open.
		if !cfg.SecureIO || !cfg.DisableNoise {
			return nil, nil, errors.New("RequirePQKeyExchange requires SecureIO and DisableNoise to be enabled")
		}
		return []libp2p.Option{libp2p.Security(libp2ptls.ID, newPQTLSTransport)},
			[]protocol.ID{libp2ptls.ID}, nil
	}
	if !cfg.SecureIO {
		if cfg.DisableNoise {
			return nil, nil, errors.New("DisableNoise requires SecureIO to be enabled")
		}
		// Unchanged from previous releases: DefaultSecurity followed by
		// NoSecurity. Note that go-libp2p rejects this combination ("cannot use
		// security transports with an insecure libp2p configuration"); fixing
		// insecure mode is out of scope here.
		return []libp2p.Option{libp2p.DefaultSecurity, libp2p.NoSecurity}, nil, nil
	}
	if cfg.DisableNoise {
		return []libp2p.Option{libp2p.Security(libp2ptls.ID, libp2ptls.New)},
			[]protocol.ID{libp2ptls.ID}, nil
	}
	return []libp2p.Option{libp2p.DefaultSecurity},
		[]protocol.ID{libp2ptls.ID, noise.ID}, nil
}

// Close closes the host. The shutdown runs once: every step is attempted
// even if an earlier one fails, and every call returns the joined errors.
func (h *Host) Close() error {
	h.closeOnce.Do(func() {
		if h.unicastHandlers != nil {
			h.unicastHandlers.close()
		}
		for _, sub := range h.subs {
			sub.Cancel()
		}
		if h.pubsubCancel != nil {
			h.pubsubCancel()
		}
		var errs []error
		if err := h.kad.Close(); err != nil {
			errs = append(errs, errors.Wrap(err, "failed to close DHT"))
		}
		if err := h.host.Close(); err != nil {
			errs = append(errs, errors.Wrap(err, "failed to close libp2p host"))
		}
		close(h.close)
		h.closeErr = stderrors.Join(errs...)
	})
	return h.closeErr
}

func (h *Host) allowUnicast(src string) bool {
	if !h.cfg.EnableRateLimit {
		return true
	}
	h.unicastMutex.Lock()
	defer h.unicastMutex.Unlock()
	var limiter *rate.Limiter
	if val, ok := h.unicastLimiter.Get(src); ok {
		limiter, _ = val.(*rate.Limiter)
	} else {
		limiter = rate.NewLimiter(rate.Limit(h.cfg.RateLimit.GlobalUnicastAvg), h.cfg.RateLimit.GlobalUnicastBurst)
		h.unicastLimiter.Add(src, limiter)
	}
	return limiter.Allow()
}

func (h *Host) allowSource(src core.PeerID) bool {
	if !h.cfg.EnableRateLimit {
		return true
	}
	var limiter *rate.Limiter
	if val, ok := h.peersLimiters.Get(src); ok {
		limiter, _ = val.(*rate.Limiter)
	} else {
		limiter = rate.NewLimiter(rate.Limit(h.cfg.RateLimit.PeerAvg), h.cfg.RateLimit.PeerBurst)
		h.peersLimiters.Add(src, limiter)
	}
	return limiter.Allow()
}

// generateKeyPair generates the public key and private key by network address
func generateKeyPair(masterKey string) (crypto.PrivKey, crypto.PubKey, error) {
	hash := sha1.Sum([]byte(masterKey))
	seedBytes := hash[12:]
	seedBytes[0] = 0
	seed := int64(binary.BigEndian.Uint64(seedBytes))
	r := rand.New(rand.NewSource(seed))
	return crypto.GenerateKeyPairWithReader(crypto.Ed25519, 2048, r)
}
