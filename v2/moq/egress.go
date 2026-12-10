package moq

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/mengelbart/moqtransport"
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

// errorCodeStale resets the stream of a group dropped for its delay budget.
const errorCodeStale = 0x1

// egress writes the objects of a cache to one subscription, one subgroup
// stream per group.
type egress struct {
	cfg   EgressConfig
	cache *Cache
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
	cur := e.cache.Start()
	defer e.closeGroup()
	for {
		o, err := e.cache.Next(ctx, &cur)
		if err != nil {
			return err
		}
		if e.cfg.MaxDelay > 0 && time.Since(o.Arrival) > e.cfg.MaxDelay && e.newerGroup(o.Group) {
			e.skip(&cur, o.Group)
			continue
		}
		if e.sg == nil || o.Group != e.group {
			e.closeGroup()
			if e.sg, e.stream, err = e.conn.openSubgroup(e.pub, o.Group); err != nil {
				return err
			}
			e.group = o.Group
		}
		if e.cfg.MaxDelay > 0 {
			_ = e.stream.SetWriteDeadline(o.Arrival.Add(e.cfg.MaxDelay))
		}
		if _, err = e.sg.WriteObject(o.ID, o.Payload); err != nil {
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				return err
			}
			e.skip(&cur, o.Group)
		}
	}
}

func (e *egress) newerGroup(g uint64) bool {
	latest, ok := e.cache.Latest()
	return ok && latest > g
}

// skip resets the stream of group g, if open, and moves cur past g.
func (e *egress) skip(cur *Cursor, g uint64) {
	if e.sg != nil && e.group == g {
		e.stream.CancelWrite(errorCodeStale)
		e.sg, e.stream = nil, nil
	}
	if cur.Group() == g {
		e.cache.Skip(cur)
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
