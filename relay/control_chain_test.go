package relay

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/mengelbart/mrtp"
)

func TestControlCrossesConverters(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	var bB, bC atomic.Int32
	addChain(r, &bB, &bC)
	track, _ := publishLayers(t, r, "lo", "hi")
	rec := &recorder{}
	SetUpstream(track, rec)
	col := thirdCollector()
	s, err := Subscribe(track, 1, pumpTo[third](col))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	derived := CacheOf[third](track, 1)
	if derived == nil {
		t.Fatal("derived cache not running")
	}

	// A request on a derived cache asks the publisher for its layer, whatever
	// layer the event names.
	if err := derived.Cursor().Control(mrtp.KeyFrameRequest{Layer: 0}); err != nil {
		t.Fatal(err)
	}
	// Rates are not forwarded, the layer demand carries them.
	err = derived.Cursor().Control(mrtp.TargetBitrate{Bps: 1000})
	if !errors.Is(err, mrtp.ErrUnsupportedControl) {
		t.Fatalf("TargetBitrate = %v, want unsupported", err)
	}
	rec.wantEvents(t,
		mrtp.LayerDemand{Layers: []mrtp.LayerWant{{}, {Wanted: true}}},
		mrtp.KeyFrameRequest{Layer: 1},
	)
}

func TestDemandOfDerivedSubscriptionsReachesPublisher(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	var bB, bC atomic.Int32
	addChain(r, &bB, &bC)
	track, _ := publishLayers(t, r, "lo", "hi")
	rec := &recorder{}
	SetUpstream(track, rec)

	s0, err := Subscribe(track, 0, pumpTo[third](thirdCollector()))
	if err != nil {
		t.Fatal(err)
	}
	s0.SetDemand(0, 500)
	s1, err := Subscribe(track, 1, pumpTo[third](thirdCollector()))
	if err != nil {
		t.Fatal(err)
	}
	s1.SetDemand(1, 2000)
	s1.Close()
	s0.Close()

	lw := func(w ...mrtp.LayerWant) mrtp.LayerDemand { return mrtp.LayerDemand{Layers: w} }
	rec.wantEvents(t,
		lw(mrtp.LayerWant{Wanted: true}, mrtp.LayerWant{}),
		lw(mrtp.LayerWant{Wanted: true, MaxBps: 500}, mrtp.LayerWant{}),
		lw(mrtp.LayerWant{Wanted: true, MaxBps: 500}, mrtp.LayerWant{Wanted: true}),
		lw(mrtp.LayerWant{Wanted: true, MaxBps: 500}, mrtp.LayerWant{Wanted: true, MaxBps: 2000}),
		lw(mrtp.LayerWant{Wanted: true, MaxBps: 500}, mrtp.LayerWant{}),
		lw(mrtp.LayerWant{}, mrtp.LayerWant{}),
	)
}

func TestControlReachesLinkedUpstreamsOfNativeCache(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	var bB, bC atomic.Int32
	addChain(r, &bB, &bC)
	track, caches := publishUnits(t, r)
	rec := &recorder{}
	caches.LinkControl(rec)
	s, err := Subscribe(track, 0, pumpTo[third](thirdCollector()))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := CacheOf[third](track, 0).Cursor().Control(mrtp.KeyFrameRequest{}); err != nil {
		t.Fatal(err)
	}
	got := rec.got()
	if len(got) == 0 || got[len(got)-1] != (mrtp.KeyFrameRequest{Layer: 0}) {
		t.Fatalf("events = %v", got)
	}
}
