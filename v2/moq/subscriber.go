package moq

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/mengelbart/moqtransport"
	"github.com/mengelbart/mrtp/v2"
	"github.com/quic-go/quic-go"
)

// Subscriber is a MoQ client session that subscribes to tracks, usually at a
// relay.
type Subscriber struct {
	ms *moqtransport.Session

	mu        sync.Mutex
	announced [][]string
	changed   chan struct{}
}

// NewSubscriber runs a MoQ client session on qc.
func NewSubscriber(qc *quic.Conn) (*Subscriber, error) {
	s := &Subscriber{changed: make(chan struct{})}
	s.ms = &moqtransport.Session{
		InitialMaxRequestID: 100,
		Handler:             moqtransport.HandlerFunc(s.handle),
	}
	if err := s.ms.Run(newConn(qc, moqtransport.PerspectiveClient)); err != nil {
		_ = qc.CloseWithError(0, "")
		return nil, err
	}
	return s, nil
}

func (s *Subscriber) handle(w moqtransport.ResponseWriter, m *moqtransport.Message) {
	switch m.Method {
	case moqtransport.MessageAnnounce:
		_ = w.Accept()
		s.mu.Lock()
		s.announced = append(s.announced, slices.Clone(m.Namespace))
		close(s.changed)
		s.changed = make(chan struct{})
		s.mu.Unlock()
	case moqtransport.MessageUnannounce:
		s.mu.Lock()
		s.announced = slices.DeleteFunc(s.announced, func(ns []string) bool { return slices.Equal(ns, m.Namespace) })
		s.mu.Unlock()
	default:
		rejectAll(w, m)
	}
}

// SubscribeAnnouncements subscribes to the announcements under prefix.
func (s *Subscriber) SubscribeAnnouncements(ctx context.Context, prefix []string) error {
	return s.ms.SubscribeAnnouncements(ctx, prefix)
}

// IsAnnounced reports whether namespace is currently announced.
func (s *Subscriber) IsAnnounced(namespace []string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.ContainsFunc(s.announced, func(ns []string) bool { return slices.Equal(ns, namespace) })
}

// WaitAnnounced subscribes to the announcements under namespace's prefix and
// waits until namespace is announced.
func (s *Subscriber) WaitAnnounced(ctx context.Context, namespace []string) error {
	if err := s.ms.SubscribeAnnouncements(ctx, namespace); err != nil {
		return err
	}
	for {
		s.mu.Lock()
		ok := slices.ContainsFunc(s.announced, func(ns []string) bool { return slices.Equal(ns, namespace) })
		changed := s.changed
		s.mu.Unlock()
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-changed:
		}
	}
}

