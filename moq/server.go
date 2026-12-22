// Package moq is the relay's MoQ adapter, with publisher and subscriber clients,
// built on github.com/mengelbart/moqtransport.
package moq

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mengelbart/moqtransport"
	"github.com/mengelbart/mrtp"
	"github.com/mengelbart/mrtp/pipeline"
	"github.com/mengelbart/mrtp/relay"
	"github.com/quic-go/quic-go"
)

// Protocol is the relay.Session protocol name of MoQ sessions.
const Protocol = "moq"

// ALPN is the TLS application protocol of MoQ over QUIC.
const ALPN = "moq-00"

// ServerConfig configures a Server.
type ServerConfig struct {
	Relay  *relay.Relay
	Cache  pipeline.CacheConfig
	Egress EgressConfig
	// UpstreamTimeout bounds the subscription to a track's publisher,
	// made by the first subscriber. Default 5s.
	UpstreamTimeout time.Duration
	// RateInterval is how often the egress of a subscription reads its
	// connection's pacing rate to state the subscription's demand. Default
	// 100ms.
	RateInterval time.Duration
	// RateFactor scales the pacing rate to the media rate, for the framing
	// overhead. Default 0.95.
	RateFactor float64
	// PacingRate returns a connection's pacing rate in bits per second, or 0
	// if unknown. Without it no rate is signalled.
	PacingRate func(*quic.Conn) uint64
	// AutoSubscribe names the tracks that the server subscribes to as soon
	// as a publisher announces a namespace, so that other protocols see
	// them in the relay without a MoQ subscriber asking first. Failures are
	// ignored.
	AutoSubscribe []string
	// Logger defaults to slog.Default.
	Logger *slog.Logger
}

// Server is the MoQ relay. Publishers announce namespaces, and the first
// subscription to a track of an announced namespace subscribes to the
// publisher. The relay caches the newest groups of the track and serves every
// subscriber from that cache.
type Server struct {
	cfg ServerConfig
	log *slog.Logger

	mu sync.Mutex
	// announced maps a namespace key to the session that announced it.
	announced map[string]*serverSession
	// prefixes maps each session to its announcement subscriptions.
	prefixes map[*serverSession][][]string
	tracks   map[relay.TrackName]*serverTrack
	// local counts the tracks that other protocols publish in the relay, by
	// namespace key. The server announces each namespace with a track.
	local map[string]*localNamespace
}

type localNamespace struct {
	ns     []string
	tracks int
}

// serverTrack is a track the relay subscribed to at its publisher.
type serverTrack struct {
	// ready is closed once the upstream subscription is answered.
	ready chan struct{}
	err   error
	track *relay.Track
	cache *pipeline.Cache[Object]

	// codecReady is closed once a keyframe told the codec of the stream.
	codecReady chan struct{}
	mu         sync.Mutex
	codec      mrtp.Codec
	hasCodec   bool
}

// setCodec records the codec of the stream.
func (t *serverTrack) setCodec(c mrtp.Codec) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.codec = c
	if !t.hasCodec {
		t.hasCodec = true
		close(t.codecReady)
	}
}

// NewServer returns a Server over cfg.Relay.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Relay == nil {
		return nil, errors.New("moq: ServerConfig.Relay is required")
	}
	if cfg.UpstreamTimeout <= 0 {
		cfg.UpstreamTimeout = 5 * time.Second
	}
	if cfg.RateInterval <= 0 {
		cfg.RateInterval = 100 * time.Millisecond
	}
	if cfg.RateFactor <= 0 {
		cfg.RateFactor = 0.95
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	srv := &Server{
		cfg:       cfg,
		log:       log,
		announced: map[string]*serverSession{},
		prefixes:  map[*serverSession][][]string{},
		tracks:    map[relay.TrackName]*serverTrack{},
		local:     map[string]*localNamespace{},
	}
	relay.AddConverter(cfg.Relay, relay.Converter[mrtp.EncodedFrame, Object]{Build: srv.framesToObjects})
	relay.AddConverter(cfg.Relay, relay.Converter[Object, mrtp.EncodedFrame]{Build: srv.objectsToFrames})
	cfg.Relay.OnTrack(srv.onTrack)
	return srv, nil
}

