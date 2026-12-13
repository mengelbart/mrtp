package relay

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/mengelbart/mrtp"
	"github.com/mengelbart/mrtp/pipeline"
)

type unit struct {
	v   int
	key bool
}

type unitPolicy struct{}

func (unitPolicy) StartsGroup(u *unit) bool { return u.key }
func (unitPolicy) Size(*unit) int           { return 1 }

type other struct{ v int }

type otherPolicy struct{}

func (otherPolicy) StartsGroup(*other) bool { return false }
func (otherPolicy) Size(*other) int         { return 1 }

type fmtA struct{ name string }

func (f fmtA) String() string { return f.name }

var (
	unitPool  = pipeline.NewPool(func() *unit { return &unit{} }, nil)
	otherPool = pipeline.NewPool(func() *other { return &other{} }, nil)
)

func write(t *testing.T, c *pipeline.Cache[unit], v int, key bool) {
	t.Helper()
	p := unitPool.Get()
	*p.Value() = unit{v: v, key: key}
	if err := c.Write(p); err != nil {
		t.Fatal(err)
	}
}

// collector is a sink that records values and accepts a fixed set of formats.
type collector[T any] struct {
	value  func(*T) int
	accept func(mrtp.Format) bool

	mu      sync.Mutex
	got     []int
	formats []mrtp.Format
	eos     bool
	changed chan struct{}
}

func newCollector[T any](value func(*T) int, accept func(mrtp.Format) bool) *collector[T] {
	return &collector[T]{value: value, accept: accept, changed: make(chan struct{}, 100)}
}

func (c *collector[T]) Negotiate(f mrtp.Format) error {
	if c.accept != nil && !c.accept(f) {
		return fmt.Errorf("format %v rejected", f)
	}
	c.mu.Lock()
	c.formats = append(c.formats, f)
	c.mu.Unlock()
	return nil
}

func (c *collector[T]) Write(p mrtp.Packet[T]) error {
	c.mu.Lock()
	c.got = append(c.got, c.value(p.Value()))
	c.mu.Unlock()
	p.Release()
	c.changed <- struct{}{}
	return nil
}

func (c *collector[T]) EndOfStream() error {
	c.mu.Lock()
	c.eos = true
	c.mu.Unlock()
	c.changed <- struct{}{}
	return nil
}

func (c *collector[T]) Close() error { return nil }

func (c *collector[T]) waitFor(t *testing.T, n int) []int {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		c.mu.Lock()
		got := append([]int(nil), c.got...)
		c.mu.Unlock()
		if len(got) >= n {
			return got
		}
		select {
		case <-c.changed:
		case <-deadline:
			t.Fatalf("got %v, want %d values", got, n)
		}
	}
}

// pumpTo builds cursor -> Pump -> sink.
func pumpTo[T any](sink mrtp.Sink[T]) Build[T] {
	return func(cur *pipeline.CacheCursor[T]) (*pipeline.Graph, error) {
		g := pipeline.NewGraph()
		pump := pipeline.NewPump[T]()
		if err := g.Attach(cur, pump); err != nil {
			return nil, err
		}
		if err := g.Connect(pump, sink); err != nil {
			return nil, err
		}
		return g, nil
	}
}

func publishUnits(t *testing.T, r *Relay) (*Track, *pipeline.Cache[unit]) {
	t.Helper()
	track, err := openSession(t, r).Publish(TrackInfo{Name: TrackName{Namespace: "ns", Name: "t"}})
	if err != nil {
		t.Fatal(err)
	}
	c := pipeline.NewCache(pipeline.CacheConfig{}, unitPolicy{})
	_ = c.Negotiate(fmtA{"a"})
	if err := SetCache(track, 0, c); err != nil {
		t.Fatal(err)
	}
	return track, c
}

func waitDone(t *testing.T, s *Subscription) {
	t.Helper()
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("subscription did not end")
	}
}

func TestSubscribeReadsNativeCache(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	track, c := publishUnits(t, r)
	if CacheOf[unit](track, 0) != c || CacheOf[other](track, 0) != nil {
		t.Fatal("CacheOf does not return the native cache by unit")
	}
	if err := SetCache(track, 0, c); !errors.Is(err, ErrCacheExists) {
		t.Fatalf("second SetCache = %v, want %v", err, ErrCacheExists)
	}
	if err := SetCache(track, 1, c); !errors.Is(err, ErrNoLayer) {
		t.Fatalf("SetCache of layer 1 = %v, want %v", err, ErrNoLayer)
	}
	write(t, c, 1, true)
	write(t, c, 2, false)
	write(t, c, 3, true)

	col := newCollector[unit](func(u *unit) int { return u.v }, nil)
	s, err := Subscribe(track, 0, pumpTo[unit](col))
	if err != nil {
		t.Fatal(err)
	}
	write(t, c, 4, false)
	if got := col.waitFor(t, 2); got[0] != 3 || got[1] != 4 {
		t.Fatalf("got %v, want to start at the newest group", got)
	}

	track.Unpublish()
	waitDone(t, s)
	if s.Err() != nil {
		t.Fatalf("Err = %v after unpublish, want nil", s.Err())
	}
	if _, err := Subscribe(track, 0, pumpTo[unit](col)); !errors.Is(err, ErrUnpublished) {
		t.Fatalf("Subscribe after unpublish = %v, want %v", err, ErrUnpublished)
	}
}

