package pipeline

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/mengelbart/mrtp/v2"
)

// controlled is a counter that records the control events it handles.
type controlled struct {
	*counter

	mu     sync.Mutex
	events []mrtp.ControlEvent
}

func (c *controlled) Control(e mrtp.ControlEvent) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, e)
	return nil
}

func (c *controlled) got() []mrtp.ControlEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.events)
}

// requester is a collector that sends a control event upstream on its first
// Write.
type requester struct {
	collector
	event mrtp.ControlEvent
	up    mrtp.Controllable
	err   error
	once  sync.Once
}

func (r *requester) LinkControl(up mrtp.Controllable) { r.up = up }

func (r *requester) Write(p mrtp.Packet[payload]) error {
	r.once.Do(func() {
		if r.up == nil {
			r.err = errors.New("requester was never linked")
			return
		}
		r.err = r.up.Control(r.event)
	})
	return r.collector.Write(p)
}

func TestControlThroughQueueAndPump(t *testing.T) {
	pool := newPayloadPool()
	src := &controlled{counter: newCounter(pool, 3)}
	q := NewQueue[payload](8, nil)
	pump := NewPump[payload]()
	sink := &requester{event: mrtp.KeyFrameRequest{}}

	g := NewGraph()
	must(t, g.Connect(src, q))
	must(t, g.Attach(q, pump))
	must(t, g.Connect(pump, sink))
	g.Terminal(pump)

	if err := g.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sink.err != nil {
		t.Fatal(sink.err)
	}
	if got := src.got(); !slices.Equal(got, []mrtp.ControlEvent{mrtp.KeyFrameRequest{}}) {
		t.Fatalf("source got %v", got)
	}
}

func TestControlWithoutControllableUpstream(t *testing.T) {
	q := NewQueue[payload](1, nil)
	if err := q.Control(mrtp.KeyFrameRequest{}); !errors.Is(err, mrtp.ErrUnsupportedControl) {
		t.Fatalf("Control = %v, want %v", err, mrtp.ErrUnsupportedControl)
	}
	pump := NewPump[payload]()
	must(t, pump.Attach(newList(newPayloadPool())))
	if err := pump.Control(mrtp.KeyFrameRequest{}); !errors.Is(err, mrtp.ErrUnsupportedControl) {
		t.Fatalf("Control = %v, want %v", err, mrtp.ErrUnsupportedControl)
	}
}

func TestTeeForwardsLowestBranchRate(t *testing.T) {
	src := &controlled{counter: newCounter(newPayloadPool(), 0)}
	tee := NewTee[payload]()
	a, b := &requester{}, &requester{}
	must(t, tee.AddOutput(a))
	must(t, tee.AddOutput(b))
	tee.LinkControl(src)

	must(t, a.up.Control(mrtp.TargetBitrate{Bps: 500}))
	must(t, b.up.Control(mrtp.TargetBitrate{Bps: 300}))
	must(t, a.up.Control(mrtp.TargetBitrate{Bps: 200}))
	must(t, b.up.Control(mrtp.TargetBitrate{Bps: 900}))
	must(t, b.up.Control(mrtp.KeyFrameRequest{}))

	want := []mrtp.ControlEvent{
		mrtp.TargetBitrate{Bps: 500},
		mrtp.TargetBitrate{Bps: 300},
		mrtp.TargetBitrate{Bps: 200},
		mrtp.TargetBitrate{Bps: 200},
		mrtp.KeyFrameRequest{},
	}
	if got := src.got(); !slices.Equal(got, want) {
		t.Fatalf("source got %v, want %v", got, want)
	}
}

func TestFunnelControlsEveryInput(t *testing.T) {
	pool := newPayloadPool()
	srcs := []*controlled{
		{counter: newCounter(pool, 2)},
		{counter: newCounter(pool, 2)},
	}
	funnel := NewFunnel[payload]()
	sink := &requester{event: mrtp.KeyFrameRequest{}}

	g := NewGraph()
	for _, src := range srcs {
		must(t, g.Connect(src, funnel.Input()))
		g.Terminal(src)
	}
	must(t, g.Connect(funnel, sink))

	if err := g.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sink.err != nil {
		t.Fatal(sink.err)
	}
	for i, src := range srcs {
		if got := src.got(); !slices.Equal(got, []mrtp.ControlEvent{mrtp.KeyFrameRequest{}}) {
			t.Fatalf("source %v got %v", i, got)
		}
	}
}

// controlledList is a list that records the control events it handles.
type controlledList struct {
	*list
	events []mrtp.ControlEvent
}

func (l *controlledList) Control(e mrtp.ControlEvent) error {
	l.events = append(l.events, e)
	return nil
}

