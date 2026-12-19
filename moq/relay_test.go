package moq_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mengelbart/mrtp"
	"github.com/mengelbart/mrtp/element/fake"
	"github.com/mengelbart/mrtp/element/mediafile"
	"github.com/mengelbart/mrtp/moq"
	"github.com/mengelbart/mrtp/pipeline"
	"github.com/mengelbart/mrtp/relay"
	"github.com/mengelbart/netsim"
	"github.com/mengelbart/netsim/delay"
	"github.com/mengelbart/netsim/ratelimit"
	"github.com/mengelbart/syncodec"
	"github.com/quic-go/quic-go"
)

func tlsConfigs(t *testing.T) (server, client *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"relay"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	return &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{moq.ALPN}},
		&tls.Config{InsecureSkipVerify: true, NextProtos: []string{moq.ALPN}}
}

// link is one simulated network between a client and the relay.
type link struct {
	net   *netsim.Net
	relay net.PacketConn
	addr  net.Addr
	next  byte
}

// newLink connects a relay address to client addresses through a path with
// the given rate (0 for unlimited) and one-way delay.
func newLink(t *testing.T, rate float64, oneWay time.Duration) *link {
	t.Helper()
	path := func() []netsim.Node {
		var nodes []netsim.Node
		if rate > 0 {
			nodes = append(nodes, netsim.NewQueueNode(ratelimit.NewQueue(rate, 1500, 30_000, false)))
		}
		return append(nodes, netsim.NewQueueNode(delay.NewQueue(oneWay)))
	}
	n := netsim.NewNet(path(), path())
	t.Cleanup(func() { _ = n.Close() })
	pc, err := n.NIC(netsim.RightLocation, netip.MustParseAddr("10.0.0.1")).ListenPacket("udp", "10.0.0.1:4443")
	if err != nil {
		t.Fatal(err)
	}
	return &link{net: n, relay: pc, addr: pc.LocalAddr(), next: 2}
}

func (l *link) dial(t *testing.T, tlsConf *tls.Config, conf *quic.Config) *quic.Conn {
	t.Helper()
	addr := netip.AddrFrom4([4]byte{10, 0, 0, l.next})
	l.next++
	pc, err := l.net.NIC(netsim.LeftLocation, addr).ListenPacket("udp", netip.AddrPortFrom(addr, 5000).String())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	qc, err := quic.Dial(ctx, pc, l.addr, tlsConf, conf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = qc.CloseWithError(0, "") })
	return qc
}

// frameStats collects what one subscriber receives.
type frameStats struct {
	mu        sync.Mutex
	delivered int
	dropped   int
	groups    map[uint64]bool
	firstKey  *bool
	maxDelay  time.Duration
	eos       chan struct{}
}

func newFrameStats() *frameStats {
	return &frameStats{groups: map[uint64]bool{}, eos: make(chan struct{})}
}

func (s *frameStats) onFrame(f moq.FrameInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f.Dropped {
		s.dropped++
		return
	}
	if s.firstKey == nil {
		k := f.Keyframe
		s.firstKey = &k
	}
	s.delivered++
	s.groups[f.Group] = true
	s.maxDelay = max(s.maxDelay, f.Received.Sub(f.Sent))
}

func (s *frameStats) Negotiate(mrtp.Format) error { return nil }
func (s *frameStats) Close() error                { return nil }
func (s *frameStats) EndOfStream() error          { close(s.eos); return nil }
func (s *frameStats) Write(p mrtp.Packet[mrtp.EncodedFrame]) error {
	p.Release()
	return nil
}