// Subscribe subscribes to a track and returns its frames as a pipeline
// source.
func (s *Subscriber) Subscribe(ctx context.Context, namespace []string, name string) (*TrackSource, error) {
	rt, err := s.ms.Subscribe(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	return &TrackSource{rt: rt}, nil
}

// Close ends the session.
func (s *Subscriber) Close() error {
	return s.ms.Close()
}

// FrameInfo describes one received object, for measurements.
type FrameInfo struct {
	Group, Object uint64
	Size          int
	Keyframe      bool
	PTS           time.Duration
	Sent          time.Time
	Received      time.Time
	// Dropped is set for an object of a group that was already left or is
	// missing objects, which the source does not pass on.
	Dropped bool
}

// TrackSource is a pipeline source of the frames of one subscribed track. It
// passes on the objects of the newest group only, in order, and drops a
// group from its first missing object.
//
// The codec comes from the keyframes of the stream. Call WaitFormat before
// the source is wired into a graph, so that its format is known. A keyframe
// with another codec later renegotiates the downstream sink.
type TrackSource struct {
	rt   *moqtransport.RemoteTrack
	down mrtp.Sink[mrtp.EncodedFrame]

	format *mrtp.EncodedVideo
	// told is the format that the downstream sink was negotiated with.
	told *mrtp.EncodedVideo
	// pending are the objects WaitFormat read, which Run handles first.
	pending []*moqtransport.Object

	// OnFrame, if set, is called for every received object.
	OnFrame func(FrameInfo)
}

// WaitFormat reads objects until a keyframe tells the codec of the stream, and
// returns it. Run handles those objects afterwards.
func (t *TrackSource) WaitFormat(ctx context.Context) (mrtp.EncodedVideo, error) {
	for t.format == nil {
		o, err := t.rt.ReadObject(ctx)
		if o == nil {
			if err == nil {
				err = errors.New("moq: track ended before its codec was known")
			}
			return mrtp.EncodedVideo{}, err
		}
		t.pending = append(t.pending, o)
		if h, err := parseFrame(o.Payload); err == nil && h.hasCodec {
			t.format = &mrtp.EncodedVideo{Codec: h.codec}
		}
	}
	return *t.format, nil
}

// Format implements mrtp.Source. It is nil until the codec is known.
func (t *TrackSource) Format() mrtp.Format {
	if t.format == nil {
		return nil
	}
	f := *t.format
	t.told = &f
	return f
}

// Connect implements mrtp.Source.
func (t *TrackSource) Connect(down mrtp.Sink[mrtp.EncodedFrame]) error {
	if t.down != nil {
		return errors.New("moq: track source is already connected")
	}
	t.down = down
	return nil
}

// Run implements mrtp.Driver. It ends the stream when the publisher ends the
// subscription.
func (t *TrackSource) Run(ctx context.Context) error {
	if t.down == nil {
		return errors.New("moq: track source runs with its output wired")
	}
	var (
		group   uint64
		next    uint64
		started bool
		broken  bool
	)
	handle := func(o *moqtransport.Object, received time.Time) error {
		h, err := parseFrame(o.Payload)
		if err != nil {
			return err
		}
		if h.hasCodec && (t.format == nil || h.codec != t.format.Codec) {
			t.format = &mrtp.EncodedVideo{Codec: h.codec}
		}
		drop := true
		if !started || o.GroupID >= group {
			if !started || o.GroupID > group {
				started, group, next, broken = true, o.GroupID, 0, false
			}
			if o.ObjectID != next {
				broken = true
			}
			next = o.ObjectID + 1
			drop = broken
		}
		if t.OnFrame != nil {
			t.OnFrame(FrameInfo{
				Group:    o.GroupID,
				Object:   o.ObjectID,
				Size:     len(h.data),
				Keyframe: h.keyframe,
				PTS:      h.pts,
				Sent:     h.sent,
				Received: received,
				Dropped:  drop,
			})
		}
		if drop || t.format == nil {
			return nil
		}
		if t.told == nil || *t.told != *t.format {
			f := *t.format
			if err := t.down.Negotiate(f); err != nil {
				return err
			}
			t.told = &f
		}
		p := framePool.Get()
		fillFrame(p.Value(), h, o.GroupID, o.ObjectID, received)
		return t.down.Write(p)
	}
	for _, o := range t.pending {
		if err := handle(o, time.Now()); err != nil {
			return err
		}
	}
	t.pending = nil
	for {
		// After SUBSCRIBE_DONE, ReadObject returns the buffered objects
		// with a non-nil error, then nil with the cause.
		o, err := t.rt.ReadObject(ctx)
		if o == nil {
			if _, ok := errors.AsType[*moqtransport.ErrSubscribeDone](err); ok {
				return t.down.EndOfStream()
			}
			return err
		}
		if err := handle(o, time.Now()); err != nil {
			return err
		}
	}
}

// Close implements mrtp.Element. It unsubscribes.
func (t *TrackSource) Close() error {
	return t.rt.Close()
}

var (
	_ mrtp.Source[mrtp.EncodedFrame] = (*TrackSource)(nil)
	_ mrtp.Driver                    = (*TrackSource)(nil)
)
