package relay

import (
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mengelbart/mrtp"
	"github.com/mengelbart/mrtp/pipeline"
)

// recorder is an upstream that records its control events.
type recorder struct {
	mu     sync.Mutex
	events []mrtp.ControlEvent
	err    error
}

func (r *recorder) Control(e mrtp.ControlEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
	return r.err
}

func (r *recorder) got() []mrtp.ControlEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]mrtp.ControlEvent(nil), r.events...)
}

func (r *recorder) wantEvents(t *testing.T, want ...mrtp.ControlEvent) {
	t.Helper()
	got := r.got()
	if len(got) != len(want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	for i := range want {
		if ld, ok := want[i].(mrtp.LayerDemand); ok {
			g, ok := got[i].(mrtp.LayerDemand)
			if !ok || len(g.Layers) != len(ld.Layers) {
				t.Fatalf("events = %v, want %v", got, want)
			}
			for j := range ld.Layers {
				if g.Layers[j] != ld.Layers[j] {
					t.Fatalf("events = %v, want %v", got, want)
				}
			}
			continue
		}
		if got[i] != want[i] {
			t.Fatalf("events = %v, want %v", got, want)
		}
	}
}

func publishLayers(t *testing.T, r *Relay, layers ...string) (*Track, []*pipeline.Cache[unit]) {
	t.Helper()
	track, err := openSession(t, r).Publish(TrackInfo{Name: TrackName{Namespace: "ns", Name: "t"}, Layers: layers})
	if err != nil {
		t.Fatal(err)
	}
	var caches []*pipeline.Cache[unit]
	for i := range max(len(layers), 1) {
		c := pipeline.NewCache(pipeline.CacheConfig{}, unitPolicy{})
		_ = c.Negotiate(fmtA{"a"})
		if err := SetCache(track, i, c); err != nil {
			t.Fatal(err)
		}
		caches = append(caches, c)
	}
	return track, caches
}

func TestKeyFramesAreCoalescedPerLayer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(Config{KeyframeInterval: time.Second})
		defer func() { _ = r.Close() }()
		track, caches := publishLayers(t, r, "lo", "hi")
		rec := &recorder{}
		SetUpstream(track, rec)
		lo, hi := caches[0].Cursor(), caches[1].Cursor()

		for range 3 {
			if err := lo.Control(mrtp.KeyFrameRequest{}); err != nil {
				t.Fatal(err)
			}
		}
		rec.wantEvents(t, mrtp.KeyFrameRequest{Layer: 0})
		if err := hi.Control(mrtp.KeyFrameRequest{Layer: 5}); err != nil {
			t.Fatal(err)
		}
		rec.wantEvents(t, mrtp.KeyFrameRequest{Layer: 0}, mrtp.KeyFrameRequest{Layer: 1})

		write(t, caches[0], 1, true)
		_ = lo.Control(mrtp.KeyFrameRequest{})
		write(t, caches[0], 2, false)
		_ = lo.Control(mrtp.KeyFrameRequest{})
		rec.wantEvents(t, mrtp.KeyFrameRequest{Layer: 0}, mrtp.KeyFrameRequest{Layer: 1}, mrtp.KeyFrameRequest{Layer: 0})
		write(t, caches[0], 3, true)
		_ = lo.Control(mrtp.KeyFrameRequest{})
		rec.wantEvents(t, mrtp.KeyFrameRequest{Layer: 0}, mrtp.KeyFrameRequest{Layer: 1}, mrtp.KeyFrameRequest{Layer: 0}, mrtp.KeyFrameRequest{Layer: 0})

		time.Sleep(time.Second)
		_ = hi.Control(mrtp.KeyFrameRequest{})
		rec.wantEvents(t, mrtp.KeyFrameRequest{Layer: 0}, mrtp.KeyFrameRequest{Layer: 1}, mrtp.KeyFrameRequest{Layer: 0}, mrtp.KeyFrameRequest{Layer: 0}, mrtp.KeyFrameRequest{Layer: 1})
	})
}

