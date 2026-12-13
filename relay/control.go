package relay

import (
	"slices"
	"sync"
	"time"

	"github.com/mengelbart/mrtp/v2"
)

// defaultKeyframeInterval is Config.KeyframeInterval if that is zero.
const defaultKeyframeInterval = 500 * time.Millisecond

// trackControl is the control fan-in of a track. Control events of the
// subscribers reach it through the native caches, and it forwards them to the
// publisher.
type trackControl struct {
	mu sync.Mutex
	up mrtp.Controllable
	// linked returns the upstreams the pipeline linked to the native caches of
	// each layer.
	linked [][]func() []mrtp.Controllable
	// pending is when a keyframe of each layer was requested, zero if none is
	// pending.
	pending []time.Time
	// demand is what each open subscription wants.
	demand map[*Subscription]demand

	// sendMu orders the demand sends. sent is the last demand sent.
	sendMu sync.Mutex
	sent   []mrtp.LayerWant
}

// demand is the layer and highest rate a subscription wants.
type demand struct{ layer, maxBps int }

func (c *trackControl) init(layers int) {
	c.linked = make([][]func() []mrtp.Controllable, layers)
	c.pending = make([]time.Time, layers)
	c.demand = map[*Subscription]demand{}
	c.sent = make([]mrtp.LayerWant, layers)
}

// SetUpstream makes c the publisher of t. The control events of the track's
// subscribers go to c, coalesced, and c gets the track's [mrtp.LayerDemand]. A
// track without it reaches the upstreams linked to its native caches.
func SetUpstream(t *Track, c mrtp.Controllable) {
	t.ctl.mu.Lock()
	t.ctl.up = c
	t.ctl.mu.Unlock()
	t.ctl.sendMu.Lock()
	t.ctl.sent = make([]mrtp.LayerWant, len(t.ctl.sent))
	t.ctl.sendMu.Unlock()
	t.sendDemand()
}

// trackHandler receives the control events of the cursors of a native cache.
type trackHandler struct {
	t     *Track
	layer int
}

// Control implements [mrtp.Controllable]. It handles KeyFrameRequest, for the
// layer of the cache. Rate requests are not forwarded, the track's
// [mrtp.LayerDemand] replaces them.
func (h trackHandler) Control(e mrtp.ControlEvent) error {
	if _, ok := e.(mrtp.KeyFrameRequest); !ok {
		return mrtp.UnsupportedControl(e)
	}
	return h.t.keyFrame(h.layer)
}

// attach routes the control events of the native cache of layer to the track.
// linked returns the cache's linked upstreams.
func (t *Track) attach(layer int, linked func() []mrtp.Controllable) {
	t.ctl.mu.Lock()
	t.ctl.linked[layer] = append(t.ctl.linked[layer], linked)
	t.ctl.mu.Unlock()
}

// keyFrame forwards a request for a keyframe of layer unless one is pending.
func (t *Track) keyFrame(layer int) error {
	c := &t.ctl
	interval := t.publisher.relay.cfg.KeyframeInterval
	if interval <= 0 {
		interval = defaultKeyframeInterval
	}
	now := time.Now()
	c.mu.Lock()
	if p := c.pending[layer]; !p.IsZero() && now.Sub(p) < interval {
		c.mu.Unlock()
		return nil
	}
	c.pending[layer] = now
	up, linked := c.up, c.linkedLocked(layer)
	c.mu.Unlock()

	var err error
	if up != nil {
		err = up.Control(mrtp.KeyFrameRequest{Layer: layer})
	} else {
		err = mrtp.ControlAll(linked, mrtp.KeyFrameRequest{Layer: layer})
	}
	if err != nil {
		c.mu.Lock()
		if c.pending[layer].Equal(now) {
			c.pending[layer] = time.Time{}
		}
		c.mu.Unlock()
	}
	return err
}

// keyFrameArrived ends the pending keyframe request of layer.
func (t *Track) keyFrameArrived(layer int) {
	t.ctl.mu.Lock()
	t.ctl.pending[layer] = time.Time{}
	t.ctl.mu.Unlock()
}

// linkedLocked returns the upstreams linked to the native caches of layer.
func (c *trackControl) linkedLocked(layer int) []mrtp.Controllable {
	var ups []mrtp.Controllable
	for _, f := range c.linked[layer] {
		ups = append(ups, f()...)
	}
	return ups
}

// SetDemand states that the subscription wants layer at up to maxBps bit/s, 0
// for no limit. A subscription without SetDemand wants the layer it reads with
// no limit, a [SubscribeLayers] one wants layer 0. The track sends the
// aggregate of its subscriptions upstream as a [mrtp.LayerDemand] when it
// changes.
func (s *Subscription) SetDemand(layer, maxBps int) {
	t := s.track
	if layer < 0 || layer >= len(t.ctl.pending) {
		return
	}
	c := &t.ctl
	c.mu.Lock()
	if _, ok := c.demand[s]; !ok {
		c.mu.Unlock()
		return
	}
	c.demand[s] = demand{layer: layer, maxBps: max(maxBps, 0)}
	c.mu.Unlock()
	t.sendDemand()
}

// aggregate returns what the subscriptions want per layer.
func (t *Track) aggregate() []mrtp.LayerWant {
	c := &t.ctl
	out := make([]mrtp.LayerWant, len(c.pending))
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, d := range c.demand {
		w := &out[d.layer]
		switch {
		case !w.Wanted:
			*w = mrtp.LayerWant{Wanted: true, MaxBps: d.maxBps}
		case w.MaxBps == 0 || d.maxBps == 0:
			w.MaxBps = 0
		default:
			w.MaxBps = max(w.MaxBps, d.maxBps)
		}
	}
	return out
}

// sendDemand sends the aggregate demand upstream if it changed since the last
// send. It does nothing while no upstream is known.
func (t *Track) sendDemand() {
	c := &t.ctl
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	d := t.aggregate()
	if slices.Equal(d, c.sent) {
		return
	}
	c.mu.Lock()
	up := c.up
	var ups []mrtp.Controllable
	for layer := range c.linked {
		ups = append(ups, c.linkedLocked(layer)...)
	}
	c.mu.Unlock()
	if up == nil && len(ups) == 0 {
		return
	}
	c.sent = d
	e := mrtp.LayerDemand{Layers: d}
	if up != nil {
		_ = up.Control(e)
		return
	}
	_ = mrtp.ControlAll(ups, e)
}
