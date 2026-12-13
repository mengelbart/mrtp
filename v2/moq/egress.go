package moq

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/mengelbart/moqtransport"
	"github.com/mengelbart/mrtp/v2"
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

// Object is one MoQ object of a track.
type Object struct {
	ID      uint64
	Payload []byte
	// Group is the group of the object, set by the cache that holds it.
	Group uint64
}

// Objects is the format of the objects in a track cache. Codec is the codec
// that the frames in the objects carry, once known.
type Objects struct {
	Codec    mrtp.Codec
	HasCodec bool
}

func (o Objects) String() string {
	if !o.HasCodec {
		return "moq objects"
	}
	return fmt.Sprintf("moq objects %v", o.Codec)
}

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

// egress is a pipeline element that writes the objects of a cache cursor to
// one subscription, one subgroup stream per group.
type egress struct {
	cfg  EgressConfig
	conn *conn
	pub  moqtransport.Publisher
	// onSkip is called for each group cut short by the delay budget.
	onSkip func(group uint64)
	// ready, if set, delays the first write until it is closed.
	ready <-chan struct{}
	// demand, if set, states the subscription's demand. The egress calls it
	// after each object, at most every demandEvery.
	demand      func()
	demandEvery time.Duration
	polled      time.Time

	cur    *pipeline.CacheCursor[Object]
	sg     *moqtransport.Subgroup
	stream *quic.SendStream
	group  uint64
}

// Attach implements mrtp.Consumer. It takes a cache cursor, to skip groups.
func (e *egress) Attach(p mrtp.Puller[Object]) error {
	cur, ok := p.(*pipeline.CacheCursor[Object])
	if !ok {
		return errors.New("moq: egress reads a cache cursor")
	}
	e.cur = cur
	return nil
}

// Run implements mrtp.Driver. It serves the subscription until ctx ends, the
// cache closes, or the subscription fails. It returns nil once the cache
// ended and everything in it was served.
func (e *egress) Run(ctx context.Context) error {
	if e.cur == nil {
		return errors.New("moq: egress runs with its input attached")
	}
	defer e.closeGroup()
	if e.ready != nil {
		select {
		case <-e.ready:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
	// A subscriber with no group to start at asks the publisher for a keyframe.
	if _, ok := e.cur.Latest(); !ok {
		_ = e.cur.Control(mrtp.KeyFrameRequest{})
	}
	for {
		p, ent, err := e.cur.Next(ctx)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		err = e.write(p.Value(), ent)
		p.Release()
		if err != nil {
			return err
		}
		e.pollDemand()
	}
}

func (e *egress) pollDemand() {
	if e.demand == nil {
		return
	}
	if now := time.Now(); now.Sub(e.polled) >= e.demandEvery {
		e.polled = now
		e.demand()
	}
}

// Close implements mrtp.Element.
func (e *egress) Close() error {
	e.closeGroup()
	return nil
}

// write serves one object, or cuts its group short.
func (e *egress) write(o *Object, ent pipeline.CacheEntry) error {
	var err error
	if e.cfg.MaxDelay > 0 && time.Since(ent.Arrival) > e.cfg.MaxDelay && e.newerGroup(ent.Group) {
		e.skip(ent.Group)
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
		e.skip(ent.Group)
	}
	return nil
}

func (e *egress) newerGroup(g uint64) bool {
	latest, ok := e.cur.Latest()
	return ok && latest > g
}

// skip resets the stream of group g, if open, and moves the cursor past g.
func (e *egress) skip(g uint64) {
	if e.sg != nil && e.group == g {
		e.stream.CancelWrite(errorCodeStale)
		e.sg, e.stream = nil, nil
	}
	if e.cur.Group() == g {
		e.cur.Skip()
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

var (
	_ mrtp.Consumer[Object] = (*egress)(nil)
	_ mrtp.Driver           = (*egress)(nil)
)