// framesToObjects derives the object cache of a track from its frame cache.
// The cache starts with the codec of the frames.
func (s *Server) framesToObjects(_ int, cur *pipeline.CacheCursor[mrtp.EncodedFrame]) (*pipeline.Graph, *pipeline.Cache[Object], error) {
	v, ok := cur.Format().(mrtp.EncodedVideo)
	if !ok {
		return nil, nil, fmt.Errorf("moq: frame cache has format %v", cur.Format())
	}
	cache := newObjectCache(s.cfg.Cache)
	if err := cache.Negotiate(Objects{Codec: v.Codec, HasCodec: true}); err != nil {
		return nil, nil, err
	}
	pump := pipeline.NewPump[mrtp.EncodedFrame]()
	m := NewFrameToObject()
	g := pipeline.NewGraph()
	if err := errors.Join(g.Attach(cur, pump), g.Connect(pump, m), g.Connect[Object](m, objectSink{cache})); err != nil {
		return nil, nil, err
	}
	return g, cache, nil
}

var errNoCodec = errors.New("moq: codec of the track is not known yet")

// objectsToFrames derives the frame cache of a MoQ-ingested track from its
// object cache. The cache starts with the codec of the objects'
// format, which is known once a keyframe arrived (see WaitFormat). A codec
// change ends the object group's format, so the relay builds a new cache at
// the group of the new codec.
func (s *Server) objectsToFrames(layer int, cur *pipeline.CacheCursor[Object]) (*pipeline.Graph, *pipeline.Cache[mrtp.EncodedFrame], error) {
	of, ok := cur.Format().(Objects)
	if !ok || !of.HasCodec {
		return nil, nil, errNoCodec
	}
	cache := relay.NewFrameCache(s.cfg.Cache, layer)
	if err := cache.Negotiate(mrtp.EncodedVideo{Codec: of.Codec}); err != nil {
		return nil, nil, err
	}
	pump := pipeline.NewPump[Object]()
	m := NewObjectToFrame(of.Codec)
	g := pipeline.NewGraph()
	if err := errors.Join(g.Attach(cur, pump), g.Connect(pump, m), g.Connect[mrtp.EncodedFrame](m, cache)); err != nil {
		return nil, nil, err
	}
	return g, cache, nil
}

// WaitFormat returns the format of the frames of a track that the server
// ingested from a MoQ publisher, once a keyframe told its codec. Other
// protocols call it before subscribing to the track's frames.
func (s *Server) WaitFormat(ctx context.Context, name relay.TrackName) (mrtp.EncodedVideo, error) {
	s.mu.Lock()
	t := s.tracks[name]
	s.mu.Unlock()
	if t == nil {
		return mrtp.EncodedVideo{}, errNoTrack
	}
	select {
	case <-t.ready:
	case <-ctx.Done():
		return mrtp.EncodedVideo{}, context.Cause(ctx)
	}
	if t.err != nil {
		return mrtp.EncodedVideo{}, t.err
	}
	select {
	case <-t.codecReady:
	case <-t.track.Done():
		return mrtp.EncodedVideo{}, relay.ErrUnpublished
	case <-ctx.Done():
		return mrtp.EncodedVideo{}, context.Cause(ctx)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return mrtp.EncodedVideo{Codec: t.codec}, nil
}

// onTrack announces the namespace of a track that another protocol published
// to the sessions that subscribed to it, and unannounces it with its last
// track.
func (s *Server) onTrack(t *relay.Track, published bool) {
	if t.Publisher().Protocol() == Protocol || t.Name().Namespace == "" {
		return
	}
	ns := strings.Split(t.Name().Namespace, "/")
	key := nsKey(ns)
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.local[key]
	if published {
		if l == nil {
			l = &localNamespace{ns: ns}
			s.local[key] = l
			s.forwardLocked(ns, true)
		}
		l.tracks++
		return
	}
	if l == nil {
		return
	}
	if l.tracks--; l.tracks == 0 {
		delete(s.local, key)
		s.forwardLocked(ns, false)
	}
}

// Serve accepts connections from l until ctx ends or l fails, serving each on
// its own goroutine.
func (s *Server) Serve(ctx context.Context, l *quic.Listener) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		qc, err := l.Accept(ctx)
		if err != nil {
			return err
		}
		wg.Go(func() {
			if err := s.ServeConn(qc); err != nil {
				s.log.Info("moq session ended", "remote", qc.RemoteAddr(), "err", err)
			}
		})
	}
}

