package relay

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/mrtp/v2/pipeline"
)

// layerChange is the [pipeline.FormatChangeError] of a layer other than the
// subscription's first, so that the subscription resubscribes on that layer.
type layerChange struct {
	layer int
	fc    *pipeline.FormatChangeError
}

func (e *layerChange) Error() string { return fmt.Sprintf("layer %d: %v", e.layer, e.fc) }

func (e *layerChange) Unwrap() error { return e.fc }

// layerPos is a cursor on one layer's cache.
type layerPos[T any] struct {
	layer int
	cur   *pipeline.CacheCursor[T]
	// next is a packet read ahead, held until the active layer has drained
	// what arrived before it.
	next      mrtp.Packet[T]
	nextEntry pipeline.CacheEntry
}

// release drops the packet read ahead.
func (p *layerPos[T]) release() {
	if p != nil && p.next != nil {
		p.next.Release()
		p.next = nil
	}
}

// LayerCursor reads one layer of a track at a time and switches to another
// layer at the start of its next group, which begins at a keyframe for media.
// It is the puller at the start of a [SubscribeLayers] graph.
type LayerCursor[T any] struct {
	caches []*pipeline.Cache[T]
	// ctl are cursors for Control, one per layer.
	ctl []*pipeline.CacheCursor[T]
	// wake interrupts Pull when the target changed.
	wake chan struct{}
	// maxAge is LayerConfig.MaxJoinAge.
	maxAge time.Duration

	mu     sync.Mutex
	target int
	// active is the layer being read, nil before the first packet. pending
	// waits for its first group while the target differs from active.
	active, pending *layerPos[T]
	format          mrtp.Format
	layer           int
	hasLayer        bool
}

// newLayerCursor returns a cursor targeting layer, at the group of it that
// join picks or at group.
func newLayerCursor[T any](caches []*pipeline.Cache[T], cfg LayerConfig, layer int, group uint64, at bool) *LayerCursor[T] {
	lc := &LayerCursor[T]{
		caches: caches,
		wake:   make(chan struct{}, 1),
		maxAge: cfg.MaxJoinAge,
		target: layer,
	}
	for _, c := range caches {
		lc.ctl = append(lc.ctl, c.Cursor())
	}
	cur := lc.join(caches[layer])
	if at {
		cur = caches[layer].CursorAt(group)
	}
	lc.pending = &layerPos[T]{layer: layer, cur: cur}
	return lc
}

// join returns the cursor a reader starts at in cache: the newest group, or
// with a MaxJoinAge, the newest group if it is that fresh and the next one
// otherwise.
func (lc *LayerCursor[T]) join(cache *pipeline.Cache[T]) *pipeline.CacheCursor[T] {
	if lc.maxAge > 0 {
		return cache.CursorFresh(lc.maxAge)
	}
	return cache.Cursor()
}

// Layers returns the number of layers.
func (lc *LayerCursor[T]) Layers() int { return len(lc.caches) }

// SetTarget makes the cursor switch to layer at the start of the next group
// that layer starts. Before the first packet it starts at the group of layer
// a new reader joins. It is safe to call from other goroutines.
func (lc *LayerCursor[T]) SetTarget(layer int) {
	if layer < 0 || layer >= len(lc.caches) {
		return
	}
	lc.mu.Lock()
	changed := lc.target != layer
	lc.target = layer
	lc.retargetLocked()
	lc.mu.Unlock()
	if changed {
		select {
		case lc.wake <- struct{}{}:
		default:
		}
	}
}

// Target is the layer the cursor switches to.
func (lc *LayerCursor[T]) Target() int {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	return lc.target
}

// Current is the layer of the packet Pull returned last, false before the
// first one.
func (lc *LayerCursor[T]) Current() (int, bool) {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	return lc.layer, lc.hasLayer
}

// Format implements [mrtp.Puller]. It is the format of the layer being read, or
// of the layer waited for.
func (lc *LayerCursor[T]) Format() mrtp.Format {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	if lc.format == nil {
		lc.format = lc.position().cur.Format()
	}
	return lc.format
}

// position is the active layer, or the pending one before the first packet.
func (lc *LayerCursor[T]) position() *layerPos[T] {
	if lc.active != nil {
		return lc.active
	}
	return lc.pending
}

// Pull implements [mrtp.Puller]. It blocks until the active layer, or the
// start of the pending layer's group, has a packet. At a group of another
// format it returns a [pipeline.FormatChangeError], and io.EOF at the end of
// the layer.
func (lc *LayerCursor[T]) Pull(ctx context.Context) (mrtp.Packet[T], error) {
	for {
		p, waits, err := lc.poll()
		if err != nil || p != nil {
			return p, err
		}
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-waits[0]:
		case <-waits[1]:
		case <-lc.wake:
		}
	}
}

