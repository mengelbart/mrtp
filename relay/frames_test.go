package relay

import (
	"sync"
	"testing"
	"time"

	"github.com/mengelbart/mrtp"
	"github.com/mengelbart/mrtp/element/fake"
	"github.com/mengelbart/mrtp/pipeline"
	"github.com/mengelbart/syncodec"
)

type frameCollector struct {
	mu     sync.Mutex
	frames []mrtp.EncodedFrame
	eos    chan struct{}
}

func (c *frameCollector) Negotiate(mrtp.Format) error { return nil }
func (c *frameCollector) Close() error                { return nil }
func (c *frameCollector) EndOfStream() error          { close(c.eos); return nil }
func (c *frameCollector) Write(p mrtp.Packet[mrtp.EncodedFrame]) error {
	c.mu.Lock()
	c.frames = append(c.frames, *p.Value())
	c.mu.Unlock()
	p.Release()
	return nil
}

var encoded = mrtp.EncodedVideo{Codec: mrtp.Fake}

func TestPublishFramesStampsFrames(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	track, caches, err := PublishFrames(openSession(t, r),
		TrackInfo{Name: TrackName{Namespace: "ns", Name: "v"}, Format: encoded, Layers: []string{"q", "h"}},
		pipeline.CacheConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if len(caches) != 2 || CacheOf[mrtp.EncodedFrame](track, 1) != caches[1] {
		t.Fatal("caches are not the track's layer caches")
	}
	pool := pipeline.NewPool(func() *mrtp.EncodedFrame { return &mrtp.EncodedFrame{} }, nil)
	for _, key := range []bool{true, false, true, false} {
		p := pool.Get()
		*p.Value() = mrtp.EncodedFrame{Data: []byte("abc"), Keyframe: key}
		if err := caches[1].Write(p); err != nil {
			t.Fatal(err)
		}
	}
	col := &frameCollector{eos: make(chan struct{})}
	s, err := Subscribe(track, 1, pumpTo[mrtp.EncodedFrame](col))
	if err != nil {
		t.Fatal(err)
	}
	track.Unpublish()
	waitDone(t, s)
	<-col.eos
	if len(col.frames) != 2 {
		t.Fatalf("got %d frames, want the newest group of 2", len(col.frames))
	}
	for i, f := range col.frames {
		if f.Group != 1 || f.Object != uint64(i) || f.Layer != 1 || f.Ingress.IsZero() {
			t.Errorf("frame %d stamped %d/%d layer %d ingress %v", i, f.Group, f.Object, f.Layer, f.Ingress)
		}
	}
}

func TestPublishFramesFromPipeline(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	track, caches, err := PublishFrames(openSession(t, r),
		TrackInfo{Name: TrackName{Namespace: "ns", Name: "v"}, Format: encoded},
		pipeline.CacheConfig{})
	if err != nil {
		t.Fatal(err)
	}
	col := &frameCollector{eos: make(chan struct{})}
	s, err := Subscribe(track, 0, pumpTo[mrtp.EncodedFrame](col))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	codec := syncodec.DefaultConfig()
	src, err := fake.New(fake.Config{Model: fake.Perfect, Codec: codec, Duration: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	g := pipeline.NewGraph()
	if err := g.Connect(src, caches[0]); err != nil {
		t.Fatal(err)
	}
	g.Terminal(src)
	if err := g.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-col.eos:
	case <-time.After(5 * time.Second):
		t.Fatal("subscriber got no end of stream")
	}
	if len(col.frames) == 0 || !col.frames[0].Keyframe || col.frames[0].Config == nil {
		t.Fatalf("frames %+v, want to start at a keyframe with its config", col.frames)
	}
}

func TestPublishFramesRejectsExistingTrack(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	s := openSession(t, r)
	info := TrackInfo{Name: TrackName{Namespace: "ns", Name: "v"}}
	if _, _, err := PublishFrames(s, info, pipeline.CacheConfig{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := PublishFrames(s, info, pipeline.CacheConfig{}); err == nil {
		t.Fatal("second publish succeeded")
	}
}
