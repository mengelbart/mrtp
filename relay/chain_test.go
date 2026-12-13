package relay

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/mengelbart/mrtp"
	"github.com/mengelbart/mrtp/pipeline"
)

type third struct{ v int }

type thirdPolicy struct{}

func (thirdPolicy) StartsGroup(*third) bool { return false }
func (thirdPolicy) Size(*third) int         { return 1 }

var thirdPool = pipeline.NewPool(func() *third { return &third{} }, nil)

// adder converts units by adding a constant.
type adder[F, T any] struct {
	pipeline.UpControl
	pool *pipeline.Pool[T]
	get  func(*F) int
	set  func(*T, int)
	add  int
	name string
	down mrtp.Sink[T]
}

func (c *adder[F, T]) Negotiate(mrtp.Format) error { return nil }
func (c *adder[F, T]) Format() mrtp.Format         { return fmtA{c.name} }
func (c *adder[F, T]) Connect(s mrtp.Sink[T]) error {
	c.down = s
	return nil
}
func (c *adder[F, T]) Write(p mrtp.Packet[F]) error {
	o := c.pool.Get()
	c.set(o.Value(), c.get(p.Value())+c.add)
	p.Release()
	return c.down.Write(o)
}
func (c *adder[F, T]) EndOfStream() error { return c.down.EndOfStream() }
func (c *adder[F, T]) Close() error       { return nil }

func addConv[F, T any](r *Relay, built *atomic.Int32, p pipeline.CachePolicy[T], pool *pipeline.Pool[T], get func(*F) int, set func(*T, int), add int, name string) {
	AddConverter(r, Converter[F, T]{
		Build: func(_ int, cur *pipeline.CacheCursor[F]) (*pipeline.Graph, *pipeline.Cache[T], error) {
			built.Add(1)
			out := pipeline.NewCache(pipeline.CacheConfig{}, p)
			_ = out.Negotiate(fmtA{name})
			g := pipeline.NewGraph()
			pump := pipeline.NewPump[F]()
			conv := &adder[F, T]{pool: pool, get: get, set: set, add: add, name: name}
			if err := errors.Join(g.Attach(cur, pump), g.Connect[F](pump, conv), g.Connect[T](conv, out)); err != nil {
				return nil, nil, err
			}
			return g, out, nil
		},
	})
}

// addChain registers unit -> other (+100) and other -> third (+1000).
func addChain(r *Relay, builtB, builtC *atomic.Int32) {
	addConv(r, builtB, otherPolicy{}, otherPool, func(u *unit) int { return u.v }, func(o *other, v int) { o.v = v }, 100, "other")
	addConv(r, builtC, thirdPolicy{}, thirdPool, func(o *other) int { return o.v }, func(t *third, v int) { t.v = v }, 1000, "third")
}

func thirdCollector() *collector[third] {
	return newCollector[third](func(t *third) int { return t.v }, nil)
}

func otherCollector() *collector[other] {
	return newCollector[other](func(o *other) int { return o.v }, nil)
}

func TestChainDerivesOverTwoHops(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	var bB, bC atomic.Int32
	addChain(r, &bB, &bC)
	track, c := publishUnits(t, r)
	col := thirdCollector()
	s, err := Subscribe(track, 0, pumpTo[third](col))
	if err != nil {
		t.Fatal(err)
	}
	if CacheOf[other](track, 0) == nil || CacheOf[third](track, 0) == nil {
		t.Fatal("chain caches not running")
	}
	write(t, c, 1, true)
	if got := col.waitFor(t, 1); got[0] != 1101 {
		t.Fatalf("got %v, want 1101", got)
	}
	s.Close()
	if CacheOf[other](track, 0) != nil || CacheOf[third](track, 0) != nil {
		t.Fatal("chain still runs without subscribers")
	}
}

func TestChainPrefersShortestPath(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	var bB, bC, bD atomic.Int32
	addChain(r, &bB, &bC)
	addConv(r, &bD, thirdPolicy{}, thirdPool, func(u *unit) int { return u.v }, func(t *third, v int) { t.v = v }, 7, "third")
	track, c := publishUnits(t, r)
	col := thirdCollector()
	if _, err := Subscribe(track, 0, pumpTo[third](col)); err != nil {
		t.Fatal(err)
	}
	if CacheOf[other](track, 0) != nil || bB.Load() != 0 {
		t.Fatal("longer path used")
	}
	write(t, c, 1, true)
	if got := col.waitFor(t, 1); got[0] != 8 {
		t.Fatalf("got %v, want 8", got)
	}
}

