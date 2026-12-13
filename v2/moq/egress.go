package moq

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	"github.com/mengelbart/moqtransport"
	"github.com/mengelbart/mrtp/v2/pipeline"
	"github.com/quic-go/quic-go"
)

// EgressConfig configures how a subscription is served.
type EgressConfig struct {
	// MaxDelay is the delay budget of an object, from its arrival in the
	// cache. An object that cannot be written within it ends its group: the
	// group's stream is reset and the subscription continues at the next
	// group. Zero disables it.
	MaxDelay time.Duration
}

// ErrTrackEnded is returned by a subscription's egress once the track has
// ended and everything cached was served.
var ErrTrackEnded = errors.New("moq: track ended")

// Object is one MoQ object of a track.
type Object struct {
	ID      uint64
	Payload []byte
	// Group is the group of the object, set by the cache that holds it.
	Group uint64
}

// Objects is the format of the objects in a track cache.
type Objects struct{}

func (Objects) String() string { return "moq objects" }

type objectPolicy struct{}

func (objectPolicy) StartsGroup(*Object) bool { return false }

func (objectPolicy) Size(o *Object) int { return len(o.Payload) }

func (objectPolicy) Stamp(o *Object, group, _ uint64) { o.Group = group }

var objectPool = pipeline.NewPool(
	func() *Object { return &Object{} },
	func(o *Object) { *o = Object{} },
)

func newObjectCache(cfg pipeline.CacheConfig) *pipeline.Cache[Object] {
	c := pipeline.NewCache(cfg, objectPolicy{})
	_ = c.Negotiate(Objects{})
	return c
}

// appendObject adds an object to group g of c.
func appendObject(c *pipeline.Cache[Object], g, id uint64, payload []byte) {
	p := objectPool.Get()
	*p.Value() = Object{ID: id, Payload: payload}
	c.Append(g, p)
}

// errorCodeStale resets the stream of a group dropped for its delay budget.
const errorCodeStale = 0x1

// egress writes the objects of a cache to one subscription, one subgroup
// stream per group.
type egress struct {
	cfg   EgressConfig
	cache *pipeline.Cache[Object]
	conn  *conn
	pub   moqtransport.Publisher
	// onSkip is called for each group cut short by the delay budget.
	onSkip func(group uint64)

	sg     *moqtransport.Subgroup
	stream *quic.SendStream
	group  uint64
}

// run serves the subscription until ctx ends, the cache closes, or the
// subscription fails. It returns ErrTrackEnded at the end of the track.
func (e *egress) run(ctx context.Context) error {
	cur := e.cache.Cursor()
	defer e.closeGroup()
	for {
		p, ent, err := cur.Next(ctx)
		if errors.Is(err, io.EOF) {
			return ErrTrackEnded
		}
		if err != nil {
			return err
		}
		err = e.write(cur, p.Value(), ent)
		p.Release()
		if err != nil {
			return err
		}
	}
}

// write serves one object, or cuts its group short.
func (e *egress) write(cur *pipeline.CacheCursor[Object], o *Object, ent pipeline.CacheEntry) error {
	var err error
	if e.cfg.MaxDelay > 0 && time.Since(ent.Arrival) > e.cfg.MaxDelay && e.newerGroup(ent.Group) {
		e.skip(cur, ent.Group)
		return nil
	}
	if e.sg == nil || ent.Group != e.group {
		e.closeGroup()
		if e.sg, e.stream, err = e.conn.openSubgroup(e.pub, ent.Group); err != nil {
			return err
		}
		e.group = ent.Group
	}
	if e.cfg.MaxDelay > 0 {
		_ = e.stream.SetWriteDeadline(ent.Arrival.Add(e.cfg.MaxDelay))
	}
	if _, err = e.sg.WriteObject(o.ID, o.Payload); err != nil {
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			return err
		}
		e.skip(cur, ent.Group)
	}
	return nil
}

func (e *egress) newerGroup(g uint64) bool {
	latest, ok := e.cache.Latest()
	return ok && latest > g
}

// skip resets the stream of group g, if open, and moves cur past g.
func (e *egress) skip(cur *pipeline.CacheCursor[Object], g uint64) {
	if e.sg != nil && e.group == g {
		e.stream.CancelWrite(errorCodeStale)
		e.sg, e.stream = nil, nil
	}
	if cur.Group() == g {
		cur.Skip()
	}
	if e.onSkip != nil {
		e.onSkip(g)
	}
}

func (e *egress) closeGroup() {
	if e.sg != nil {
		_ = e.sg.Close()
		e.sg, e.stream = nil, nil
	}
}
