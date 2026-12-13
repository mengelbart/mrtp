package relay

import (
	"errors"
	"fmt"
	"reflect"
	"sync"

	"github.com/mengelbart/mrtp/v2/pipeline"
)

var (
	// ErrNoCache is returned by Subscribe for a layer with no cache of the
	// requested unit and no converter to derive one.
	ErrNoCache = errors.New("relay: no cache of that unit")
	// ErrCacheExists is returned by SetCache for a layer that already has a
	// cache of that unit.
	ErrCacheExists = errors.New("relay: layer already has a cache of that unit")
	// ErrUnpublished is returned for a track that was unpublished.
	ErrUnpublished = errors.New("relay: track is unpublished")
	// ErrNoLayer is returned for a layer index the track does not have.
	ErrNoLayer = errors.New("relay: no such layer")
)

// Converter derives a cache of unit To from a cache of unit From, such as MoQ
// objects from encoded frames. Build returns the graph that reads cur and
// writes into the derived cache it returns, negotiated already so that its
// first subscribers see its format. The relay runs the graph while the derived
// cache has subscribers.
type Converter[From, To any] struct {
	Build func(cur *pipeline.CacheCursor[From]) (*pipeline.Graph, *pipeline.Cache[To], error)
}

// converter is a Converter with its unit types erased.
type converter struct {
	from reflect.Type
	// build reads the cache of from at its newest group, or at group if at is
	// set.
	build func(cache any, group uint64, at bool) (*pipeline.Graph, any, error)
}

// AddConverter registers c for every track of r.
func AddConverter[From, To any](r *Relay, c Converter[From, To]) {
	r.convMu.Lock()
	defer r.convMu.Unlock()
	to := unitOf[To]()
	r.converters[to] = append(r.converters[to], converter{
		from: unitOf[From](),
		build: func(cache any, group uint64, at bool) (*pipeline.Graph, any, error) {
			from := cache.(*pipeline.Cache[From])
			if at {
				return c.Build(from.CursorAt(group))
			}
			return c.Build(from.Cursor())
		},
	})
}

func unitOf[T any]() reflect.Type { return reflect.TypeFor[T]() }

// layerCache is one cache of a layer, native or derived.
type layerCache struct {
	cache any
	// branch is the graph of a derived cache, nil for a native one.
	branch *pipeline.Graph
	// subs counts the subscriptions of a derived cache.
	subs int
	// conv built a derived cache.
	conv *converter
	// ended is set once the derived cache's graph ended. next is the cache
	// that replaced it after a format change of its source, nil if there is
	// none, and failed is why rebuilding did not work.
	ended  bool
	next   *layerCache
	failed error
}

// latest follows the replacements of a derived cache to the newest one.
func (lc *layerCache) latest() *layerCache {
	for lc.next != nil {
		lc = lc.next
	}
	return lc
}

// heldCache is a cache a subscription uses, and the layer it is of.
type heldCache struct {
	layer int
	lc    *layerCache
}

// trackCaches holds the caches of a track's layers by unit.
type trackCaches struct {
	mu     sync.Mutex
	layers []map[reflect.Type]*layerCache
	// subs are the open subscriptions.
	subs   map[*Subscription]struct{}
	closed bool
}

func (c *trackCaches) init(layers int) {
	c.layers = make([]map[reflect.Type]*layerCache, max(layers, 1))
	for i := range c.layers {
		c.layers[i] = map[reflect.Type]*layerCache{}
	}
	c.subs = map[*Subscription]struct{}{}
}