func TestChainSharesIntermediate(t *testing.T) {
	for _, order := range []string{"direct first", "branch first"} {
		t.Run(order, func(t *testing.T) {
			r := New(Config{})
			defer func() { _ = r.Close() }()
			var bB, bC atomic.Int32
			addChain(r, &bB, &bC)
			track, c := publishUnits(t, r)
			colB, colC := otherCollector(), thirdCollector()
			var sB, sC *Subscription
			var err error
			if order == "direct first" {
				sB, err = Subscribe(track, 0, pumpTo[other](colB))
				if err == nil {
					sC, err = Subscribe(track, 0, pumpTo[third](colC))
				}
			} else {
				sC, err = Subscribe(track, 0, pumpTo[third](colC))
				if err == nil {
					sB, err = Subscribe(track, 0, pumpTo[other](colB))
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if bB.Load() != 1 || bC.Load() != 1 {
				t.Fatalf("built %d B and %d C, want 1 each", bB.Load(), bC.Load())
			}
			write(t, c, 1, true)
			colB.waitFor(t, 1)
			colC.waitFor(t, 1)

			// Close the downstream first, then the intermediate is
			// still held by its subscriber.
			sC.Close()
			if CacheOf[third](track, 0) != nil || CacheOf[other](track, 0) == nil {
				t.Fatal("closing the C subscriber must stop only C")
			}
			sB.Close()
			if CacheOf[other](track, 0) != nil {
				t.Fatal("B still runs without holders")
			}
		})
	}
}

func TestChainIntermediateOutlivesDirectSubscriber(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	var bB, bC atomic.Int32
	addChain(r, &bB, &bC)
	track, c := publishUnits(t, r)
	colB, colC := otherCollector(), thirdCollector()
	sB, err := Subscribe(track, 0, pumpTo[other](colB))
	if err != nil {
		t.Fatal(err)
	}
	sC, err := Subscribe(track, 0, pumpTo[third](colC))
	if err != nil {
		t.Fatal(err)
	}
	sB.Close()
	if CacheOf[other](track, 0) == nil {
		t.Fatal("B stopped while C reads it")
	}
	write(t, c, 1, true)
	if got := colC.waitFor(t, 1); got[0] != 1101 {
		t.Fatalf("got %v, want 1101", got)
	}
	sC.Close()
	if CacheOf[other](track, 0) != nil || CacheOf[third](track, 0) != nil {
		t.Fatal("chain still runs without holders")
	}
	if _, err := Subscribe(track, 0, pumpTo[third](colC)); err != nil || bB.Load() != 2 || bC.Load() != 2 {
		t.Fatalf("resubscribe = %v, built %d and %d", err, bB.Load(), bC.Load())
	}
}

func TestChainSurvivesFormatChange(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	var bB, bC atomic.Int32
	addChain(r, &bB, &bC)
	track, c := publishUnits(t, r)
	colB, colC := otherCollector(), thirdCollector()
	sC, err := Subscribe(track, 0, pumpTo[third](colC))
	if err != nil {
		t.Fatal(err)
	}
	sB, err := Subscribe(track, 0, pumpTo[other](colB))
	if err != nil {
		t.Fatal(err)
	}
	write(t, c, 1, true)
	colC.waitFor(t, 1)
	colB.waitFor(t, 1)
	_ = c.Negotiate(fmtA{"b"})
	write(t, c, 2, true)
	if got := colC.waitFor(t, 2); got[1] != 1102 {
		t.Fatalf("C got %v after the format change", got)
	}
	if got := colB.waitFor(t, 2); got[1] != 102 {
		t.Fatalf("B got %v after the format change", got)
	}
	write(t, c, 3, true)
	if got := colC.waitFor(t, 3); got[2] != 1103 {
		t.Fatalf("C got %v", got)
	}
	for _, s := range []*Subscription{sB, sC} {
		select {
		case <-s.Done():
			t.Fatalf("subscription ended with %v", s.Err())
		default:
		}
	}
	if bB.Load() != 2 || bC.Load() != 2 {
		t.Fatalf("built %d B and %d C, want 2 each", bB.Load(), bC.Load())
	}
	sC.Close()
	if CacheOf[third](track, 0) != nil || CacheOf[other](track, 0) == nil {
		t.Fatal("holders wrong after the rebuild")
	}
	sB.Close()
	if CacheOf[other](track, 0) != nil {
		t.Fatal("replacement of B runs without holders")
	}
}

func TestChainFormatChangeWithOnlyDownstreamSubscriber(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	var bB, bC atomic.Int32
	addChain(r, &bB, &bC)
	track, c := publishUnits(t, r)
	colC := thirdCollector()
	sC, err := Subscribe(track, 0, pumpTo[third](colC))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		write(t, c, i, true)
		colC.waitFor(t, i+1)
		_ = c.Negotiate(fmtA{string(rune('b' + i))})
	}
	write(t, c, 10, true)
	if got := colC.waitFor(t, 4); got[3] != 1110 {
		t.Fatalf("got %v", got)
	}
	sC.Close()
	if CacheOf[other](track, 0) != nil || CacheOf[third](track, 0) != nil {
		t.Fatal("chain still runs without holders")
	}
}

func TestChainEndsWithTrack(t *testing.T) {
	r := New(Config{})
	defer func() { _ = r.Close() }()
	var bB, bC atomic.Int32
	addChain(r, &bB, &bC)
	track, c := publishUnits(t, r)
	colB, colC := otherCollector(), thirdCollector()
	sC, err := Subscribe(track, 0, pumpTo[third](colC))
	if err != nil {
		t.Fatal(err)
	}
	sB, err := Subscribe(track, 0, pumpTo[other](colB))
	if err != nil {
		t.Fatal(err)
	}
	write(t, c, 1, true)
	colC.waitFor(t, 1)
	track.Unpublish()
	waitDone(t, sC)
	waitDone(t, sB)
	if sC.Err() != nil || sB.Err() != nil {
		t.Fatalf("Err = %v, %v", sC.Err(), sB.Err())
	}
}
