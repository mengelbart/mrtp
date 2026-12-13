package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/mengelbart/mrtp/v2"
)

// ErrFormatChanged is wrapped by the error a [CacheCursor] returns when it
// reaches a group of another format than its own.
var ErrFormatChanged = errors.New("pipeline: cache format changed")

// FormatChangeError is returned by [CacheCursor.Pull] and [CacheCursor.Next]
// at the start of a group whose format differs from the cursor's. The cursor
// stays at that group, so a new cursor from [Cache.CursorAt] continues there.
type FormatChangeError struct {
	Group  uint64
	Format mrtp.Format
}

func (e *FormatChangeError) Error() string {
	return fmt.Sprintf("pipeline: group %v has format %v", e.Group, e.Format)
}

// Unwrap returns ErrFormatChanged.
func (e *FormatChangeError) Unwrap() error { return ErrFormatChanged }

// CacheConfig bounds a Cache.
type CacheConfig struct {
	// MaxGroups is how many of the newest groups are kept. Default 2.
	MaxGroups int
	// MaxBytes caps the size of the kept groups. Older groups are evicted
	// first. A group that alone exceeds it loses its oldest packets: readers
	// in it continue, new readers wait for the next group. Default 32 MiB.
	MaxBytes int
}

func (c CacheConfig) withDefaults() CacheConfig {
	if c.MaxGroups <= 0 {
		c.MaxGroups = 2
	}
	if c.MaxBytes <= 0 {
		c.MaxBytes = 32 << 20
	}
	return c
}

// CachePolicy tells a cache how to read its packets.
type CachePolicy[T any] interface {
	// StartsGroup reports a packet that begins a new group, a keyframe for
	// media.
	StartsGroup(*T) bool
	// Size is what a packet counts against MaxBytes.
	Size(*T) int
}

// CacheStamper is an optional [CachePolicy] extension. Write and Append call
// Stamp before storing a packet, so that it carries the ids the cache gave it.
type CacheStamper[T any] interface {
	Stamp(v *T, group, object uint64)
}

// CacheEntry is the metadata of a cached packet.
type CacheEntry struct {
	Group, Object uint64
	// Arrival is when the packet entered the cache.
	Arrival time.Time
}

type cacheItem[T any] struct {
	pkt     mrtp.Packet[T]
	arrival time.Time
	size    int
}

type cacheGroup[T any] struct {
	id     uint64
	format mrtp.Format
	// base is the object id of items[0], above 0 once the group lost its
	// start to MaxBytes and new readers can no longer start at it.
	base  int
	items []cacheItem[T]
	bytes int
}

// Cache holds the newest groups of one stream. It is the sink that ends a
// publisher graph, and each reader starts its own graph at a [CacheCursor], so
// a slow reader holds no memory beyond the cache bounds and never stalls the
// writer.
type Cache[T any] struct {
	cfg     CacheConfig
	policy  CachePolicy[T]
	stamper CacheStamper[T]

	mu sync.Mutex
	// groups is ordered by id.
	groups []*cacheGroup[T]
	bytes  int
	// top is the newest group id seen, kept or not.
	top    uint64
	hasTop bool
	format mrtp.Format
	// newGroup makes the next Write start a group, after a format change.
	newGroup bool
	closed   bool
	// changed is closed and replaced on every change.
	changed    chan struct{}
	ups        []mrtp.Controllable
	handler    mrtp.Controllable
	onGroup    func(group uint64)
	onOversize func(group uint64)
}

// NewCache returns an empty cache reading its packets with p.
func NewCache[T any](cfg CacheConfig, p CachePolicy[T]) *Cache[T] {
	c := &Cache[T]{
		cfg:     cfg.withDefaults(),
		policy:  p,
		changed: make(chan struct{}),
	}
	c.stamper, _ = p.(CacheStamper[T])
	return c
}

// LinkControl implements [mrtp.ControlLinker].
func (c *Cache[T]) LinkControl(up mrtp.Controllable) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ups = append(c.ups, up)
}