func TestSubscriptionResubscribesOnFormatChange(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	track, c := publishUnits(t, r)
	col := newCollector[unit](func(u *unit) int { return u.v }, nil)
	s, err := Subscribe(track, 0, pumpTo[unit](col))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	write(t, c, 1, true)
	col.waitFor(t, 1)
	_ = c.Negotiate(fmtA{"b"})
	write(t, c, 2, false)
	if got := col.waitFor(t, 2); got[1] != 2 {
		t.Fatalf("got %v after the format change", got)
	}
	col.mu.Lock()
	formats := append([]mrtp.Format(nil), col.formats...)
	col.mu.Unlock()
	if len(formats) != 2 || formats[1] != (fmtA{"b"}) {
		t.Fatalf("negotiated %v, want a then b", formats)
	}
}

func TestSubscriptionEndsOnRejectedFormat(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	track, c := publishUnits(t, r)
	col := newCollector[unit](func(u *unit) int { return u.v }, func(f mrtp.Format) bool { return f == fmtA{"a"} })
	s, err := Subscribe(track, 0, pumpTo[unit](col))
	if err != nil {
		t.Fatal(err)
	}
	write(t, c, 1, true)
	col.waitFor(t, 1)
	_ = c.Negotiate(fmtA{"b"})
	write(t, c, 2, true)
	waitDone(t, s)
	if s.Err() == nil {
		t.Fatal("subscription that rejects the new format ended without error")
	}
}

// toOther converts units to others, adding 100.
type toOther struct {
	pool *pipeline.Pool[other]
	down mrtp.Sink[other]
}

func (c *toOther) Negotiate(mrtp.Format) error { return nil }
func (c *toOther) Format() mrtp.Format         { return fmtA{"other"} }
func (c *toOther) Connect(s mrtp.Sink[other]) error {
	c.down = s
	return nil
}
func (c *toOther) Write(p mrtp.Packet[unit]) error {
	o := c.pool.Get()
	o.Value().v = p.Value().v + 100
	p.Release()
	return c.down.Write(o)
}
func (c *toOther) EndOfStream() error { return c.down.EndOfStream() }
func (c *toOther) Close() error       { return nil }

func TestConverterBranchRunsWhileSubscribed(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	var built int
	AddConverter(r, Converter[unit, other]{
		Build: func(_ int, cur *pipeline.CacheCursor[unit]) (*pipeline.Graph, *pipeline.Cache[other], error) {
			built++
			out := pipeline.NewCache(pipeline.CacheConfig{}, otherPolicy{})
			_ = out.Negotiate(fmtA{"other"})
			g := pipeline.NewGraph()
			pump := pipeline.NewPump[unit]()
			conv := &toOther{pool: otherPool}
			if err := errors.Join(g.Attach(cur, pump), g.Connect[unit](pump, conv), g.Connect[other](conv, out)); err != nil {
				return nil, nil, err
			}
			return g, out, nil
		},
	})
	track, c := publishUnits(t, r)
	if _, err := Subscribe(track, 0, pumpTo[unit](newCollector[unit](func(u *unit) int { return u.v }, nil))); err != nil {
		t.Fatal(err)
	}

	cols := []*collector[other]{
		newCollector[other](func(o *other) int { return o.v }, nil),
		newCollector[other](func(o *other) int { return o.v }, nil),
	}
	var subs []*Subscription
	for _, col := range cols {
		s, err := Subscribe(track, 0, pumpTo[other](col))
		if err != nil {
			t.Fatal(err)
		}
		subs = append(subs, s)
	}
	if built != 1 || CacheOf[other](track, 0) == nil {
		t.Fatalf("built %d branches, want one shared", built)
	}
	write(t, c, 1, true)
	for _, col := range cols {
		if got := col.waitFor(t, 1); got[0] != 101 {
			t.Fatalf("got %v, want the converted value", got)
		}
	}
	subs[0].Close()
	if CacheOf[other](track, 0) == nil {
		t.Fatal("branch stopped with a subscriber left")
	}
	subs[1].Close()
	if CacheOf[other](track, 0) != nil {
		t.Fatal("branch still runs without subscribers")
	}
	if _, err := Subscribe(track, 0, pumpTo[other](cols[0])); err != nil || built != 2 {
		t.Fatalf("Subscribe after the branch stopped = %v, built %d", err, built)
	}
}