// SetCache makes c the native cache of layer for unit T. The publisher's graph
// writes into it, and Unpublish ends its stream.
func SetCache[T any](t *Track, layer int, c *pipeline.Cache[T]) error {
	tc := &t.caches
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if tc.closed {
		return ErrUnpublished
	}
	if layer < 0 || layer >= len(tc.layers) {
		return fmt.Errorf("%w: %d", ErrNoLayer, layer)
	}
	u := unitOf[T]()
	if tc.layers[layer][u] != nil {
		return ErrCacheExists
	}
	tc.layers[layer][u] = &layerCache{cache: c}
	t.attach(layer, c.Upstreams)
	c.HandleControl(trackHandler{t: t, layer: layer})
	c.OnGroup(func(uint64) { t.keyFrameArrived(layer) })
	c.OnOversize(func(uint64) { _ = t.keyFrame(layer) })
	return nil
}

// CacheOf returns the native or running derived cache of layer for unit T, or
// nil.
func CacheOf[T any](t *Track, layer int) *pipeline.Cache[T] {
	tc := &t.caches
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if layer < 0 || layer >= len(tc.layers) {
		return nil
	}
	if lc := tc.layers[layer][unitOf[T]()]; lc != nil {
		return lc.cache.(*pipeline.Cache[T])
	}
	return nil
}

// Subscription is one subscriber graph on a layer cache of a track.
type Subscription struct {
	track *Track
	// layer is the layer read, -1 for a subscription over all layers.
	layer int
	// held are the caches the subscription uses, one per layer it can read.
	held []heldCache
	unit reflect.Type
	// start opens the graph at a cursor of the given layer and group, or of
	// the newest group if at is false.
	start func(layer int, group uint64, at bool) (*pipeline.Graph, error)

	done chan struct{}
	// guarded by track.caches.mu
	graph *pipeline.Graph
	err   error
	// waiting is set while the graph ended with its derived cache and the
	// cache's replacement is not known yet.
	waiting bool
	closed  bool
}

// Build makes a subscriber graph that reads cur. The relay runs it, and on a
// format change calls Build again with a cursor at the group of the new format.
type Build[T any] func(cur *pipeline.CacheCursor[T]) (*pipeline.Graph, error)

// Subscribe runs a subscriber graph on the cache of layer for unit T, starting
// at its newest group. Without a native cache of T it starts a converter's
// branch from another unit, which runs while it has subscribers.
func Subscribe[T any](t *Track, layer int, build Build[T]) (*Subscription, error) {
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
	s := &Subscription{track: t, layer: layer, unit: u, done: make(chan struct{})}
	if _, err := s.acquireLocked(r, layer); err != nil {
		return nil, err
	}
	s.start = func(_ int, group uint64, at bool) (*pipeline.Graph, error) {
		cache := s.held[0].lc.cache.(*pipeline.Cache[T])
		cur := cache.Cursor()
		if at {
			cur = cache.CursorAt(group)
		}
		return build(cur)
	}
	return s.openLocked(layer)
}

// acquireLocked returns the cache of the subscription's unit on layer, starting
// a converter's branch if there is no native cache, and holds it.
func (s *Subscription) acquireLocked(r *Relay, layer int) (*layerCache, error) {
	t, tc := s.track, &s.track.caches
	if layer < 0 || layer >= len(tc.layers) {
		return nil, fmt.Errorf("%w: %d", ErrNoLayer, layer)
	}
	lc := tc.layers[layer][s.unit]
	if lc == nil {
		var err error
		if lc, err = t.branchLocked(r, layer, s.unit); err != nil {
			s.endLocked(err)
			return nil, err
		}
	}
	if lc.branch != nil {
		lc.subs++
	}
	s.held = append(s.held, heldCache{layer: layer, lc: lc})
	return lc, nil
}

// openLocked registers s and starts its graph at layer.
func (s *Subscription) openLocked(layer int) (*Subscription, error) {
	s.track.caches.subs[s] = struct{}{}
	s.track.ctl.mu.Lock()
	s.track.ctl.demand[s] = demand{layer: max(layer, 0)}
	s.track.ctl.mu.Unlock()
	if err := s.runLocked(layer, 0, false); err != nil {
		s.endLocked(err)
		return nil, err
	}
	return s, nil
}