// HandleControl makes h receive the control events of the cursors, instead of
// the linked upstreams.
func (c *Cache[T]) HandleControl(h mrtp.Controllable) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.handler = h
}

// Upstreams returns the upstreams linked with LinkControl.
func (c *Cache[T]) Upstreams() []mrtp.Controllable {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]mrtp.Controllable(nil), c.ups...)
}

// OnGroup makes f run, without the cache's lock held, whenever Write or Append
// starts a group newer than all before it.
func (c *Cache[T]) OnGroup(f func(group uint64)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onGroup = f
}

// OnOversize makes f run, without the cache's lock held, for every packet of
// the newest group once that group holds more than half of MaxBytes. A source
// asked for a new group early keeps new readers from waiting for one.
func (c *Cache[T]) OnOversize(f func(group uint64)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onOversize = f
}

func (c *Cache[T]) control(e mrtp.ControlEvent) error {
	c.mu.Lock()
	h, ups := c.handler, append([]mrtp.Controllable(nil), c.ups...)
	c.mu.Unlock()
	if h != nil {
		return h.Control(e)
	}
	return mrtp.ControlAll(ups, e)
}

// Negotiate implements [mrtp.Sink]. It sets the format of the groups started
// after it. A format that differs from the current one starts a new group with
// the next packet.
func (c *Cache[T]) Negotiate(f mrtp.Format) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.format != nil && f != c.format {
		c.newGroup = true
	}
	c.format = f
	return nil
}

// Write implements [mrtp.Sink]. The cache stores p until it is evicted. A
// packet that starts a group, or follows a format change, gets the id after
// the newest group.
func (c *Cache[T]) Write(p mrtp.Packet[T]) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		p.Release()
		return nil
	}
	start := !c.hasTop || c.newGroup || c.policy.StartsGroup(p.Value())
	id := c.top
	if start {
		c.newGroup = false
		if c.hasTop {
			id++
		} else {
			id = 0
		}
	}
	started, oversize := c.storeLocked(id, p)
	c.notifyStored(id, started, oversize)
	return nil
}

// Append adds p to group, which is created if it is newer than the oldest kept
// group. Packets of groups older than the kept ones are released. Object ids
// count in arrival order.
func (c *Cache[T]) Append(group uint64, p mrtp.Packet[T]) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		p.Release()
		return
	}
	started, oversize := c.storeLocked(group, p)
	c.notifyStored(group, started, oversize)
}

// notifyStored unlocks the cache and runs the callbacks for a packet stored in
// group.
func (c *Cache[T]) notifyStored(group uint64, started, oversize bool) {
	onGroup, onOversize := c.onGroup, c.onOversize
	c.mu.Unlock()
	if started && onGroup != nil {
		onGroup(group)
	}
	if oversize && onOversize != nil {
		onOversize(group)
	}
}

// storeLocked adds p to group id and reports whether that started a group
// newer than all before it, and whether id is the newest group and holds more
// than half of MaxBytes.
func (c *Cache[T]) storeLocked(id uint64, p mrtp.Packet[T]) (started, oversize bool) {
	g := c.groupLocked(id)
	if g == nil {
		p.Release()
		return false, false
	}
	if !c.hasTop || id > c.top {
		c.top, c.hasTop = id, true
		started = len(g.items) == 0 && g.base == 0
	}
	v := p.Value()
	if c.stamper != nil {
		c.stamper.Stamp(v, id, uint64(g.base+len(g.items)))
	}
	size := c.policy.Size(v)
	g.items = append(g.items, cacheItem[T]{pkt: p, arrival: time.Now(), size: size})
	g.bytes += size
	c.bytes += size
	oversize = id == c.top && g.bytes > c.cfg.MaxBytes/2
	c.evictLocked()
	c.notifyLocked()
	return started, oversize
}

