package moq

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/mengelbart/moqtransport"
	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/mrtp/v2/pipeline"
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
	return &TrackSource{
		rt:          rt,
		VideoFormat: mrtp.EncodedVideo{Codec: mrtp.Fake},
		pool: pipeline.NewPool(
			func() *mrtp.EncodedFrame { return &mrtp.EncodedFrame{} },
			func(f *mrtp.EncodedFrame) { *f = mrtp.EncodedFrame{Data: f.Data[:0]} },
		),
	}, nil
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
type TrackSource struct {
	rt   *moqtransport.RemoteTrack
	pool *pipeline.Pool[mrtp.EncodedFrame]
	down mrtp.Sink[mrtp.EncodedFrame]

	// VideoFormat is what the source reports as its format, since the
	// wire carries no codec. Subscribe sets the fake codec.
	VideoFormat mrtp.EncodedVideo
	// OnFrame, if set, is called for every received object.
	OnFrame func(FrameInfo)
}

// Format implements mrtp.Source.
func (t *TrackSource) Format() mrtp.Format {
	return t.VideoFormat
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
		received := time.Now()
		h, err := parseFrame(o.Payload)
		if err != nil {
			return err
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
		if drop {
			continue
		}
		p := t.pool.Get()
		f := p.Value()
		f.Data = append(f.Data, h.data...)
		f.PTS = h.pts
		f.Duration = h.duration
		f.Keyframe = h.keyframe
		if h.config != nil {
			f.Config = &mrtp.VideoConfig{
				Width:    h.config.Width,
				Height:   h.config.Height,
				InitData: slices.Clone(h.config.InitData),
			}
		}
		f.Group, f.Object = o.GroupID, o.ObjectID
		f.Ingress = received
		if err := t.down.Write(p); err != nil {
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