// poll returns the next packet, or the channels to wait on. The active layer
// is read up to the arrival of the pending layer's first packet, then the
// cursor switches.
func (lc *LayerCursor[T]) poll() (mrtp.Packet[T], [2]<-chan struct{}, error) {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	var waits [2]<-chan struct{}
	pend := lc.pending
	if pend != nil && pend.next == nil {
		p, e, changed, err := pend.cur.Poll()
		switch {
		case err != nil:
			return nil, waits, lc.layerError(pend.layer, err)
		case p != nil:
			f := pend.cur.Format()
			if lc.format != nil && f != lc.format {
				p.Release()
				return nil, waits, &layerChange{layer: pend.layer, fc: &pipeline.FormatChangeError{Group: e.Group, Format: f}}
			}
			pend.next, pend.nextEntry = p, e
		default:
			waits[0] = changed
		}
	}
	if act := lc.active; act != nil {
		p, e, changed, err := act.cur.Poll()
		switch {
		case err != nil && (pend == nil || pend.next == nil):
			return nil, waits, lc.layerError(act.layer, err)
		case p != nil && (pend == nil || pend.next == nil || !e.Arrival.After(pend.nextEntry.Arrival)):
			lc.layer, lc.hasLayer = act.layer, true
			return p, waits, nil
		case p != nil:
			p.Release()
		case err == nil:
			waits[1] = changed
		}
	}
	if pend != nil && pend.next != nil {
		p := pend.next
		pend.next = nil
		lc.format = pend.cur.Format()
		lc.active, lc.pending = pend, nil
		lc.layer, lc.hasLayer = pend.layer, true
		return p, waits, nil
	}
	return nil, waits, nil
}

// retargetLocked opens a cursor on the target layer if it is not the one read
// or waited for.
func (lc *LayerCursor[T]) retargetLocked() {
	if lc.pending != nil && lc.pending.layer == lc.target {
		return
	}
	if lc.pending == nil && lc.active.layer == lc.target {
		return
	}
	if lc.active != nil && lc.active.layer == lc.target {
		lc.pending.release()
		lc.pending = nil
		return
	}
	cache := lc.caches[lc.target]
	cur := lc.join(cache)
	if lc.active != nil {
		cur = cache.CursorAt(0)
		if id, ok := cache.Latest(); ok {
			cur = cache.CursorAt(id + 1)
		}
	}
	lc.pending.release()
	lc.pending = &layerPos[T]{layer: lc.target, cur: cur}
}

// layerError tags a format change with its layer.
func (lc *LayerCursor[T]) layerError(layer int, err error) error {
	if fc, ok := err.(*pipeline.FormatChangeError); ok {
		return &layerChange{layer: layer, fc: fc}
	}
	return err
}

// Control implements [mrtp.Controllable]. A KeyFrameRequest goes to the cache
// of its layer, other events to that of the target layer.
func (lc *LayerCursor[T]) Control(e mrtp.ControlEvent) error {
	layer := lc.Target()
	if req, ok := e.(mrtp.KeyFrameRequest); ok {
		layer = req.Layer
	}
	if layer < 0 || layer >= len(lc.ctl) {
		return fmt.Errorf("%w: %d", ErrNoLayer, layer)
	}
	return lc.ctl[layer].Control(e)
}

// Close implements [mrtp.Element]. It drops the packet read ahead, the caches
// stay untouched.
func (lc *LayerCursor[T]) Close() error {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	lc.pending.release()
	return nil
}

var (
	_ mrtp.Puller[struct{}] = (*LayerCursor[struct{}])(nil)
	_ mrtp.Controllable     = (*LayerCursor[struct{}])(nil)
)

// LayerConfig configures a [SubscribeLayers] subscription.
type LayerConfig struct {
	// MaxJoinAge is how long ago the newest group of a layer may have
	// started for the cursor to start at it. Older, the cursor waits for the
	// next group, and the subscriber asks for a keyframe. Zero always starts
	// at the newest group.
	MaxJoinAge time.Duration
}

// SubscribeLayers runs a subscriber graph on the caches of all layers for unit
// T. The graph reads a [LayerCursor], which starts on layer 0 at the group cfg
// picks. It has the lifecycle of [Subscribe]: on a format change the relay
// calls build again with a cursor at the group of the new format, on the layer
// it changed on.
func SubscribeLayers[T any](t *Track, cfg LayerConfig, build func(cur *LayerCursor[T]) (*pipeline.Graph, error)) (*Subscription, error) {
	r := t.publisher.relay
	r.startRunner()
	u := unitOf[T]()
	tc := &t.caches
	defer t.sendDemand()
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if tc.closed {
		return nil, ErrUnpublished
	}
	s := &Subscription{track: t, layer: -1, unit: u, done: make(chan struct{})}
	for i := range tc.layers {
		if _, err := s.acquireLocked(r, i); err != nil {
			return nil, err
		}
	}
	s.start = func(layer int, group uint64, at bool) (*pipeline.Graph, error) {
		caches := make([]*pipeline.Cache[T], len(s.held))
		for i, h := range s.held {
			caches[i] = h.lc.cache.(*pipeline.Cache[T])
		}
		return build(newLayerCursor(caches, cfg, layer, group, at))
	}
	return s.openLocked(0)
}