// branchLocked starts a derived cache of unit u on layer from the first
// convertible native cache.
func (t *Track) branchLocked(r *Relay, layer int, u reflect.Type) (*layerCache, error) {
	r.convMu.Lock()
	convs := r.converters[u]
	r.convMu.Unlock()
	for _, c := range convs {
		from := t.caches.layers[layer][c.from]
		if from == nil {
			continue
		}
		g, cache, err := c.build(from.cache, 0, false)
		if err != nil {
			return nil, err
		}
		lc := &layerCache{cache: cache, branch: g, conv: &c}
		if err := t.runBranchLocked(r, layer, u, lc); err != nil {
			return nil, err
		}
		return lc, nil
	}
	return nil, fmt.Errorf("%w: %v", ErrNoCache, u)
}

// runBranchLocked runs the graph of the derived cache lc and makes it the cache
// of u on layer.
func (t *Track) runBranchLocked(r *Relay, layer int, u reflect.Type, lc *layerCache) error {
	end := func(err error) { t.branchEnded(layer, u, lc, err) }
	if err := r.runner.AddGraph(lc.branch, pipeline.GraphOptions{Isolated: true, OnEnd: end}); err != nil {
		return err
	}
	t.caches.layers[layer][u] = lc
	return nil
}

// branchEnded forgets a derived cache whose graph ended. Closing the graph
// ended the cache's stream. If the graph ended on a format change of its source
// and the cache has subscriptions, a new branch starts at the group of the new
// format and the subscriptions move to it. If it failed, they end with its
// error. Otherwise they complete.
func (t *Track) branchEnded(layer int, u reflect.Type, lc *layerCache, err error) {
	tc := &t.caches
	defer t.sendDemand()
	tc.mu.Lock()
	defer tc.mu.Unlock()
	lc.ended = true
	if tc.layers[layer][u] == lc {
		delete(tc.layers[layer], u)
	}
	if fc, ok := errors.AsType[*pipeline.FormatChangeError](err); ok {
		if !tc.closed && lc.subs > 0 {
			lc.next, lc.failed = t.rebuildLocked(layer, u, lc, fc.Group)
		}
	} else if err != nil {
		lc.failed = fmt.Errorf("relay: converter of %v: %w", u, err)
	}
	for s := range tc.subs {
		if s.waiting && s.holdsLocked(lc) {
			s.waiting = false
			s.resumeLocked(nil)
		}
	}
}

// rebuildLocked starts the replacement of the derived cache lc at group of its
// source.
func (t *Track) rebuildLocked(layer int, u reflect.Type, lc *layerCache, group uint64) (*layerCache, error) {
	from := t.caches.layers[layer][lc.conv.from]
	if from == nil {
		return nil, fmt.Errorf("%w: %v", ErrNoCache, lc.conv.from)
	}
	g, cache, err := lc.conv.build(from.cache, group, true)
	if err != nil {
		return nil, err
	}
	next := &layerCache{cache: cache, branch: g, subs: lc.subs, conv: lc.conv}
	if err := t.runBranchLocked(t.publisher.relay, layer, u, next); err != nil {
		return nil, err
	}
	return next, nil
}

// runLocked starts the subscriber graph and resubscribes it when it ends on a
// format change.
func (s *Subscription) runLocked(layer int, group uint64, at bool) error {
	g, err := s.start(layer, group, at)
	if err != nil {
		return err
	}
	s.graph = g
	r := s.track.publisher.relay
	return r.runner.AddGraph(g, pipeline.GraphOptions{
		Isolated: true,
		OnEnd:    func(err error) { s.ended(g, err) },
	})
}

func (s *Subscription) ended(g *pipeline.Graph, err error) {
	tc := &s.track.caches
	defer s.track.sendDemand()
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if s.closed || s.graph != g {
		return
	}
	s.graph = nil
	if fc, ok := errors.AsType[*pipeline.FormatChangeError](err); ok && !tc.closed {
		layer := s.layer
		if lch, ok := errors.AsType[*layerChange](err); ok {
			layer = lch.layer
		}
		if err = s.runLocked(layer, fc.Group, true); err == nil {
			return
		}
	}
	if err == nil && !tc.closed {
		s.resumeLocked(nil)
		return
	}
	s.endLocked(err)
}