// ServeConn runs a MoQ session on qc until the connection or the relay
// session ends, and returns the cause.
func (s *Server) ServeConn(qc *quic.Conn) error {
	rs, err := s.cfg.Relay.NewSession(Protocol)
	if err != nil {
		_ = qc.CloseWithError(0, err.Error())
		return err
	}
	ss := &serverSession{
		server: s,
		rs:     rs,
		conn:   newConn(qc, moqtransport.PerspectiveServer),
		log:    s.log.With("session", rs.ID()),
	}
	ss.ms = &moqtransport.Session{
		InitialMaxRequestID: 100,
		Handler:             moqtransport.HandlerFunc(ss.handle),
		SubscribeHandler:    moqtransport.SubscribeHandlerFunc(ss.handleSubscribe),
	}
	if err := ss.ms.Run(ss.conn); err != nil {
		_ = qc.CloseWithError(quic.ApplicationErrorCode(moqtransport.ErrorCodeInternal), "setup failed")
		_ = rs.Close(err)
		return err
	}
	if err := rs.OnClose(func() error {
		s.removeSession(ss)
		return ss.ms.Close()
	}); err != nil {
		_ = ss.ms.Close()
		return rs.Err()
	}
	select {
	case <-qc.Context().Done():
		_ = rs.Close(context.Cause(qc.Context()))
	case <-rs.Context().Done():
	}
	<-rs.Done()
	return rs.Err()
}

func (s *Server) removeSession(ss *serverSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.prefixes, ss)
	var gone [][]string
	for key, a := range s.announced {
		if a == ss {
			delete(s.announced, key)
			gone = append(gone, splitKey(key))
		}
	}
	for _, ns := range gone {
		s.forwardLocked(ns, false)
	}
}

// forwardLocked sends ANNOUNCE (or UNANNOUNCE) for ns to the sessions with a
// matching announcement subscription.
func (s *Server) forwardLocked(ns []string, announce bool) {
	for sub, prefixes := range s.prefixes {
		if s.announced[nsKey(ns)] == sub {
			continue
		}
		if !slices.ContainsFunc(prefixes, func(p []string) bool { return hasPrefix(ns, p) }) {
			continue
		}
		go func() {
			ctx, cancel := context.WithTimeout(sub.rs.Context(), s.cfg.UpstreamTimeout)
			defer cancel()
			var err error
			if announce {
				err = sub.ms.Announce(ctx, ns)
			} else {
				err = unannounce(ctx, sub.ms, ns)
			}
			if err != nil {
				sub.log.Debug("forwarding announcement failed", "namespace", ns, "announce", announce, "err", err)
			}
		}()
	}
}

// unannounce sends UNANNOUNCE for ns. moqtransport v0.5.0 returns its
// unknown-namespace error for an announced namespace after forgetting it, and
// sends the message only on the next call.
func unannounce(ctx context.Context, ms *moqtransport.Session, ns []string) error {
	err := ms.Unannounce(ctx, ns)
	if err != nil && err.Error() == "unknown announcement namespace" {
		err = ms.Unannounce(ctx, ns)
	}
	return err
}