// groupLocked returns the kept group with id, creating it if it is newer than
// the oldest kept group, or nil.
func (c *Cache[T]) groupLocked(id uint64) *cacheGroup[T] {
	i := 0
	for i < len(c.groups) && c.groups[i].id < id {
		i++
	}
	if i < len(c.groups) && c.groups[i].id == id {
		return c.groups[i]
	}
	if i == 0 && len(c.groups) >= c.cfg.MaxGroups {
		return nil
	}
	g := &cacheGroup[T]{id: id, format: c.format}
	c.groups = append(c.groups, nil)
	copy(c.groups[i+1:], c.groups[i:])
	c.groups[i] = g
	return g
}

// evictLocked removes the oldest groups beyond the bounds, and trims the oldest
// packets of a single group that exceeds MaxBytes.
func (c *Cache[T]) evictLocked() {
	for len(c.groups) > c.cfg.MaxGroups || (c.bytes > c.cfg.MaxBytes && len(c.groups) > 0) {
		g := c.groups[0]
		if len(c.groups) == 1 {
			it := g.items[0]
			g.items[0] = cacheItem[T]{}
			g.items = g.items[1:]
			g.base++
			g.bytes -= it.size
			c.bytes -= it.size
			it.pkt.Release()
			continue
		}
		c.bytes -= g.bytes
		c.groups = c.groups[1:]
		for _, it := range g.items {
			it.pkt.Release()
		}
	}
}

func (c *Cache[T]) notifyLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

// EndOfStream implements [mrtp.Sink]. Cursors read what is left, then get
// io.EOF.
func (c *Cache[T]) EndOfStream() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		c.notifyLocked()
	}
	return nil
}

// Close ends the stream like EndOfStream and releases every held packet.
func (c *Cache[T]) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, g := range c.groups {
		for _, it := range g.items {
			it.pkt.Release()
		}
	}
	c.groups, c.bytes = nil, 0
	if !c.closed {
		c.closed = true
		c.notifyLocked()
	}
	return nil
}

// Latest reports the id of the newest kept group, false for an empty cache.
func (c *Cache[T]) Latest() (uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.groups) == 0 {
		return 0, false
	}
	return c.groups[len(c.groups)-1].id, true
}

// Cursor returns a cursor at the start of the newest group, or one waiting for
// the next group if the newest lost its start or the cache is empty.
func (c *Cache[T]) Cursor() *CacheCursor[T] {
	return c.CursorFresh(-1)
}

// CursorFresh returns a cursor at the start of the newest group if its first
// packet arrived at most maxAge ago, and otherwise one waiting for the group
// after it. A negative maxAge accepts a group of any age.
func (c *Cache[T]) CursorFresh(maxAge time.Duration) *CacheCursor[T] {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n := len(c.groups); n > 0 {
		g := c.groups[n-1]
		if g.base == 0 && (maxAge < 0 || len(g.items) > 0 && time.Since(g.items[0].arrival) <= maxAge) {
			return &CacheCursor[T]{cache: c, group: g.id}
		}
	}
	cur := &CacheCursor[T]{cache: c}
	if c.hasTop {
		cur.group = c.top + 1
	}
	return cur
}

// CursorAt returns a cursor at the start of group, or of the oldest kept group
// after it whose start is kept.
func (c *Cache[T]) CursorAt(group uint64) *CacheCursor[T] {
	return &CacheCursor[T]{cache: c, group: group}
}

// CacheCursor is a read position in a [Cache], with its own graph position:
// the puller at the start of a subscriber's graph.
type CacheCursor[T any] struct {
	cache *Cache[T]

	// The fields below are guarded by cache.mu.
	group  uint64
	index  int
	format mrtp.Format
	fixed  bool
}

// Format implements [mrtp.Puller]. It is the format of the group the cursor
// starts at, or the cache's current format if that group is not there yet.
func (cur *CacheCursor[T]) Format() mrtp.Format {
	c := cur.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	if !cur.fixed {
		cur.format, cur.fixed = c.format, true
		for _, g := range c.groups {
			if g.id >= cur.group {
				cur.format = g.format
				break
			}
		}
	}
	return cur.format
}

// Latest reports the id of the newest kept group of the cursor's cache, false
// for an empty cache.
func (cur *CacheCursor[T]) Latest() (uint64, bool) { return cur.cache.Latest() }