func TestSchedulerControlsControllableInputs(t *testing.T) {
	pool := newPayloadPool()
	controllable := &controlledList{list: newList(pool)}
	s := NewScheduler[payload](Weights[payload]())
	s.AddInput(controllable)
	s.AddInput(newList(pool))

	if err := s.Control(mrtp.TargetBitrate{Bps: 100}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(controllable.events, []mrtp.ControlEvent{mrtp.TargetBitrate{Bps: 100}}) {
		t.Fatalf("input got %v", controllable.events)
	}

	plain := NewScheduler[payload](Weights[payload]())
	plain.AddInput(newList(pool))
	if err := plain.Control(mrtp.KeyFrameRequest{}); !errors.Is(err, mrtp.ErrUnsupportedControl) {
		t.Fatalf("Control = %v, want %v", err, mrtp.ErrUnsupportedControl)
	}
}

func TestTeeRemovingLowestBranchRaisesRate(t *testing.T) {
	src := &controlled{counter: newCounter(newPayloadPool(), 0)}
	tee := NewTee[payload]()
	a, b, c := &requester{}, &requester{}, &requester{}
	must(t, tee.AddOutput(a))
	must(t, tee.AddOutput(b))
	must(t, tee.AddOutput(c))
	tee.LinkControl(src)

	must(t, a.up.Control(mrtp.TargetBitrate{Bps: 200}))
	must(t, b.up.Control(mrtp.TargetBitrate{Bps: 600}))
	// c never asked for a rate, and b does not hold the lowest one, so neither
	// removal changes the rate.
	must(t, tee.RemoveOutput(c))
	must(t, tee.RemoveOutput(b))
	if err := b.up.Control(mrtp.TargetBitrate{Bps: 900}); !errors.Is(err, mrtp.ErrUnsupportedControl) {
		t.Fatalf("Control after removal = %v, want %v", err, mrtp.ErrUnsupportedControl)
	}
	must(t, tee.AddOutput(b))
	must(t, b.up.Control(mrtp.TargetBitrate{Bps: 900}))
	must(t, tee.RemoveOutput(a))

	want := []mrtp.ControlEvent{
		mrtp.TargetBitrate{Bps: 200},
		mrtp.TargetBitrate{Bps: 200},
		mrtp.TargetBitrate{Bps: 200},
		mrtp.TargetBitrate{Bps: 900},
	}
	if got := src.got(); !slices.Equal(got, want) {
		t.Fatalf("source got %v, want %v", got, want)
	}
	if err := tee.RemoveOutput(a); err == nil {
		t.Fatal("removing a branch twice succeeded")
	}
}

func TestTeeRemovedBranchNoLongerControls(t *testing.T) {
	src := &controlled{counter: newCounter(newPayloadPool(), 0)}
	tee := NewTee[payload]()
	a := &requester{}
	must(t, tee.AddOutput(a))
	tee.LinkControl(src)
	must(t, tee.RemoveOutput(a))
	if err := a.up.Control(mrtp.KeyFrameRequest{}); !errors.Is(err, mrtp.ErrUnsupportedControl) {
		t.Fatalf("Control = %v, want %v", err, mrtp.ErrUnsupportedControl)
	}
	if got := src.got(); len(got) != 0 {
		t.Fatalf("source got %v", got)
	}
}

// remover is a collector that removes itself from its tee on its first Write.
type remover struct {
	collector
	tee  *Tee[payload]
	once sync.Once
	err  error
}

func (r *remover) Write(p mrtp.Packet[payload]) error {
	r.once.Do(func() { r.err = r.tee.RemoveOutput(r) })
	return r.collector.Write(p)
}

func TestTeeBranchRemovesItselfDuringWrite(t *testing.T) {
	pool := newPayloadPool()
	src := newCounter(pool, 3)
	tee := NewTee[payload]()
	stays := &collector{}
	leaves := &remover{tee: tee}
	must(t, tee.AddOutput(stays))
	must(t, tee.AddOutput(leaves))

	g := NewGraph()
	must(t, g.Connect(src, tee))
	g.Terminal(src)
	if err := g.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if leaves.err != nil {
		t.Fatal(leaves.err)
	}
	if got := leaves.values(); !slices.Equal(got, []int{0}) {
		t.Fatalf("removed branch got %v", got)
	}
	if got := stays.values(); !slices.Equal(got, []int{0, 1, 2}) {
		t.Fatalf("remaining branch got %v", got)
	}
	if pool.Outstanding() != 0 {
		t.Fatalf("%v packets were never released", pool.Outstanding())
	}
}
