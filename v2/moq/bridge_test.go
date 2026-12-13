package moq_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/mrtp/v2/moq"
	"github.com/mengelbart/mrtp/v2/pipeline"
	"github.com/mengelbart/mrtp/v2/relay"
	"github.com/quic-go/quic-go"
)

// bridgeRelay starts a relay with a MoQ server on a simulated link.
func bridgeRelay(t *testing.T, cfg moq.ServerConfig) (*relay.Relay, *moq.Server, *link, *quic.Config) {
	t.Helper()
	serverTLS, _ := tlsConfigs(t)
	quicConf := &quic.Config{MaxIdleTimeout: 5 * time.Second}
	r := relay.New(relay.Config{})
	t.Cleanup(func() { _ = r.Close() })
	cfg.Relay = r
	srv, err := moq.NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	l := newLink(t, 0, 2*time.Millisecond)
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	t.Cleanup(func() { cancel(); wg.Wait() })
	ln, err := quic.Listen(l.relay, serverTLS, quicConf)
	if err != nil {
		t.Fatal(err)
	}
	wg.Go(func() { _ = srv.Serve(ctx, ln) })
	return r, srv, l, quicConf
}

func waitTrack(t *testing.T, r *relay.Relay, name relay.TrackName) *relay.Track {
	t.Helper()
	for range 200 {
		if tr := r.Track(name); tr != nil {
			return tr
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("track %v was not published", name)
	return nil
}

// TestAutoSubscribeAndFramesOfIngestedTrack checks that a namespace announced
// by a MoQ publisher publishes its video track in the relay, that the codec
// of the track is known from the keyframes, and that the track can be read as
// frames of that codec.
func TestAutoSubscribeAndFramesOfIngestedTrack(t *testing.T) {
	r, srv, l, quicConf := bridgeRelay(t, moq.ServerConfig{AutoSubscribe: []string{"video", "missing"}})
	_, clientTLS := tlsConfigs(t)
	ns := []string{"room", "alice"}
	pub, err := moq.NewPublisher(t.Context(), l.dial(t, clientTLS, quicConf), ns, moq.PublisherConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pub.Close() })
	sink, err := pub.Track("video")
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.Negotiate(mrtp.EncodedVideo{Codec: mrtp.VP9}); err != nil {
		t.Fatal(err)
	}
	if err := pub.Announce(t.Context()); err != nil {
		t.Fatal(err)
	}
	name := relay.TrackName{Namespace: "room/alice", Name: "video"}
	track := waitTrack(t, r, name)
	if track.Publisher().Protocol() != moq.Protocol {
		t.Fatalf("publisher protocol %q", track.Publisher().Protocol())
	}

	// No keyframe yet, so the codec is not known.
	waitCtx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	if _, err := srv.WaitFormat(waitCtx, name); err == nil {
		t.Fatal("WaitFormat returned before a keyframe")
	}
	cancel()

	pool := pipeline.NewPool(func() *mrtp.EncodedFrame { return &mrtp.EncodedFrame{} }, func(*mrtp.EncodedFrame) {})
	write := func(key bool) {
		p := pool.Get()
		*p.Value() = mrtp.EncodedFrame{Data: []byte("frame"), Keyframe: key}
		if err := sink.Write(p); err != nil {
			t.Fatal(err)
		}
	}
	write(true)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	f, err := srv.WaitFormat(ctx, name)
	if err != nil || f.Codec != mrtp.VP9 {
		t.Fatalf("WaitFormat = %v, %v, want VP9", f, err)
	}

	col := &frameCollector{eos: make(chan struct{})}
	formats := make(chan mrtp.Format, 1)
	sub, err := relay.Subscribe(track, 0, func(cur *pipeline.CacheCursor[mrtp.EncodedFrame]) (*pipeline.Graph, error) {
		formats <- cur.Format()
		pump := pipeline.NewPump[mrtp.EncodedFrame]()
		g := pipeline.NewGraph()
		return g, errors.Join(g.Attach(cur, pump), g.Connect(pump, col))
	})
	if err != nil {
		t.Fatalf("subscribe to frames: %v", err)
	}
	t.Cleanup(sub.Close)
	if got := <-formats; got != (mrtp.EncodedVideo{Codec: mrtp.VP9}) {
		t.Fatalf("frame cache format %v, want VP9", got)
	}
	write(false)
	write(true)
	write(false)
	deadline := time.After(5 * time.Second)
	for {
		col.mu.Lock()
		n := len(col.frames)
		col.mu.Unlock()
		if n >= 3 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("got %d frames, want at least 3", n)
		case <-time.After(20 * time.Millisecond):
		}
	}
	col.mu.Lock()
	defer col.mu.Unlock()
	if !col.frames[0].Keyframe && col.frames[0].Object != 0 {
		t.Errorf("first frame %+v", col.frames[0])
	}
}

// TestAnnounceRelayLocalTracks checks that tracks published by other
// protocols are announced to MoQ sessions that subscribed to the prefix, and
// unannounced with the namespace's last track.
func TestAnnounceRelayLocalTracks(t *testing.T) {
	r, _, l, quicConf := bridgeRelay(t, moq.ServerConfig{})
	_, clientTLS := tlsConfigs(t)
	rs, err := r.NewSession("pipeline")
	if err != nil {
		t.Fatal(err)
	}
	pub := func(ns, name string) *relay.Track {
		t.Helper()
		tr, _, err := relay.PublishFrames(rs, relay.TrackInfo{Name: relay.TrackName{Namespace: ns, Name: name}, Format: mrtp.EncodedVideo{Codec: mrtp.Fake}}, pipeline.CacheConfig{})
		if err != nil {
			t.Fatal(err)
		}
		return tr
	}
	// Published before the subscription, announced on SUBSCRIBE_ANNOUNCES.
	early := pub("room/alice", "video")

	sub, err := moq.NewSubscriber(l.dial(t, clientTLS, quicConf))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := sub.SubscribeAnnouncements(ctx, []string{"room"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return sub.IsAnnounced([]string{"room", "alice"}) })
	// Published after the subscription, and a second track of one namespace.
	late := pub("room/alice", "audio")
	bob := pub("room/bob", "video")
	waitFor(t, func() bool { return sub.IsAnnounced([]string{"room", "bob"}) })

	early.Unpublish()
	time.Sleep(100 * time.Millisecond)
	if !sub.IsAnnounced([]string{"room", "alice"}) {
		t.Fatal("namespace unannounced with a track left")
	}
	late.Unpublish()
	bob.Unpublish()
	waitFor(t, func() bool {
		return !sub.IsAnnounced([]string{"room", "alice"}) && !sub.IsAnnounced([]string{"room", "bob"})
	})
}

func waitFor(t *testing.T, f func() bool) {
	t.Helper()
	for range 200 {
		if f() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("condition not reached")
}
