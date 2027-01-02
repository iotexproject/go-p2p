package p2p

import (
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/pkg/errors"
)

// MinGossipSubHeartbeatInterval is the shortest HeartbeatInterval accepted.
// The heartbeat runs on the pubsub event loop that also handles every RPC and
// walks every topic and peer; each run also resets the per-peer IHAVE and
// IDONTWANT quotas. Below 100ms (10x the default rate) it would compete with
// message handling and multiply what each peer may send. Callers should
// apply their own, tighter policy on top.
const MinGossipSubHeartbeatInterval = 100 * time.Millisecond

// GossipSubParams overrides a subset of the GossipSub router parameters. A nil
// field keeps the value from pubsub.DefaultGossipSubParams(), which is what
// every host used before this type existed. Only the mesh degree and the
// heartbeat are exposed; the other router parameters stay at their defaults.
type GossipSubParams struct {
	// D is the target number of mesh peers per topic. Each published or
	// forwarded message is pushed in full to about D peers.
	D *int `yaml:"d"`
	// Dlo is the mesh size below which the heartbeat grafts more peers.
	Dlo *int `yaml:"dlo"`
	// Dhi is the mesh size above which the heartbeat prunes peers back to D.
	Dhi *int `yaml:"dhi"`
	// Dout is the number of outbound connections the heartbeat keeps in a
	// full mesh.
	Dout *int `yaml:"dout"`
	// Dlazy is the minimum number of non-mesh peers that receive IHAVE gossip
	// at each heartbeat.
	Dlazy *int `yaml:"dlazy"`
	// HeartbeatInterval is the period of mesh maintenance and gossip emission.
	HeartbeatInterval *time.Duration `yaml:"heartbeatInterval"`
}

// WithGossipSubParams overrides the GossipSub parameters that are set (non-nil)
// in params and keeps the others. Repeated options merge, the last one wins per
// field. The combination is validated by NewHost, which returns an error for an
// invalid one. It requires Gossip.
func WithGossipSubParams(params GossipSubParams) Option {
	return func(cfg *Config) error {
		cfg.GossipSub = cfg.GossipSub.merge(params)
		return nil
	}
}

// IsSet reports whether any parameter is overridden.
func (p GossipSubParams) IsSet() bool {
	return p.D != nil || p.Dlo != nil || p.Dhi != nil || p.Dout != nil || p.Dlazy != nil || p.HeartbeatInterval != nil
}

// Validate checks the parameters that result from applying p to the defaults.
// It enforces the constraints that go-libp2p-pubsub checks when the router is
// created, so that NewHost returns them as an error, plus the ones it does not
// check: a heartbeat of at least MinGossipSubHeartbeatInterval (a zero or
// negative one panics the heartbeat goroutine) and non-negative degrees.
func (p GossipSubParams) Validate() error {
	_, err := p.routerParams()
	return err
}

// merge returns p with every non-nil field of o copied over it.
func (p GossipSubParams) merge(o GossipSubParams) GossipSubParams {
	copyInt := func(dst **int, src *int) {
		if src != nil {
			v := *src
			*dst = &v
		}
	}
	copyInt(&p.D, o.D)
	copyInt(&p.Dlo, o.Dlo)
	copyInt(&p.Dhi, o.Dhi)
	copyInt(&p.Dout, o.Dout)
	copyInt(&p.Dlazy, o.Dlazy)
	if o.HeartbeatInterval != nil {
		v := *o.HeartbeatInterval
		p.HeartbeatInterval = &v
	}
	return p
}

