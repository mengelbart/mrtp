package moq

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/mengelbart/moqtransport"
	"github.com/mengelbart/mrtp"
	"github.com/mengelbart/mrtp/pipeline"
	"github.com/quic-go/quic-go"
)

// PublisherConfig configures a Publisher.
type PublisherConfig struct {
	Cache  pipeline.CacheConfig
	Egress EgressConfig
	// RateInterval is how often a TrackSink reads the connection's pacing
	// rate and sends it upstream as a TargetBitrate. Default 100ms.
	RateInterval time.Duration
	// RateFactor scales the pacing rate to the media rate, for the
	// framing overhead. Default 0.95.
	RateFactor float64
	// PacingRate returns the connection's pacing rate in bits per second, or
	// 0 if unknown. Without it no rate is signalled.
	PacingRate func(*quic.Conn) uint64
}

// Publisher is a MoQ client session that announces one namespace and
// serves its tracks to subscribers, usually a relay.
type Publisher struct {
	cfg       PublisherConfig
	qc        *quic.Conn
	conn      *conn
	ms        *moqtransport.Session
	namespace []string

	ctx    context.Context
	cancel context.CancelCauseFunc
	wg     sync.WaitGroup

	mu     sync.Mutex
	tracks map[string]*TrackSink
}

// NewPublisher runs a MoQ client session on qc for the tracks of namespace.
// Announce makes them available, so create the tracks before it.
func NewPublisher(ctx context.Context, qc *quic.Conn, namespace []string, cfg PublisherConfig) (*Publisher, error) {
	if cfg.RateInterval <= 0 {
		cfg.RateInterval = 100 * time.Millisecond
	}
	if cfg.RateFactor <= 0 {
		cfg.RateFactor = 0.95
	}
	p := &Publisher{
		cfg:       cfg,
		qc:        qc,
		conn:      newConn(qc, moqtransport.PerspectiveClient),
		namespace: namespace,
		tracks:    map[string]*TrackSink{},
	}
	p.ctx, p.cancel = context.WithCancelCause(qc.Context())
	p.ms = &moqtransport.Session{
		InitialMaxRequestID: 100,
		Handler:             moqtransport.HandlerFunc(rejectAll),
		SubscribeHandler:    moqtransport.SubscribeHandlerFunc(p.handleSubscribe),
	}
	if err := p.ms.Run(p.conn); err != nil {
		_ = qc.CloseWithError(0, "")
		return nil, err
	}
	return p, nil
}

// Announce announces the namespace to the peer. A relay that subscribes to
// tracks on announcement finds the tracks created before.
func (p *Publisher) Announce(ctx context.Context) error {
	if err := p.ms.Announce(ctx, p.namespace); err != nil {
		_ = p.Close()
		return err
	}
	return nil
}

func rejectAll(w moqtransport.ResponseWriter, _ *moqtransport.Message) {
	if w != nil {
		_ = w.Reject(moqtransport.ErrorCodeInternal, "not supported")
	}
}

// Track returns the sink that publishes the track called name. It is
// subscribable until the sink ends its stream.
func (p *Publisher) Track(name string) (*TrackSink, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tracks[name] != nil {
		return nil, errors.New("moq: track already exists")
	}
	cache := newObjectCache(p.cfg.Cache)
	m := NewFrameToObject()
	_ = m.Connect(objectSink{cache})
	t := &TrackSink{pub: p, name: name, cache: cache, mapper: m}
	p.tracks[name] = t
	return t, nil
}

func (p *Publisher) removeTrack(t *TrackSink) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tracks[t.name] == t {
		delete(p.tracks, t.name)
	}
}

// targetRate is the pacing rate split over the open tracks, scaled by
// RateFactor, or 0 while it is unknown.
func (p *Publisher) targetRate() int {
	p.mu.Lock()
	n := len(p.tracks)
	p.mu.Unlock()
	var rate uint64
	if p.cfg.PacingRate != nil {
		rate = p.cfg.PacingRate(p.qc)
	}
	if rate == 0 || n == 0 {
		return 0
	}
	return int(float64(rate) * p.cfg.RateFactor / float64(n))
}

func (p *Publisher) handleSubscribe(w *moqtransport.SubscribeResponseWriter, m *moqtransport.SubscribeMessage) {
	p.mu.Lock()
	t := p.tracks[m.Track]
	p.mu.Unlock()
	if !slices.Equal(m.Namespace, p.namespace) || t == nil {
		_ = w.Reject(moqtransport.ErrorCodeSubscribeTrackDoesNotExist, "no such track")
		return
	}
	if err := w.Accept(); err != nil {
		return
	}
	p.wg.Go(func() {
		if err := p.serve(w, t); err == nil {
			_ = w.CloseWithError(moqtransport.ErrorCodeSubscribeDoneTrackEnded, "track ended")
		}
	})
}

// serve runs a graph that writes the cache of t to w until the subscription
// ends.
func (p *Publisher) serve(w *moqtransport.SubscribeResponseWriter, t *TrackSink) error {
	e := &egress{cfg: p.cfg.Egress, conn: p.conn, pub: w}
	g := pipeline.NewGraph()
	if err := g.Attach(t.cache.Cursor(), e); err != nil {
		return err
	}
	defer func() { _ = g.Close() }()
	return g.Run(p.ctx)
}

// Close ends the session and waits for its subscriptions.
func (p *Publisher) Close() error {
	p.cancel(errors.New("moq: publisher closed"))
	err := p.ms.Close()
	p.wg.Wait()
	return err
}

// TrackSink is a pipeline sink of encoded frames, publishing each frame as
// one object. A keyframe starts a new group. It sends TargetBitrate upstream
// from the connection's pacing rate.
type TrackSink struct {
	pub    *Publisher
	name   string
	cache  *pipeline.Cache[Object]
	mapper *FrameToObject

	mu     sync.Mutex
	ups    []mrtp.Controllable
	polled time.Time
}

// LinkControl implements mrtp.ControlLinker.
func (t *TrackSink) LinkControl(up mrtp.Controllable) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ups = append(t.ups, up)
}

// Negotiate implements mrtp.Sink. It takes any encoded video.
func (t *TrackSink) Negotiate(f mrtp.Format) error {
	return t.mapper.Negotiate(f)
}

// Write implements mrtp.Sink.
func (t *TrackSink) Write(p mrtp.Packet[mrtp.EncodedFrame]) error {
	now := time.Now()
	t.mu.Lock()
	var ups []mrtp.Controllable
	if now.Sub(t.polled) >= t.pub.cfg.RateInterval {
		t.polled = now
		ups = t.ups
	}
	t.mu.Unlock()

	err := t.mapper.Write(p)
	if len(ups) > 0 {
		if rate := t.pub.targetRate(); rate > 0 {
			_ = mrtp.ControlAll(ups, mrtp.TargetBitrate{Bps: rate})
		}
	}
	return err
}

// EndOfStream implements mrtp.Sink. Subscribers get the rest of the cache,
// then SUBSCRIBE_DONE.
func (t *TrackSink) EndOfStream() error {
	_ = t.mapper.EndOfStream()
	t.pub.removeTrack(t)
	return nil
}

// Close implements mrtp.Element.
func (t *TrackSink) Close() error {
	return t.EndOfStream()
}

var (
	_ mrtp.Sink[mrtp.EncodedFrame] = (*TrackSink)(nil)
	_ mrtp.ControlLinker           = (*TrackSink)(nil)
)