// track returns the relay's track for name, subscribing to its publisher on
// first use. It blocks until the publisher answers.
func (s *Server) track(ctx context.Context, ns []string, name string) (*serverTrack, error) {
	tn := relay.TrackName{Namespace: strings.Join(ns, "/"), Name: name}
	s.mu.Lock()
	t, ok := s.tracks[tn]
	if !ok {
		pub := s.announced[nsKey(ns)]
		if pub == nil {
			s.mu.Unlock()
			return nil, errNoTrack
		}
		t = &serverTrack{ready: make(chan struct{}), codecReady: make(chan struct{})}
		s.tracks[tn] = t
		go s.subscribeUpstream(pub, tn, ns, t)
	}
	s.mu.Unlock()
	select {
	case <-t.ready:
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
	if t.err != nil {
		return nil, t.err
	}
	return t, nil
}

var errNoTrack = errors.New("moq: no such track")

// subscribeUpstream subscribes to tn at its publisher and feeds the track's
// cache until the upstream subscription or the publisher's session ends.
func (s *Server) subscribeUpstream(pub *serverSession, tn relay.TrackName, ns []string, t *serverTrack) {
	fail := func(err error) {
		s.mu.Lock()
		delete(s.tracks, tn)
		s.mu.Unlock()
		t.err = err
		close(t.ready)
	}
	ctx, cancel := context.WithTimeout(pub.rs.Context(), s.cfg.UpstreamTimeout)
	rt, err := pub.ms.Subscribe(ctx, ns, tn.Name)
	cancel()
	if err != nil {
		fail(fmt.Errorf("moq: upstream subscribe: %w", err))
		return
	}
	track, err := pub.rs.Publish(relay.TrackInfo{Name: tn})
	if err != nil {
		_ = rt.Close()
		fail(err)
		return
	}
	t.track = track
	t.cache = newObjectCache(s.cfg.Cache)
	if err := relay.SetCache(track, 0, t.cache); err != nil {
		track.Unpublish()
		_ = rt.Close()
		fail(err)
		return
	}
	close(t.ready)

	pub.log.Info("track published", "track", tn)
	ctx, cancel = context.WithCancel(pub.rs.Context())
	go func() {
		<-track.Done()
		cancel()
	}()
	err = ingest(ctx, rt, t.cache, pub.rs.Touch, t.setCodec)
	cancel()
	track.Unpublish()
	_ = t.cache.Close()
	_ = rt.Close()
	s.mu.Lock()
	if s.tracks[tn] == t {
		delete(s.tracks, tn)
	}
	s.mu.Unlock()
	pub.log.Info("track unpublished", "track", tn, "err", err)
}

// ingest appends the objects of rt to c until ctx or the subscription ends.
// touch is called at most once a second while objects arrive. A keyframe that
// carries another codec than the cache's format negotiates the cache with it
// before its group is stored, and is reported to onCodec.
func ingest(ctx context.Context, rt *moqtransport.RemoteTrack, c *pipeline.Cache[Object], touch func(), onCodec func(mrtp.Codec)) error {
	var touched time.Time
	var format Objects
	for {
		o, err := rt.ReadObject(ctx)
		if o != nil {
			if h, perr := parseFrame(o.Payload); perr == nil && h.hasCodec && (!format.HasCodec || h.codec != format.Codec) {
				format = Objects{Codec: h.codec, HasCodec: true}
				_ = c.Negotiate(format)
				onCodec(h.codec)
			}
			appendObject(c, o.GroupID, o.ObjectID, o.Payload)
		}
		if err != nil {
			return err
		}
		if now := time.Now(); now.Sub(touched) > time.Second {
			touched = now
			touch()
		}
	}
}

// serverSession is one MoQ session of the relay.
type serverSession struct {
	server *Server
	rs     *relay.Session
	ms     *moqtransport.Session
	conn   *conn
	log    *slog.Logger
}

func (ss *serverSession) handle(w moqtransport.ResponseWriter, m *moqtransport.Message) {
	ss.rs.Touch()
	s := ss.server
	switch m.Method {
	case moqtransport.MessageAnnounce:
		key := nsKey(m.Namespace)
		s.mu.Lock()
		if other := s.announced[key]; other != nil && other != ss {
			s.mu.Unlock()
			_ = w.Reject(moqtransport.ErrorCodeAnnouncementInternal, "namespace is announced by another session")
			return
		}
		s.announced[key] = ss
		s.forwardLocked(m.Namespace, true)
		s.mu.Unlock()
		_ = w.Accept()
		ss.log.Info("namespace announced", "namespace", m.Namespace)
		ns := slices.Clone(m.Namespace)
		for _, name := range s.cfg.AutoSubscribe {
			go func() {
				ctx, cancel := context.WithTimeout(ss.rs.Context(), s.cfg.UpstreamTimeout)
				defer cancel()
				if _, err := s.track(ctx, ns, name); err != nil {
					ss.log.Debug("auto subscribe failed", "namespace", ns, "track", name, "err", err)
				}
			}()
		}
	case moqtransport.MessageUnannounce, moqtransport.MessageAnnounceCancel:
		key := nsKey(m.Namespace)
		s.mu.Lock()
		if s.announced[key] == ss {
			delete(s.announced, key)
			s.forwardLocked(m.Namespace, false)
		}
		s.mu.Unlock()
	case moqtransport.MessageSubscribeAnnounces:
		s.mu.Lock()
		s.prefixes[ss] = append(s.prefixes[ss], slices.Clone(m.Namespace))
		var matching [][]string
		for key, a := range s.announced {
			if ns := splitKey(key); a != ss && hasPrefix(ns, m.Namespace) {
				matching = append(matching, ns)
			}
		}
		for _, l := range s.local {
			if hasPrefix(l.ns, m.Namespace) {
				matching = append(matching, l.ns)
			}
		}
		s.mu.Unlock()
		_ = w.Accept()
		for _, ns := range matching {
			go func() {
				ctx, cancel := context.WithTimeout(ss.rs.Context(), s.cfg.UpstreamTimeout)
				defer cancel()
				if err := ss.ms.Announce(ctx, ns); err != nil {
					ss.log.Debug("forwarding announcement failed", "namespace", ns, "err", err)
				}
			}()
		}
	case moqtransport.MessageUnsubscribeAnnounces:
		s.mu.Lock()
		s.prefixes[ss] = slices.DeleteFunc(s.prefixes[ss], func(p []string) bool { return slices.Equal(p, m.Namespace) })
		s.mu.Unlock()
	default:
		if w != nil {
			_ = w.Reject(moqtransport.ErrorCodeInternal, "not supported")
		}
	}
}

// lookup returns the relay's track for name. A track published by another
// protocol is served from the relay, any other one is subscribed to at its
// MoQ publisher on first use.
func (s *Server) lookup(ctx context.Context, ns []string, name string) (*relay.Track, error) {
	tn := relay.TrackName{Namespace: strings.Join(ns, "/"), Name: name}
	if t := s.cfg.Relay.Track(tn); t != nil && t.Publisher().Protocol() != Protocol {
		return t, nil
	}
	t, err := s.track(ctx, ns, name)
	if err != nil {
		return nil, err
	}
	return t.track, nil
}

// handleSubscribe runs on the session's control stream goroutine, so it
// blocks the session's control messages until the publisher answers the
// upstream subscription of a new track.
func (ss *serverSession) handleSubscribe(w *moqtransport.SubscribeResponseWriter, m *moqtransport.SubscribeMessage) {
	ss.rs.Touch()
	s := ss.server
	track, err := s.lookup(ss.rs.Context(), m.Namespace, m.Track)
	if err != nil {
		_ = w.Reject(subscribeErrorCode(err), err.Error())
		return
	}
	tn := track.Name()
	ready := make(chan struct{})
	var sub *relay.Subscription
	sub, err = relay.Subscribe(track, 0, func(cur *pipeline.CacheCursor[Object]) (*pipeline.Graph, error) {
		e := &egress{
			cfg:   s.cfg.Egress,
			conn:  ss.conn,
			pub:   w,
			ready: ready,
			// ready is closed after sub is set.
			demand:      func() { sub.SetDemand(0, ss.pacingRate()) },
			demandEvery: s.cfg.RateInterval,
			onSkip: func(g uint64) {
				ss.log.Debug("group dropped", "track", tn, "group", g)
			},
		}
		g := pipeline.NewGraph()
		if err := g.Attach(cur, e); err != nil {
			return nil, err
		}
		return g, nil
	})
	if err != nil {
		_ = w.Reject(subscribeErrorCode(err), err.Error())
		return
	}
	if err := w.Accept(); err != nil {
		sub.Close()
		return
	}
	close(ready)
	ss.log.Info("subscribed", "track", tn)
	go func() {
		select {
		case <-sub.Done():
		case <-ss.rs.Context().Done():
			sub.Close()
			return
		}
		err := sub.Err()
		switch {
		case errors.Is(err, moqtransport.ErrUnsusbcribed), ss.rs.Err() != nil:
		case err == nil:
			_ = w.CloseWithError(moqtransport.ErrorCodeSubscribeDoneTrackEnded, "track ended")
		default:
			_ = w.CloseWithError(moqtransport.ErrorCodeSubscribeDoneInternal, err.Error())
		}
		ss.log.Info("subscription ended", "track", tn, "err", err)
	}()
}

// pacingRate is the connection's pacing rate scaled by the server's RateFactor,
// 0 while it is unknown.
func (ss *serverSession) pacingRate() int {
	if ss.server.cfg.PacingRate == nil {
		return 0
	}
	return int(float64(ss.server.cfg.PacingRate(ss.conn.qc)) * ss.server.cfg.RateFactor)
}

func subscribeErrorCode(err error) uint64 {
	if errors.Is(err, errNoTrack) || errors.Is(err, relay.ErrNoCache) || errors.Is(err, relay.ErrUnpublished) {
		return moqtransport.ErrorCodeSubscribeTrackDoesNotExist
	}
	return moqtransport.ErrorCodeSubscribeInternal
}

// nsKey is the map key of a namespace tuple. Relay track names join the
// tuple with "/" instead.
func nsKey(ns []string) string { return strings.Join(ns, "\x00") }

func splitKey(key string) []string { return strings.Split(key, "\x00") }

func hasPrefix(ns, prefix []string) bool {
	return len(ns) >= len(prefix) && slices.Equal(ns[:len(prefix)], prefix)
}