func subscribe(t *testing.T, qc *quic.Conn, ns []string, name string) *frameStats {
	t.Helper()
	sub, err := moq.NewSubscriber(qc)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := sub.WaitAnnounced(ctx, ns); err != nil {
		t.Fatalf("waiting for announcement: %v", err)
	}
	var src *moq.TrackSource
	for src == nil {
		// The publisher creates the track right after its announcement.
		if src, err = sub.Subscribe(ctx, ns, name); err != nil {
			if ctx.Err() != nil {
				t.Fatalf("subscribe: %v", err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	stats := newFrameStats()
	src.OnFrame = stats.onFrame
	if err := src.Connect(stats); err != nil {
		t.Fatal(err)
	}
	go func() { _ = src.Run(t.Context()) }()
	t.Cleanup(func() { _ = src.Close(); _ = sub.Close() })
	return stats
}

// TestRelayFanOut publishes a fake source through the relay to a fast
// subscriber, a slow one behind a 600 kbit/s link and a late joiner. The slow
// subscriber loses groups to the delay budget without slowing down the
// others, and the late joiner starts at a keyframe.
func TestRelayFanOut(t *testing.T) {
	if testing.Short() {
		t.Skip("runs for several seconds")
	}
	serverTLS, clientTLS := tlsConfigs(t)
	quicConf := &quic.Config{CongestionControl: "copa", MaxIdleTimeout: 5 * time.Second}

	r := relay.New(relay.Config{})
	t.Cleanup(func() { _ = r.Close() })
	srv, err := moq.NewServer(moq.ServerConfig{
		Relay:  r,
		Egress: moq.EgressConfig{MaxDelay: 400 * time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	pubLink := newLink(t, 0, 5*time.Millisecond)
	fastLink := newLink(t, 0, 10*time.Millisecond)
	slowLink := newLink(t, 600_000, 20*time.Millisecond)
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	t.Cleanup(func() { cancel(); wg.Wait() })
	for _, l := range []*link{pubLink, fastLink, slowLink} {
		ln, err := quic.Listen(l.relay, serverTLS, quicConf)
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() { _ = srv.Serve(ctx, ln) })
	}

	ns := []string{"room", "alice"}
	pub, err := moq.NewPublisher(t.Context(), pubLink.dial(t, clientTLS, quicConf), ns, moq.PublisherConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pub.Close() })
	sink, err := pub.Track("video")
	if err != nil {
		t.Fatal(err)
	}
	if err := pub.Announce(t.Context()); err != nil {
		t.Fatal(err)
	}
	codec := syncodec.DefaultConfig()
	for _, o := range []syncodec.Option{
		syncodec.WithSeed(1),
		syncodec.WithRateRange(1_200_000, 1_200_000),
		syncodec.WithInitialTargetBitrate(1_200_000),
		syncodec.WithKeyFrameInterval(15),
	} {
		o(&codec)
	}
	const duration = 5 * time.Second
	src, err := fake.New(fake.Config{Model: fake.Statistical, Codec: codec, Duration: duration})
	if err != nil {
		t.Fatal(err)
	}
	g := pipeline.NewGraph()
	if err := g.Connect(src, sink); err != nil {
		t.Fatal(err)
	}
	g.Terminal(src)

	fast := subscribe(t, fastLink.dial(t, clientTLS, nil), ns, "video")
	slow := subscribe(t, slowLink.dial(t, clientTLS, nil), ns, "video")

	pubDone := make(chan error, 1)
	go func() { pubDone <- g.Run(ctx) }()

	time.Sleep(2 * time.Second)
	if tr := r.Track(relay.TrackName{Namespace: "room/alice", Name: "video"}); tr == nil {
		t.Fatal("track not in the relay registry")
	}
	late := subscribe(t, fastLink.dial(t, clientTLS, nil), ns, "video")

	if err := <-pubDone; err != nil {
		t.Fatalf("publisher pipeline: %v", err)
	}
	for name, s := range map[string]*frameStats{"fast": fast, "slow": slow, "late": late} {
		select {
		case <-s.eos:
		case <-time.After(5 * time.Second):
			t.Fatalf("%v subscriber got no end of stream", name)
		}
	}

	frames := int(duration.Seconds() * 30)
	for name, s := range map[string]*frameStats{"fast": fast, "slow": slow, "late": late} {
		t.Logf("%v: delivered %v, dropped %v, groups %v, max delay %v", name, s.delivered, s.dropped, len(s.groups), s.maxDelay)
		if s.firstKey == nil || !*s.firstKey {
			t.Errorf("%v subscriber did not start at a keyframe", name)
		}
	}
	if fast.delivered < frames*9/10 {
		t.Errorf("fast subscriber got %v frames, want at least %v", fast.delivered, frames*9/10)
	}
	if fast.maxDelay > 300*time.Millisecond {
		t.Errorf("fast subscriber max delay %v, slowed down by the slow one", fast.maxDelay)
	}
	if slow.delivered >= fast.delivered*8/10 {
		t.Errorf("slow subscriber got %v frames of %v at 600 kbit/s", slow.delivered, fast.delivered)
	}
	if late.delivered >= fast.delivered || late.delivered < frames/3 {
		t.Errorf("late subscriber got %v frames", late.delivered)
	}
	time.Sleep(100 * time.Millisecond)
	if tr := r.Track(relay.TrackName{Namespace: "room/alice", Name: "video"}); tr != nil {
		t.Error("track still in the relay registry after the end of the stream")
	}
}

// TestRelayIVF publishes an IVF file through the relay and checks that a
// subscriber receives the frames, starting at a keyframe, in one group per
// keyframe.
func TestRelayIVF(t *testing.T) {
	const frames, gop = 45, 15
	path := filepath.Join(t.TempDir(), "in.ivf")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	sink := mediafile.NewIVFSink(file)
	if err := sink.Negotiate(mrtp.EncodedVideo{Codec: mrtp.VP8}); err != nil {
		t.Fatal(err)
	}
	pool := pipeline.NewPool(func() *mrtp.EncodedFrame { return &mrtp.EncodedFrame{} }, func(*mrtp.EncodedFrame) {})
	for i := range frames {
		p := pool.Get()
		// VP8 frame tags: an even first byte is a key frame.
		tag := byte(1)
		if i%gop == 0 {
			tag = 0
		}
		p.Value().Data = append([]byte{tag}, make([]byte, 500)...)
		p.Value().PTS = time.Duration(i) * 33 * time.Millisecond
		p.Value().Config = &mrtp.VideoConfig{Width: 64, Height: 48}
		if err := sink.Write(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := sink.Close(); err != nil {
		t.Fatal(err)
	}

	serverTLS, clientTLS := tlsConfigs(t)
	quicConf := &quic.Config{MaxIdleTimeout: 5 * time.Second}
	r := relay.New(relay.Config{})
	t.Cleanup(func() { _ = r.Close() })
	srv, err := moq.NewServer(moq.ServerConfig{Relay: r})
	if err != nil {
		t.Fatal(err)
	}
	pubLink := newLink(t, 0, 5*time.Millisecond)
	subLink := newLink(t, 0, 5*time.Millisecond)
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	t.Cleanup(func() { cancel(); wg.Wait() })
	for _, l := range []*link{pubLink, subLink} {
		ln, err := quic.Listen(l.relay, serverTLS, quicConf)
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() { _ = srv.Serve(ctx, ln) })
	}

	ns := []string{"room", "alice"}
	pub, err := moq.NewPublisher(t.Context(), pubLink.dial(t, clientTLS, quicConf), ns, moq.PublisherConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pub.Close() })
	track, err := pub.Track("video")
	if err != nil {
		t.Fatal(err)
	}
	if err := pub.Announce(t.Context()); err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ivf, err := mediafile.NewIVFSource(reader)
	if err != nil {
		t.Fatal(err)
	}
	pump := pipeline.NewPump[mrtp.EncodedFrame]()
	g := pipeline.NewGraph()
	if err := g.Attach(ivf, pump); err != nil {
		t.Fatal(err)
	}
	if err := g.Connect(pump, track); err != nil {
		t.Fatal(err)
	}
	g.Terminal(pump)
	t.Cleanup(func() { _ = g.Close() })

	stats := subscribe(t, subLink.dial(t, clientTLS, nil), ns, "video")
	if err := g.Run(ctx); err != nil {
		t.Fatalf("publisher pipeline: %v", err)
	}
	select {
	case <-stats.eos:
	case <-time.After(5 * time.Second):
		t.Fatal("subscriber got no end of stream")
	}
	stats.mu.Lock()
	defer stats.mu.Unlock()
	// SUBSCRIBE_DONE can overtake the final frame, so one may be missing.
	if stats.delivered < frames-1 || stats.dropped != 0 {
		t.Errorf("delivered %v and dropped %v frames, want at least %v and 0", stats.delivered, stats.dropped, frames-1)
	}
	if stats.firstKey == nil || !*stats.firstKey {
		t.Error("subscriber did not start at a keyframe")
	}
	if len(stats.groups) != frames/gop {
		t.Errorf("got %v groups, want %v", len(stats.groups), frames/gop)
	}
}

// frameCollector records the frames it is written.
type frameCollector struct {
	mu     sync.Mutex
	frames []mrtp.EncodedFrame
	eos    chan struct{}
}

func (c *frameCollector) Negotiate(mrtp.Format) error { return nil }
func (c *frameCollector) Close() error                { return nil }
func (c *frameCollector) EndOfStream() error          { close(c.eos); return nil }
func (c *frameCollector) Write(p mrtp.Packet[mrtp.EncodedFrame]) error {
	f := *p.Value()
	f.Config = cloneConfig(f.Config)
	c.mu.Lock()
	c.frames = append(c.frames, f)
	c.mu.Unlock()
	p.Release()
	return nil
}

func cloneConfig(c *mrtp.VideoConfig) *mrtp.VideoConfig {
	if c == nil {
		return nil
	}
	cc := *c
	return &cc
}

// TestRelayServesPipelineTrack publishes frames from a pipeline inside the
// relay process and subscribes to them over the relay's MoQ server.
func TestRelayServesPipelineTrack(t *testing.T) {
	serverTLS, clientTLS := tlsConfigs(t)
	quicConf := &quic.Config{MaxIdleTimeout: 5 * time.Second}
	r := relay.New(relay.Config{})
	t.Cleanup(func() { _ = r.Close() })
	srv, err := moq.NewServer(moq.ServerConfig{Relay: r})
	if err != nil {
		t.Fatal(err)
	}
	subLink := newLink(t, 0, 5*time.Millisecond)
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	t.Cleanup(func() { cancel(); wg.Wait() })
	ln, err := quic.Listen(subLink.relay, serverTLS, quicConf)
	if err != nil {
		t.Fatal(err)
	}
	wg.Go(func() { _ = srv.Serve(ctx, ln) })

	rs, err := r.NewSession("pipeline")
	if err != nil {
		t.Fatal(err)
	}
	name := relay.TrackName{Namespace: "room/alice", Name: "video"}
	_, caches, err := relay.PublishFrames(rs, relay.TrackInfo{Name: name, Format: mrtp.EncodedVideo{Codec: mrtp.Fake}}, pipeline.CacheConfig{})
	if err != nil {
		t.Fatal(err)
	}
	codec := syncodec.DefaultConfig()
	for _, o := range []syncodec.Option{syncodec.WithSeed(1), syncodec.WithKeyFrameInterval(15)} {
		o(&codec)
	}
	src, err := fake.New(fake.Config{Model: fake.Statistical, Codec: codec, Duration: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	g := pipeline.NewGraph()
	if err := g.Connect(src, caches[0]); err != nil {
		t.Fatal(err)
	}
	g.Terminal(src)

	sub, err := moq.NewSubscriber(subLink.dial(t, clientTLS, nil))
	if err != nil {
		t.Fatal(err)
	}
	track, err := sub.Subscribe(t.Context(), []string{"room", "alice"}, "video")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	col := &frameCollector{eos: make(chan struct{})}
	if err := track.Connect(col); err != nil {
		t.Fatal(err)
	}
	go func() { _ = track.Run(t.Context()) }()
	t.Cleanup(func() { _ = track.Close(); _ = sub.Close() })

	if err := g.Run(ctx); err != nil {
		t.Fatalf("publisher pipeline: %v", err)
	}
	select {
	case <-col.eos:
	case <-time.After(5 * time.Second):
		t.Fatal("subscriber got no end of stream")
	}
	col.mu.Lock()
	defer col.mu.Unlock()
	if len(col.frames) < 20 {
		t.Fatalf("got %d frames, want at least 20", len(col.frames))
	}
	groups := map[uint64]bool{}
	for i, f := range col.frames {
		groups[f.Group] = true
		if f.Keyframe != (f.Object == 0) {
			t.Errorf("frame %d: keyframe %v at object %d", i, f.Keyframe, f.Object)
		}
		if f.Keyframe && (f.Config == nil || f.Config.Width == 0) {
			t.Errorf("keyframe %d has no config: %+v", i, f.Config)
		}
	}
	if !col.frames[0].Keyframe || len(groups) < 2 {
		t.Errorf("first frame keyframe %v, %d groups", col.frames[0].Keyframe, len(groups))
	}
}

// TestRelayPipelineTrackFormatChange checks that a MoQ subscription of a
// pipeline track continues across a codec change of the track.
func TestRelayPipelineTrackFormatChange(t *testing.T) {
	serverTLS, clientTLS := tlsConfigs(t)
	quicConf := &quic.Config{MaxIdleTimeout: 5 * time.Second}
	r := relay.New(relay.Config{})
	t.Cleanup(func() { _ = r.Close() })
	srv, err := moq.NewServer(moq.ServerConfig{Relay: r})
	if err != nil {
		t.Fatal(err)
	}
	subLink := newLink(t, 0, 5*time.Millisecond)
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	t.Cleanup(func() { cancel(); wg.Wait() })
	ln, err := quic.Listen(subLink.relay, serverTLS, quicConf)
	if err != nil {
		t.Fatal(err)
	}
	wg.Go(func() { _ = srv.Serve(ctx, ln) })

	rs, err := r.NewSession("pipeline")
	if err != nil {
		t.Fatal(err)
	}
	name := relay.TrackName{Namespace: "room/alice", Name: "video"}
	_, caches, err := relay.PublishFrames(rs, relay.TrackInfo{Name: name, Format: mrtp.EncodedVideo{Codec: mrtp.Fake}}, pipeline.CacheConfig{})
	if err != nil {
		t.Fatal(err)
	}
	pool := pipeline.NewPool(func() *mrtp.EncodedFrame { return &mrtp.EncodedFrame{} }, nil)
	write := func(key bool) {
		p := pool.Get()
		*p.Value() = mrtp.EncodedFrame{Data: []byte{1, 2, 3}, Keyframe: key}
		if err := caches[0].Write(p); err != nil {
			t.Fatal(err)
		}
	}

	sub, err := moq.NewSubscriber(subLink.dial(t, clientTLS, nil))
	if err != nil {
		t.Fatal(err)
	}
	track, err := sub.Subscribe(t.Context(), []string{"room", "alice"}, "video")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	col := &frameCollector{eos: make(chan struct{})}
	if err := track.Connect(col); err != nil {
		t.Fatal(err)
	}
	go func() { _ = track.Run(t.Context()) }()
	t.Cleanup(func() { _ = track.Close(); _ = sub.Close() })

	count := func() int {
		col.mu.Lock()
		defer col.mu.Unlock()
		return len(col.frames)
	}
	waitFrames := func(n int) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for count() < n {
			select {
			case <-col.eos:
				t.Fatalf("subscription ended after %d frames, want %d", count(), n)
			case <-deadline:
				t.Fatalf("got %d frames, want %d", count(), n)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	write(true)
	write(false)
	waitFrames(2)
	if err := caches[0].Negotiate(mrtp.EncodedVideo{Codec: mrtp.VP8}); err != nil {
		t.Fatal(err)
	}
	write(true)
	write(false)
	waitFrames(4)
}

// demandSource is a fake source that records the control events it gets.
type demandSource struct {
	*fake.Source
	mu     sync.Mutex
	events []mrtp.ControlEvent
}

func (s *demandSource) Control(e mrtp.ControlEvent) error {
	s.mu.Lock()
	s.events = append(s.events, e)
	s.mu.Unlock()
	return s.Source.Control(e)
}

func (s *demandSource) demands() []mrtp.LayerDemand {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []mrtp.LayerDemand
	for _, e := range s.events {
		if d, ok := e.(mrtp.LayerDemand); ok {
			out = append(out, d)
		}
	}
	return out
}

// TestRelayStatesMoQDemand checks that a pipeline publishing into the relay
// learns about a MoQ subscriber and its rate as a LayerDemand.
func TestRelayStatesMoQDemand(t *testing.T) {
	serverTLS, clientTLS := tlsConfigs(t)
	quicConf := &quic.Config{MaxIdleTimeout: 5 * time.Second}
	r := relay.New(relay.Config{})
	t.Cleanup(func() { _ = r.Close() })
	srv, err := moq.NewServer(moq.ServerConfig{Relay: r, RateInterval: 20 * time.Millisecond, PacingRate: func(qc *quic.Conn) uint64 { return qc.ConnectionStats().PacingRate }})
	if err != nil {
		t.Fatal(err)
	}
	subLink := newLink(t, 0, 5*time.Millisecond)
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	t.Cleanup(func() { cancel(); wg.Wait() })
	ln, err := quic.Listen(subLink.relay, serverTLS, quicConf)
	if err != nil {
		t.Fatal(err)
	}
	wg.Go(func() { _ = srv.Serve(ctx, ln) })

	rs, err := r.NewSession("pipeline")
	if err != nil {
		t.Fatal(err)
	}
	name := relay.TrackName{Namespace: "room/alice", Name: "video"}
	_, caches, err := relay.PublishFrames(rs, relay.TrackInfo{Name: name, Format: mrtp.EncodedVideo{Codec: mrtp.Fake}}, pipeline.CacheConfig{})
	if err != nil {
		t.Fatal(err)
	}
	codec := syncodec.DefaultConfig()
	for _, o := range []syncodec.Option{syncodec.WithSeed(1), syncodec.WithKeyFrameInterval(15)} {
		o(&codec)
	}
	fs, err := fake.New(fake.Config{Model: fake.Statistical, Codec: codec, Duration: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	src := &demandSource{Source: fs}
	g := pipeline.NewGraph()
	if err := g.Connect(src, caches[0]); err != nil {
		t.Fatal(err)
	}
	g.Terminal(src)

	sub, err := moq.NewSubscriber(subLink.dial(t, clientTLS, nil))
	if err != nil {
		t.Fatal(err)
	}
	track, err := sub.Subscribe(t.Context(), []string{"room", "alice"}, "video")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	col := &frameCollector{eos: make(chan struct{})}
	if err := track.Connect(col); err != nil {
		t.Fatal(err)
	}
	go func() { _ = track.Run(t.Context()) }()
	t.Cleanup(func() { _ = track.Close(); _ = sub.Close() })

	if err := g.Run(ctx); err != nil {
		t.Fatalf("publisher pipeline: %v", err)
	}
	demands := src.demands()
	if len(demands) == 0 || !demands[0].Layers[0].Wanted {
		t.Fatalf("demands = %v, want the subscriber's layer wanted", demands)
	}
	limited := false
	for _, d := range demands {
		limited = limited || (d.Layers[0].Wanted && d.Layers[0].MaxBps > 0)
	}
	if !limited {
		t.Fatalf("demands = %v, want one with the connection's rate", demands)
	}
}
