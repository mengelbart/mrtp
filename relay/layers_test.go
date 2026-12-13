package relay

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mengelbart/mrtp"
	"github.com/mengelbart/mrtp/pipeline"
)

func publishLayered(t *testing.T, r *Relay, n int) (*Track, []*pipeline.Cache[unit]) {
	t.Helper()
	info := TrackInfo{Name: TrackName{Namespace: "ns", Name: "t"}, Layers: []string{"a", "b", "c"}[:n]}
	track, err := openSession(t, r).Publish(info)
	if err != nil {
		t.Fatal(err)
	}
	var caches []*pipeline.Cache[unit]
	for i := range n {
		c := pipeline.NewCache(pipeline.CacheConfig{}, unitPolicy{})
		_ = c.Negotiate(fmtA{"a"})
		if err := SetCache(track, i, c); err != nil {
			t.Fatal(err)
		}
		caches = append(caches, c)
	}
	return track, caches
}

// layerSink records values with the layer the cursor read them from.
type layerSink struct {
	collector[unit]
	cur *LayerCursor[unit]

	mu     sync.Mutex
	layers []int
}

func newLayerSink(accept func(mrtp.Format) bool) *layerSink {
	return &layerSink{collector: *newCollector[unit](func(u *unit) int { return u.v }, accept)}
}

func (s *layerSink) Write(p mrtp.Packet[unit]) error {
	l, _ := s.cursor().Current()
	s.mu.Lock()
	s.layers = append(s.layers, l)
	s.mu.Unlock()
	return s.collector.Write(p)
}

func (s *layerSink) cursor() *LayerCursor[unit] {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur
}

func (s *layerSink) build(cur *LayerCursor[unit]) (*pipeline.Graph, error) {
	s.mu.Lock()
	s.cur = cur
	s.mu.Unlock()
	g := pipeline.NewGraph()
	pump := pipeline.NewPump[unit]()
	if err := errors.Join(g.Attach(cur, pump), g.Connect[unit](pump, s)); err != nil {
		return nil, err
	}
	return g, nil
}

func (s *layerSink) layersOf() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.layers...)
}

func TestLayerCursorSwitchesAtNextGroup(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	track, c := publishLayered(t, r, 2)
	write(t, c[0], 1, true)
	write(t, c[1], 101, true)

	sink := newLayerSink(nil)
	s, err := SubscribeLayers(track, LayerConfig{}, sink.build)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.Layer() != -1 {
		t.Fatalf("Layer = %d", s.Layer())
	}
	sink.waitFor(t, 1)
	cur := sink.cursor()
	if l, ok := cur.Current(); !ok || l != 0 || cur.Target() != 0 || cur.Layers() != 2 {
		t.Fatalf("Current = %d, %v, Target = %d", l, ok, cur.Target())
	}

	cur.SetTarget(1)
	write(t, c[0], 2, false)
	sink.waitFor(t, 2)
	write(t, c[1], 102, false)
	write(t, c[0], 3, false)
	got := sink.waitFor(t, 3)
	if got[2] != 3 {
		t.Fatalf("got %v, want layer 0 to continue until the new group", got)
	}
	write(t, c[1], 103, true)
	write(t, c[0], 4, false)
	write(t, c[1], 104, false)
	got = sink.waitFor(t, 5)
	if want := []int{1, 2, 3, 103, 104}; len(got) != 5 || got[3] != want[3] || got[4] != want[4] {
		t.Fatalf("got %v, want %v", got, want)
	}
	if l := sink.layersOf(); l[2] != 0 || l[3] != 1 || l[4] != 1 {
		t.Fatalf("layers %v", l)
	}

	cur.SetTarget(0)
	write(t, c[0], 5, true)
	if got := sink.waitFor(t, 6); got[5] != 5 {
		t.Fatalf("got %v, want to switch back at the group", got)
	}
}

func TestLayerCursorWaitsForTargetLayer(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	track, c := publishLayered(t, r, 2)
	sink := newLayerSink(nil)
	s, err := SubscribeLayers(track, LayerConfig{}, sink.build)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	sink.cursor().SetTarget(1)
	write(t, c[0], 1, true)
	write(t, c[1], 101, true)
	if got := sink.waitFor(t, 1); got[0] != 101 {
		t.Fatalf("got %v, want the target layer", got)
	}
	time.Sleep(20 * time.Millisecond)
	if got := sink.waitFor(t, 1); len(got) != 1 {
		t.Fatalf("got %v, want only the target layer", got)
	}
}

func TestLayerCursorJoinsFreshGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := pipeline.NewCache(pipeline.CacheConfig{}, unitPolicy{})
		b := pipeline.NewCache(pipeline.CacheConfig{}, unitPolicy{})
		for _, c := range []*pipeline.Cache[unit]{a, b} {
			_ = c.Negotiate(fmtA{"a"})
		}
		write(t, a, 1, true)
		write(t, b, 10, true)
		time.Sleep(time.Second)
		write(t, a, 2, false)
		cfg := LayerConfig{MaxJoinAge: 500 * time.Millisecond}
		pull := func(cur *LayerCursor[unit]) int {
			t.Helper()
			p, err := cur.Pull(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer p.Release()
			return p.Value().v
		}

		cur := newLayerCursor([]*pipeline.Cache[unit]{a, b}, cfg, 0, 0, false)
		defer func(c *LayerCursor[unit]) { _ = c.Close() }(cur)
		write(t, a, 3, true)
		if v := pull(cur); v != 3 {
			t.Fatalf("got %d, want the next group of a stale layer", v)
		}

		// SetTarget before the first packet joins the target the same way.
		cur = newLayerCursor([]*pipeline.Cache[unit]{a, b}, cfg, 0, 0, false)
		defer func(c *LayerCursor[unit]) { _ = c.Close() }(cur)
		cur.SetTarget(1)
		write(t, b, 11, true)
		if v := pull(cur); v != 11 {
			t.Fatalf("got %d, want the next group of the stale target", v)
		}

		// A fresh group is joined at its start.
		cur = newLayerCursor([]*pipeline.Cache[unit]{a, b}, cfg, 0, 0, false)
		defer func(c *LayerCursor[unit]) { _ = c.Close() }(cur)
		if v := pull(cur); v != 3 {
			t.Fatalf("got %d, want the start of the fresh group", v)
		}
	})
}