func TestOversizeGroupRequestsKeyFrame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(Config{KeyframeInterval: time.Second})
		defer func() { _ = r.Close() }()
		track, err := openSession(t, r).Publish(TrackInfo{Name: TrackName{Namespace: "ns", Name: "t"}})
		if err != nil {
			t.Fatal(err)
		}
		c := pipeline.NewCache(pipeline.CacheConfig{MaxBytes: 4}, unitPolicy{})
		if err := SetCache(track, 0, c); err != nil {
			t.Fatal(err)
		}
		rec := &recorder{}
		SetUpstream(track, rec)

		write(t, c, 1, true)
		write(t, c, 2, false)
		rec.wantEvents(t)
		write(t, c, 3, false)
		write(t, c, 4, false)
		rec.wantEvents(t, mrtp.KeyFrameRequest{Layer: 0})
		// The group is trimmed, and requests repeat after the interval.
		write(t, c, 5, false)
		time.Sleep(time.Second)
		write(t, c, 6, false)
		rec.wantEvents(t, mrtp.KeyFrameRequest{Layer: 0}, mrtp.KeyFrameRequest{Layer: 0})
		write(t, c, 7, true)
		rec.wantEvents(t, mrtp.KeyFrameRequest{Layer: 0}, mrtp.KeyFrameRequest{Layer: 0})
	})
}

func TestKeyFrameRequestFailureIsNotPending(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	track, c := publishUnits(t, r)
	rec := &recorder{err: mrtp.UnsupportedControl(mrtp.KeyFrameRequest{})}
	SetUpstream(track, rec)
	cur := c.Cursor()
	for range 2 {
		if err := cur.Control(mrtp.KeyFrameRequest{}); !errors.Is(err, mrtp.ErrUnsupportedControl) {
			t.Fatalf("Control = %v, want %v", err, mrtp.ErrUnsupportedControl)
		}
	}
	if n := len(rec.got()); n != 2 {
		t.Fatalf("%d requests reached the upstream, want 2", n)
	}
}

func TestRateRequestsAreNotForwarded(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	track, c := publishUnits(t, r)
	rec := &recorder{}
	SetUpstream(track, rec)
	if err := c.Cursor().Control(mrtp.TargetBitrate{Bps: 1}); !errors.Is(err, mrtp.ErrUnsupportedControl) {
		t.Fatalf("Control = %v, want %v", err, mrtp.ErrUnsupportedControl)
	}
	rec.wantEvents(t)
}