func TestSubscribeWithoutCache(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	track, _ := publishUnits(t, r)
	if _, err := Subscribe(track, 0, pumpTo[other](newCollector[other](func(o *other) int { return o.v }, nil))); !errors.Is(err, ErrNoCache) {
		t.Fatalf("Subscribe = %v, want %v", err, ErrNoCache)
	}
}

func addToOther(r *Relay, built *int) {
	AddConverter(r, Converter[unit, other]{
		Build: func(_ int, cur *pipeline.CacheCursor[unit]) (*pipeline.Graph, *pipeline.Cache[other], error) {
			*built++
			out := pipeline.NewCache(pipeline.CacheConfig{}, otherPolicy{})
			_ = out.Negotiate(fmtA{"other"})
			g := pipeline.NewGraph()
			pump := pipeline.NewPump[unit]()
			conv := &toOther{pool: otherPool}
			if err := errors.Join(g.Attach(cur, pump), g.Connect[unit](pump, conv), g.Connect[other](conv, out)); err != nil {
				return nil, nil, err
			}
			return g, out, nil
		},
	})
}

func TestConverterBranchSurvivesFormatChange(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	var built int
	addToOther(r, &built)
	track, c := publishUnits(t, r)
	col := newCollector[other](func(o *other) int { return o.v }, nil)
	s, err := Subscribe(track, 0, pumpTo[other](col))
	if err != nil {
		t.Fatal(err)
	}
	write(t, c, 1, true)
	col.waitFor(t, 1)
	_ = c.Negotiate(fmtA{"b"})
	write(t, c, 2, false)
	if got := col.waitFor(t, 2); got[1] != 102 {
		t.Fatalf("got %v after the format change", got)
	}
	write(t, c, 3, true)
	if got := col.waitFor(t, 3); got[2] != 103 {
		t.Fatalf("got %v, want the converted value", got)
	}
	select {
	case <-s.Done():
		t.Fatalf("subscription ended with %v", s.Err())
	default:
	}
	if built != 2 {
		t.Fatalf("built %d branches, want 2", built)
	}

	s.Close()
	if CacheOf[other](track, 0) != nil {
		t.Fatal("replacement branch still runs without subscribers")
	}
	track.Unpublish()
}

// failingToOther is a converter element that fails on every packet.
type failingToOther struct{ toOther }

var errConvert = errors.New("convert failed")

func (*failingToOther) Write(p mrtp.Packet[unit]) error {
	p.Release()
	return errConvert
}

func TestConverterBranchFailureEndsSubscriptions(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	AddConverter(r, Converter[unit, other]{
		Build: func(_ int, cur *pipeline.CacheCursor[unit]) (*pipeline.Graph, *pipeline.Cache[other], error) {
			out := pipeline.NewCache(pipeline.CacheConfig{}, otherPolicy{})
			_ = out.Negotiate(fmtA{"other"})
			g := pipeline.NewGraph()
			pump := pipeline.NewPump[unit]()
			conv := &failingToOther{}
			if err := errors.Join(g.Attach(cur, pump), g.Connect[unit](pump, conv), g.Connect[other](conv, out)); err != nil {
				return nil, nil, err
			}
			return g, out, nil
		},
	})
	track, c := publishUnits(t, r)
	s, err := Subscribe(track, 0, pumpTo[other](newCollector[other](func(o *other) int { return o.v }, nil)))
	if err != nil {
		t.Fatal(err)
	}
	write(t, c, 1, true)
	waitDone(t, s)
	if err := s.Err(); !errors.Is(err, errConvert) {
		t.Fatalf("Err = %v, want %v", err, errConvert)
	}
}

func TestConverterBranchEndsWithTrack(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	var built int
	addToOther(r, &built)
	track, c := publishUnits(t, r)
	col := newCollector[other](func(o *other) int { return o.v }, nil)
	s, err := Subscribe(track, 0, pumpTo[other](col))
	if err != nil {
		t.Fatal(err)
	}
	write(t, c, 1, true)
	col.waitFor(t, 1)
	track.Unpublish()
	waitDone(t, s)
	if s.Err() != nil || built != 1 {
		t.Fatalf("Err = %v, built %d", s.Err(), built)
	}
}