// Group is the id of the group the cursor reads or waits for.
func (cur *CacheCursor[T]) Group() uint64 {
	cur.cache.mu.Lock()
	defer cur.cache.mu.Unlock()
	return cur.group
}

// Pull implements [mrtp.Puller]. It returns a clone of the next packet and
// blocks until there is one. At the end of the stream it returns io.EOF.
func (cur *CacheCursor[T]) Pull(ctx context.Context) (mrtp.Packet[T], error) {
	p, _, err := cur.Next(ctx)
	return p, err
}

// Next is Pull with the packet's metadata. At the end of a group it moves on
// to the next kept group, and a cursor whose group was evicted moves to the
// oldest kept group newer than it. At a group of another format it returns a
// [FormatChangeError] without moving past the group.
func (cur *CacheCursor[T]) Next(ctx context.Context) (mrtp.Packet[T], CacheEntry, error) {
	for {
		p, e, changed, err := cur.Poll()
		if err != nil || p != nil {
			return p, e, err
		}
		select {
		case <-ctx.Done():
			return nil, CacheEntry{}, context.Cause(ctx)
		case <-changed:
		}
	}
}

// Poll is Next without blocking. If no packet is there yet it returns a nil
// packet and a channel that is closed when the cache changes. At the end of the
// stream it returns io.EOF.
func (cur *CacheCursor[T]) Poll() (mrtp.Packet[T], CacheEntry, <-chan struct{}, error) {
	c := cur.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	p, e, ok, err := cur.nextLocked()
	switch {
	case err != nil:
		return nil, CacheEntry{}, nil, err
	case ok:
		return p, e, nil, nil
	case c.closed:
		return nil, CacheEntry{}, nil, io.EOF
	}
	return nil, CacheEntry{}, c.changed, nil
}

func (cur *CacheCursor[T]) nextLocked() (mrtp.Packet[T], CacheEntry, bool, error) {
	c := cur.cache
	for i, g := range c.groups {
		if g.id < cur.group {
			continue
		}
		if g.id > cur.group {
			cur.group, cur.index = g.id, 0
		}
		if cur.index < g.base {
			// A cursor that read nothing of the group cannot start without
			// its start, one that did skips the trimmed packets.
			if cur.index == 0 {
				cur.group = g.id + 1
				continue
			}
			cur.index = g.base
		}
		if cur.index == 0 {
			if !cur.fixed {
				cur.format, cur.fixed = g.format, true
			} else if g.format != cur.format {
				return nil, CacheEntry{}, false, &FormatChangeError{Group: g.id, Format: g.format}
			}
		}
		if k := cur.index - g.base; k < len(g.items) {
			it := g.items[k]
			e := CacheEntry{Group: g.id, Object: uint64(cur.index), Arrival: it.arrival}
			cur.index++
			return it.pkt.Clone(), e, true, nil
		}
		if i+1 < len(c.groups) {
			cur.group, cur.index = c.groups[i+1].id, 0
			continue
		}
		break
	}
	return nil, CacheEntry{}, false, nil
}

// Skip moves the cursor to the start of the group after its current one, and
// reports whether that group is already in the cache.
func (cur *CacheCursor[T]) Skip() bool {
	c := cur.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	cur.group, cur.index = cur.group+1, 0
	n := len(c.groups)
	return n > 0 && c.groups[n-1].id >= cur.group
}

// Control implements [mrtp.Controllable]. It goes to the cache's handler, or
// to its linked upstreams.
func (cur *CacheCursor[T]) Control(e mrtp.ControlEvent) error {
	return cur.cache.control(e)
}

// Close implements [mrtp.Element]. The cache and its packets stay untouched.
func (cur *CacheCursor[T]) Close() error { return nil }

var (
	_ mrtp.Sink[struct{}]   = (*Cache[struct{}])(nil)
	_ mrtp.ControlLinker    = (*Cache[struct{}])(nil)
	_ mrtp.Puller[struct{}] = (*CacheCursor[struct{}])(nil)
	_ mrtp.Controllable     = (*CacheCursor[struct{}])(nil)
)