func TestControlFallsBackToLinkedUpstreams(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	track, c := publishUnits(t, r)
	rec := &recorder{}
	c.LinkControl(rec)
	if err := c.Cursor().Control(mrtp.KeyFrameRequest{}); err != nil {
		t.Fatal(err)
	}
	rec.wantEvents(t, mrtp.KeyFrameRequest{Layer: 0})

	s, err := Subscribe(track, 0, pumpTo[unit](newCollector[unit](func(u *unit) int { return u.v }, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n := len(rec.got()); n != 2 {
		t.Fatalf("events = %v, want a demand after the keyframe request", rec.got())
	}
}

func TestBranchControlReachesTrack(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	var cur *pipeline.CacheCursor[unit]
	AddConverter(r, Converter[unit, other]{
		Build: func(_ int, c *pipeline.CacheCursor[unit]) (*pipeline.Graph, *pipeline.Cache[other], error) {
			cur = c
			out := pipeline.NewCache(pipeline.CacheConfig{}, otherPolicy{})
			_ = out.Negotiate(fmtA{"other"})
			g := pipeline.NewGraph()
			pump := pipeline.NewPump[unit]()
			conv := &toOther{pool: otherPool}
			if err := errors.Join(g.Attach(c, pump), g.Connect[unit](pump, conv), g.Connect[other](conv, out)); err != nil {
				return nil, nil, err
			}
			return g, out, nil
		},
	})
	track, _ := publishUnits(t, r)
	rec := &recorder{}
	SetUpstream(track, rec)
	s, err := Subscribe(track, 0, pumpTo[other](newCollector[other](func(o *other) int { return o.v }, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := cur.Control(mrtp.KeyFrameRequest{}); err != nil {
		t.Fatal(err)
	}
	rec.wantEvents(t, mrtp.LayerDemand{Layers: []mrtp.LayerWant{{Wanted: true}}}, mrtp.KeyFrameRequest{Layer: 0})
}

func TestDemandAggregation(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	track, _ := publishLayers(t, r, "lo", "hi")
	rec := &recorder{}
	SetUpstream(track, rec)
	rec.wantEvents(t)
	build := pumpTo[unit](newCollector[unit](func(u *unit) int { return u.v }, nil))

	lo, err := Subscribe(track, 0, build)
	if err != nil {
		t.Fatal(err)
	}
	lo.SetDemand(0, 1000)
	hi, err := Subscribe(track, 1, build)
	if err != nil {
		t.Fatal(err)
	}
	hi.SetDemand(1, 5000)
	hi.SetDemand(1, 5000)
	both, err := Subscribe(track, 0, build)
	if err != nil {
		t.Fatal(err)
	}
	both.SetDemand(0, 400)
	lo.SetDemand(0, 1000)
	lo.SetDemand(7, 1)

	want := func(l0, l1 mrtp.LayerWant) mrtp.ControlEvent {
		return mrtp.LayerDemand{Layers: []mrtp.LayerWant{l0, l1}}
	}
	rec.wantEvents(t,
		want(mrtp.LayerWant{Wanted: true}, mrtp.LayerWant{}),
		want(mrtp.LayerWant{Wanted: true, MaxBps: 1000}, mrtp.LayerWant{}),
		want(mrtp.LayerWant{Wanted: true, MaxBps: 1000}, mrtp.LayerWant{Wanted: true}),
		want(mrtp.LayerWant{Wanted: true, MaxBps: 1000}, mrtp.LayerWant{Wanted: true, MaxBps: 5000}),
		want(mrtp.LayerWant{Wanted: true}, mrtp.LayerWant{Wanted: true, MaxBps: 5000}),
		want(mrtp.LayerWant{Wanted: true, MaxBps: 1000}, mrtp.LayerWant{Wanted: true, MaxBps: 5000}),
	)

	n := len(rec.got())
	lo.Close()
	both.SetDemand(1, 300)
	hi.Close()
	both.Close()
	got := rec.got()[n:]
	if len(got) == 0 {
		t.Fatal("no demand sent after the subscriptions ended")
	}
	last := got[len(got)-1].(mrtp.LayerDemand)
	if last.Layers[0].Wanted || last.Layers[1].Wanted {
		t.Fatalf("last demand = %v, want nothing wanted", last)
	}
}

func TestDemandDropsEndedSubscription(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	track, _ := publishUnits(t, r)
	rec := &recorder{}
	SetUpstream(track, rec)
	s, err := Subscribe(track, 0, pumpTo[unit](newCollector[unit](func(u *unit) int { return u.v }, nil)))
	if err != nil {
		t.Fatal(err)
	}
	track.Unpublish()
	waitDone(t, s)
	deadline := time.Now().Add(5 * time.Second)
	for len(rec.got()) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("events = %v, want a demand without subscribers", rec.got())
		}
		time.Sleep(time.Millisecond)
	}
	rec.wantEvents(t, mrtp.LayerDemand{Layers: []mrtp.LayerWant{{Wanted: true}}}, mrtp.LayerDemand{Layers: []mrtp.LayerWant{{}}})
}

func TestDemandReachesLinkedUpstream(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	track, c := publishUnits(t, r)
	rec := &recorder{}
	c.LinkControl(rec)
	s, err := Subscribe(track, 0, pumpTo[unit](newCollector[unit](func(u *unit) int { return u.v }, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.SetDemand(0, 800)
	rec.wantEvents(t,
		mrtp.LayerDemand{Layers: []mrtp.LayerWant{{Wanted: true}}},
		mrtp.LayerDemand{Layers: []mrtp.LayerWant{{Wanted: true, MaxBps: 800}}},
	)
}