func TestLayerCursorFormatChange(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	track, c := publishLayered(t, r, 2)
	write(t, c[0], 1, true)
	sink := newLayerSink(nil)
	s, err := SubscribeLayers(track, LayerConfig{}, sink.build)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	sink.waitFor(t, 1)

	// The active layer changes format.
	_ = c[0].Negotiate(fmtA{"b"})
	write(t, c[0], 2, false)
	sink.waitFor(t, 2)
	sink.mu.Lock()
	formats := append([]mrtp.Format(nil), sink.formats...)
	sink.mu.Unlock()
	if len(formats) != 2 || formats[1] != (fmtA{"b"}) {
		t.Fatalf("negotiated %v", formats)
	}

	// The target layer has another format than the active one.
	_ = c[1].Negotiate(fmtA{"c"})
	write(t, c[1], 101, true)
	sink.cursor().SetTarget(1)
	write(t, c[1], 102, true)
	got := sink.waitFor(t, 3)
	if got[2] != 102 {
		t.Fatalf("got %v", got)
	}
	sink.mu.Lock()
	formats = append([]mrtp.Format(nil), sink.formats...)
	sink.mu.Unlock()
	if len(formats) != 3 || formats[2] != (fmtA{"c"}) {
		t.Fatalf("negotiated %v", formats)
	}
	if l, _ := sink.cursor().Current(); l != 1 {
		t.Fatalf("Current = %d after resubscribing", l)
	}
}

func TestSubscribeLayersLifecycle(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	track, c := publishLayered(t, r, 2)
	write(t, c[0], 1, true)
	sink := newLayerSink(func(f mrtp.Format) bool { return f == fmtA{"a"} })
	s, err := SubscribeLayers(track, LayerConfig{}, sink.build)
	if err != nil {
		t.Fatal(err)
	}
	sink.waitFor(t, 1)
	if err := sink.cursor().Control(mrtp.KeyFrameRequest{Layer: 2}); !errors.Is(err, ErrNoLayer) {
		t.Fatalf("Control of a missing layer = %v", err)
	}
	track.Unpublish()
	waitDone(t, s)
	if s.Err() != nil {
		t.Fatalf("Err = %v after unpublish", s.Err())
	}
	if _, err := SubscribeLayers(track, LayerConfig{}, sink.build); !errors.Is(err, ErrUnpublished) {
		t.Fatalf("SubscribeLayers after unpublish = %v", err)
	}
}

func TestSubscribeLayersRejectedFormatEnds(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	track, c := publishLayered(t, r, 1)
	write(t, c[0], 1, true)
	sink := newLayerSink(func(f mrtp.Format) bool { return f == fmtA{"a"} })
	s, err := SubscribeLayers(track, LayerConfig{}, sink.build)
	if err != nil {
		t.Fatal(err)
	}
	sink.waitFor(t, 1)
	_ = c[0].Negotiate(fmtA{"b"})
	write(t, c[0], 2, true)
	waitDone(t, s)
	if s.Err() == nil {
		t.Fatal("subscription ended without error")
	}
}

func TestSubscribeLayersWithoutCache(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	track, _ := publishLayered(t, r, 2)
	_, err := SubscribeLayers(track, LayerConfig{}, func(cur *LayerCursor[other]) (*pipeline.Graph, error) { return pipeline.NewGraph(), nil })
	if !errors.Is(err, ErrNoCache) {
		t.Fatalf("SubscribeLayers = %v, want %v", err, ErrNoCache)
	}
}

func TestLayerCursorDrainsActiveBeforeSwitch(t *testing.T) {
	a := pipeline.NewCache(pipeline.CacheConfig{}, unitPolicy{})
	b := pipeline.NewCache(pipeline.CacheConfig{}, unitPolicy{})
	for _, c := range []*pipeline.Cache[unit]{a, b} {
		_ = c.Negotiate(fmtA{"a"})
	}
	cur := newLayerCursor([]*pipeline.Cache[unit]{a, b}, LayerConfig{}, 0, 0, false)
	defer func() { _ = cur.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	pull := func() (int, int) {
		t.Helper()
		p, err := cur.Pull(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer p.Release()
		l, _ := cur.Current()
		return p.Value().v, l
	}

	write(t, a, 1, true)
	if v, _ := pull(); v != 1 {
		t.Fatalf("got %d, want 1", v)
	}
	cur.SetTarget(1)
	write(t, a, 2, false)
	time.Sleep(time.Millisecond)
	write(t, b, 10, true)
	time.Sleep(time.Millisecond)
	write(t, a, 3, false)
	write(t, b, 11, false)
	for _, want := range [][2]int{{2, 0}, {10, 1}, {11, 1}} {
		if v, l := pull(); v != want[0] || l != want[1] {
			t.Fatalf("got %d of layer %d, want %d of layer %d", v, l, want[0], want[1])
		}
	}
}
