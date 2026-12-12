package pipeline

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// terminalGraph is one counter feeding one collector, ended by the counter.
func terminalGraph(t *testing.T, n int) (*Graph, *collector) {
	t.Helper()
	pool := newPayloadPool()
	src := newCounter(pool, n)
	sink := &collector{}
	g := NewGraph()
	must(t, g.Connect(src, sink))
	g.Terminal(src)
	return g, sink
}

func TestRunnerEndsWithATerminalGraph(t *testing.T) {
	g, sink := terminalGraph(t, 4)
	blocking := NewGraph()
	blocking.Add(blocker{})

	r := NewRunner()
	if err := r.Add(blocking); err != nil {
		t.Fatal(err)
	}
	if err := r.Add(g); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := sink.values(); !slices.Equal(got, []int{0, 1, 2, 3}) {
		t.Fatalf("sink got %v", got)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if sink.closed != 1 {
		t.Fatalf("sink was closed %v times, want 1", sink.closed)
	}
}

func TestRunnerRunsUntilCancelledWithoutATerminalGraph(t *testing.T) {
	g := NewGraph()
	g.Add(blocker{})

	r := NewRunner()
	if err := r.Add(g); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()

	time.Sleep(10 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRunnerReportsAFailingGraph(t *testing.T) {
	fail := errors.New("nope")
	g := NewGraph()
	g.Add(failingDriver{err: fail})
	blocking := NewGraph()
	blocking.Add(blocker{})

	r := NewRunner()
	if err := r.Add(g); err != nil {
		t.Fatal(err)
	}
	if err := r.Add(blocking); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(t.Context()); !errors.Is(err, fail) {
		t.Fatalf("run returned %v, want %v", err, fail)
	}
}

func TestRunnerStartsAGraphAddedWhileRunning(t *testing.T) {
	blocking := NewGraph()
	blocking.Add(blocker{})
	r := NewRunner()
	if err := r.Add(blocking); err != nil {
		t.Fatal(err)
	}

	late, sink := terminalGraph(t, 2)
	done := make(chan error, 1)
	go func() { done <- r.Run(t.Context()) }()

	// The runner is either running or about to, and Add covers both.
	if err := r.Add(late); err != nil {
		t.Fatal(err)
	}

	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := sink.values(); !slices.Equal(got, []int{0, 1}) {
		t.Fatalf("sink got %v", got)
	}
}

func TestRunnerClosesAGraphAddedAfterClose(t *testing.T) {
	r := NewRunner()
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	g, sink := terminalGraph(t, 2)
	if err := r.Add(g); !errors.Is(err, ErrRunnerClosed) {
		t.Fatalf("add returned %v, want %v", err, ErrRunnerClosed)
	}
	if sink.closed != 1 {
		t.Fatalf("sink was closed %v times, want 1", sink.closed)
	}
}

// stoppable is a driver that runs until cancelled and counts its closes.
type stoppable struct {
	stopped atomic.Bool
	closed  atomic.Int32
}

func (s *stoppable) Run(ctx context.Context) error {
	<-ctx.Done()
	s.stopped.Store(true)
	return ctx.Err()
}

func (s *stoppable) Close() error {
	s.closed.Add(1)
	return nil
}

func TestRunnerRemovesARunningGraph(t *testing.T) {
	d := &stoppable{}
	removed := NewGraph()
	removed.Add(d)
	// A terminal driver that is cancelled ends its graph, which must not end
	// the run once the graph is removed.
	removed.Terminal(&stoppable{})
	blocking := NewGraph()
	blocking.Add(blocker{})

	r := NewRunner()
	must(t, r.Add(removed))
	must(t, r.Add(blocking))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()

	time.Sleep(10 * time.Millisecond)
	must(t, r.Remove(removed))
	if !d.stopped.Load() || d.closed.Load() != 1 {
		t.Fatalf("stopped = %v and closed %v times, want true and 1", d.stopped.Load(), d.closed.Load())
	}
	select {
	case err := <-done:
		t.Fatalf("run ended with %v after a remove", err)
	case <-time.After(10 * time.Millisecond):
	}
	if err := r.Remove(removed); !errors.Is(err, ErrUnknownGraph) {
		t.Fatalf("second remove returned %v, want %v", err, ErrUnknownGraph)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	must(t, r.Close())
	if d.closed.Load() != 1 {
		t.Fatalf("closed %v times after the runner closed, want 1", d.closed.Load())
	}
}

func TestRunnerRemovesAPendingGraph(t *testing.T) {
	g, sink := terminalGraph(t, 2)
	blocking := NewGraph()
	blocking.Add(blocker{})

	r := NewRunner()
	must(t, r.Add(g))
	must(t, r.Add(blocking))
	must(t, r.Remove(g))
	if sink.closed != 1 {
		t.Fatalf("sink was closed %v times, want 1", sink.closed)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if err := r.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if got := sink.values(); len(got) != 0 {
		t.Fatalf("removed graph ran, sink got %v", got)
	}
}

// failingDriver is a driver that fails as soon as it runs.
type failingDriver struct{ err error }

func (d failingDriver) Run(context.Context) error { return d.err }

func (d failingDriver) Close() error { return nil }