// holdsLocked reports whether s uses lc.
func (s *Subscription) holdsLocked(lc *layerCache) bool {
	for _, h := range s.held {
		if h.lc == lc {
			return true
		}
	}
	return false
}

// resumeLocked handles a subscriber graph that completed. If a derived cache it
// reads was replaced, the subscription resubscribes at the newest group of the
// replacement. If one is still ending, it waits for the replacement. Otherwise
// it ends with err.
func (s *Subscription) resumeLocked(err error) {
	moved, pending := -1, false
	for i := range s.held {
		h := &s.held[i]
		if h.lc.branch == nil {
			continue
		}
		if next := h.lc.next; next != nil {
			h.lc = next.latest()
			moved = h.layer
		} else if !h.lc.ended {
			pending = true
		} else if h.lc.failed != nil && err == nil {
			err = h.lc.failed
		}
	}
	switch {
	case moved >= 0:
		layer := s.layer
		if layer < 0 {
			layer = moved
		}
		if rerr := s.runLocked(layer, 0, false); rerr != nil {
			s.endLocked(rerr)
		}
	case pending:
		s.waiting = true
	default:
		s.endLocked(err)
	}
}

// endLocked ends the subscription with err and stops a derived cache that lost
// its last subscriber.
func (s *Subscription) endLocked(err error) {
	if s.closed {
		return
	}
	s.closed, s.err = true, err
	tc := &s.track.caches
	delete(tc.subs, s)
	s.track.ctl.mu.Lock()
	delete(s.track.ctl.demand, s)
	s.track.ctl.mu.Unlock()
	for _, h := range s.held {
		lc := h.lc.latest()
		if lc.branch == nil || lc.ended {
			continue
		}
		lc.subs--
		if lc.subs <= 0 {
			if tc.layers[h.layer][s.unit] == lc {
				delete(tc.layers[h.layer], s.unit)
			}
			go func() { _ = s.track.publisher.relay.runner.Remove(lc.branch) }()
		}
	}
	close(s.done)
}

// Done is closed when the subscription ended.
func (s *Subscription) Done() <-chan struct{} { return s.done }

// Err is why the subscription ended: nil at the end of the track or after
// Close.
func (s *Subscription) Err() error {
	tc := &s.track.caches
	tc.mu.Lock()
	defer tc.mu.Unlock()
	return s.err
}

// Layer is the layer the subscription reads, -1 for one over all layers.
func (s *Subscription) Layer() int { return s.layer }

// Close stops the subscriber graph and waits for it to close. It is safe to
// call more than once.
func (s *Subscription) Close() {
	tc := &s.track.caches
	tc.mu.Lock()
	g := s.graph
	s.graph = nil
	s.endLocked(nil)
	tc.mu.Unlock()
	s.track.sendDemand()
	if g != nil {
		_ = s.track.publisher.relay.runner.Remove(g)
	}
}

// closeCaches ends the streams of the native caches, so that subscriber graphs
// complete, and stops the derived caches.
func (t *Track) closeCaches() {
	tc := &t.caches
	tc.mu.Lock()
	tc.closed = true
	var branches []*pipeline.Graph
	var native []any
	for _, l := range tc.layers {
		for _, lc := range l {
			if lc.branch != nil {
				branches = append(branches, lc.branch)
			} else {
				native = append(native, lc.cache)
			}
		}
	}
	tc.mu.Unlock()
	for _, c := range native {
		if e, ok := c.(interface{ EndOfStream() error }); ok {
			_ = e.EndOfStream()
		}
	}
	r := t.publisher.relay
	for _, g := range branches {
		_ = r.runner.Remove(g)
	}
}