// routerParams returns pubsub.DefaultGossipSubParams() with p applied, or an
// error if the result is not a valid router configuration.
func (p GossipSubParams) routerParams() (pubsub.GossipSubParams, error) {
	rp := pubsub.DefaultGossipSubParams()
	for _, f := range []struct {
		name string
		src  *int
		dst  *int
	}{
		{"D", p.D, &rp.D},
		{"Dlo", p.Dlo, &rp.Dlo},
		{"Dhi", p.Dhi, &rp.Dhi},
		{"Dout", p.Dout, &rp.Dout},
		{"Dlazy", p.Dlazy, &rp.Dlazy},
	} {
		if f.src == nil {
			continue
		}
		if *f.src < 0 {
			return rp, errors.Errorf("gossipsub %s=%d must not be negative", f.name, *f.src)
		}
		*f.dst = *f.src
	}
	if p.HeartbeatInterval != nil {
		if *p.HeartbeatInterval < MinGossipSubHeartbeatInterval {
			return rp, errors.Errorf("gossipsub HeartbeatInterval=%s must be at least %s", *p.HeartbeatInterval, MinGossipSubHeartbeatInterval)
		}
		rp.HeartbeatInterval = *p.HeartbeatInterval
	}
	// The checks below cover every rule of GossipSubParams.validate in
	// go-libp2p-pubsub v0.18.0, applied to the resulting parameters (the
	// defaults come from exported, writable package variables), except its
	// exemption for D=Dlo=Dhi=Dout=0 (a bootstrapper that keeps no mesh): a
	// host that joins topics needs a mesh.
	if err := checkGossipSubHistory(rp); err != nil {
		return rp, err
	}
	switch {
	case rp.D <= 0:
		return rp, errors.Errorf("gossipsub D=%d must be positive", rp.D)
	case rp.Dlo > rp.D:
		return rp, errors.Errorf("gossipsub Dlo=%d must not exceed D=%d", rp.Dlo, rp.D)
	case rp.D > rp.Dhi:
		return rp, errors.Errorf("gossipsub D=%d must not exceed Dhi=%d", rp.D, rp.Dhi)
	case rp.Dscore > rp.Dhi:
		return rp, errors.Errorf("gossipsub Dhi=%d must be at least Dscore=%d (Dscore is not configurable)", rp.Dhi, rp.Dscore)
	case rp.Dout >= rp.Dlo:
		return rp, errors.Errorf("gossipsub Dout=%d must be less than Dlo=%d", rp.Dout, rp.Dlo)
	case rp.Dout >= rp.D/2:
		return rp, errors.Errorf("gossipsub Dout=%d must be less than D/2=%d (D=%d)", rp.Dout, rp.D/2, rp.D)
	}
	return rp, nil
}

// checkGossipSubHistory checks the message cache parameters. History is not
// configurable here, but its defaults are exported, writable variables of
// go-libp2p-pubsub. HistoryGossip above HistoryLength panics the message cache
// constructor; a zero HistoryLength or a negative HistoryGossip can panic
// when the cache is shifted or gossip is emitted.
func checkGossipSubHistory(rp pubsub.GossipSubParams) error {
	switch {
	case rp.HistoryLength <= 0:
		return errors.Errorf("gossipsub HistoryLength=%d must be positive", rp.HistoryLength)
	case rp.HistoryGossip < 0:
		return errors.Errorf("gossipsub HistoryGossip=%d must not be negative", rp.HistoryGossip)
	case rp.HistoryGossip > rp.HistoryLength:
		return errors.Errorf("gossipsub HistoryGossip=%d must not exceed HistoryLength=%d", rp.HistoryGossip, rp.HistoryLength)
	}
	return nil
}

// gossipSubOptions returns the pubsub options that apply cfg.GossipSub. It
// returns no option when nothing is overridden, so the router keeps exactly
// the parameters it was created with; in GossipSub mode the history of those
// parameters is still checked.
func gossipSubOptions(cfg *Config) ([]pubsub.Option, error) {
	if !cfg.Gossip {
		if cfg.GossipSub.IsSet() {
			return nil, errors.New("gossipsub parameters are set but gossip is disabled")
		}
		return nil, nil
	}
	if !cfg.GossipSub.IsSet() {
		return nil, checkGossipSubHistory(pubsub.DefaultGossipSubParams())
	}
	rp, err := cfg.GossipSub.routerParams()
	if err != nil {
		return nil, err
	}
	return []pubsub.Option{pubsub.WithGossipSubParams(rp)}, nil
}
