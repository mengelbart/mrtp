package moq

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrTrackEnded is returned by Cache.Next once the cache is closed and the
// cursor has read everything left.
var ErrTrackEnded = errors.New("moq: track ended")

// Object is one MoQ object of a track.
type Object struct {
	Group   uint64
	ID      uint64
	Payload []byte
	// Arrival is when the object entered the cache.
	Arrival time.Time
}

// CacheConfig bounds a Cache.
type CacheConfig struct {
	// MaxGroups is how many of the newest groups are kept. Default 2.
	MaxGroups int
	// MaxBytes caps the payload bytes of the kept groups. Older groups are
	// evicted first. A group that alone exceeds it is dropped, and objects
	// of it that arrive later are ignored. Default 32 MiB.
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

type group struct {
	id      uint64
	objects []Object
	bytes   int
}

// Cache holds the newest groups of one track. It is the queue of every
// subscription to the track: each subscription reads it with its own Cursor,
// so a slow subscriber holds no memory beyond the cache bounds and never
// stalls the writer.
type Cache struct {
	cfg CacheConfig

	mu sync.Mutex
	// groups is ordered by id.
	groups []*group
	bytes  int
	// dropped is the newest group dropped for exceeding MaxBytes.
	dropped    uint64
	hasDropped bool
	closed     bool
	// changed is closed and replaced on every change.
	changed chan struct{}
}

// NewCache returns an empty cache.
func NewCache(cfg CacheConfig) *Cache {
	return &Cache{
		cfg:     cfg.withDefaults(),
		changed: make(chan struct{}),
	}
}

// Cursor is a read position in a Cache. The zero Cursor starts at the first
// group with an id of at least zero.
type Cursor struct {
	group uint64
	index int
}

// Group is the id of the group the cursor reads or waits for.
func (c Cursor) Group() uint64 { return c.group }

// Append adds o, stamped with its arrival time. Objects of groups older than
// the kept ones, or of a dropped group, are ignored. Append after Close is a
// no-op.
func (c *Cache) Append(o Object) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || (c.hasDropped && o.Group == c.dropped) {
		return
	}
	if o.Arrival.IsZero() {
		o.Arrival = time.Now()
	}
	g := c.groupLocked(o.Group)
	if g == nil {
		return
	}
	g.objects = append(g.objects, o)
	g.bytes += len(o.Payload)
	c.bytes += len(o.Payload)
	c.evictLocked()
	c.notifyLocked()
}

// groupLocked returns the kept group with id, creating it if it is newer than
// the oldest kept group, or nil.
func (c *Cache) groupLocked(id uint64) *group {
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
	g := &group{id: id}
	c.groups = append(c.groups, nil)
	copy(c.groups[i+1:], c.groups[i:])
	c.groups[i] = g
	return g
}

func (c *Cache) evictLocked() {
	for len(c.groups) > c.cfg.MaxGroups || (c.bytes > c.cfg.MaxBytes && len(c.groups) > 0) {
		g := c.groups[0]
		if len(c.groups) == 1 {
			c.dropped, c.hasDropped = g.id, true
		}
		c.bytes -= g.bytes
		c.groups = c.groups[1:]
	}
}

func (c *Cache) notifyLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

// Close ends the track. Cursors read what is left, then get ErrTrackEnded.
func (c *Cache) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		c.notifyLocked()
	}
}

// Start returns a cursor at the start of the newest group, or one waiting for
// the first group of an empty cache.
func (c *Cache) Start() Cursor {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.groups) == 0 {
		if c.hasDropped {
			return Cursor{group: c.dropped + 1}
		}
		return Cursor{}
	}
	return Cursor{group: c.groups[len(c.groups)-1].id}
}

// Latest reports the id of the newest group, false for an empty cache.
func (c *Cache) Latest() (uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.groups) == 0 {
		return 0, false
	}
	return c.groups[len(c.groups)-1].id, true
}

// Next returns the object at cur and advances it. At the end of a group it
// moves on to the next kept group, or waits for more objects. A cursor whose
// group was evicted moves to the oldest kept group newer than it.
func (c *Cache) Next(ctx context.Context, cur *Cursor) (Object, error) {
	for {
		c.mu.Lock()
		o, ok := c.nextLocked(cur)
		closed, changed := c.closed, c.changed
		c.mu.Unlock()
		if ok {
			return o, nil
		}
		if closed {
			return Object{}, ErrTrackEnded
		}
		select {
		case <-ctx.Done():
			return Object{}, context.Cause(ctx)
		case <-changed:
		}
	}
}

func (c *Cache) nextLocked(cur *Cursor) (Object, bool) {
	for i, g := range c.groups {
		if g.id < cur.group {
			continue
		}
		if g.id > cur.group {
			cur.group, cur.index = g.id, 0
		}
		if cur.index < len(g.objects) {
			o := g.objects[cur.index]
			cur.index++
			return o, true
		}
		if i+1 < len(c.groups) {
			cur.group, cur.index = c.groups[i+1].id, 0
			continue
		}
		return Object{}, false
	}
	return Object{}, false
}

// Skip moves cur to the start of the group after its current one, and reports
// whether that group is already in the cache.
func (c *Cache) Skip(cur *Cursor) bool {
	cur.group, cur.index = cur.group+1, 0
	latest, ok := c.Latest()
	return ok && latest >= cur.group
}
