package pipeline

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
)

// Runner runs a set of graphs. Graphs may join and leave while it is running.
//
// A graph ends the run by failing, or, if it has a terminal driver, by
// completing. The runner owns the graphs it is given and closes them.
type Runner struct {
	lock sync.Mutex
	// ctx is nil until Run is called. Graphs added before that wait in
	// pending, graphs added afterwards start immediately.
	ctx     context.Context
	pending []*Graph
	graphs  map[*Graph]*graphRun
	closed  bool

	// done carries the first event that ends the run.
	done chan error
}

// graphRun is the state of one graph in a Runner.
type graphRun struct {
	// cancel and done are nil until the graph is launched. done is closed
	// once its Run has returned.
	cancel  context.CancelFunc
	done    chan struct{}
	removed bool
}

func NewRunner() *Runner {
	return &Runner{
		graphs: map[*Graph]*graphRun{},
		done:   make(chan error, 1),
	}
}

var (
	// ErrRunnerClosed is returned by Add after the runner was closed.
	ErrRunnerClosed = errors.New("pipeline: runner is closed")
	// ErrUnknownGraph is returned by Remove for a graph the runner does not
	// own.
	ErrUnknownGraph = errors.New("pipeline: graph is not in the runner")
)

// Add takes ownership of g and runs it, or queues it until Run starts. After
// Close, Add closes g instead and returns ErrRunnerClosed.
func (r *Runner) Add(g *Graph) error {
	if g == nil {
		return nil
	}
	r.lock.Lock()
	if r.closed {
		r.lock.Unlock()
		return errors.Join(ErrRunnerClosed, g.Close())
	}
	defer r.lock.Unlock()
	if r.graphs[g] != nil {
		return errors.New("pipeline: graph is already in the runner")
	}
	st := &graphRun{}
	r.graphs[g] = st
	if r.ctx == nil {
		r.pending = append(r.pending, g)
		return nil
	}
	r.launch(r.ctx, g, st)
	return nil
}

// Remove stops g, waits for its drivers to return and closes it. Its stopping
// does not end the run, even if it has a terminal driver.
func (r *Runner) Remove(g *Graph) error {
	r.lock.Lock()
	st := r.graphs[g]
	if st == nil {
		r.lock.Unlock()
		return ErrUnknownGraph
	}
	delete(r.graphs, g)
	r.pending = slices.DeleteFunc(r.pending, func(p *Graph) bool { return p == g })
	st.removed = true
	r.lock.Unlock()

	if st.cancel != nil {
		st.cancel()
		<-st.done
	}
	return g.Close()
}

// Run drives every graph until one of them ends the run or ctx is cancelled.
// It blocks.
func (r *Runner) Run(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	r.lock.Lock()
	if r.ctx != nil {
		r.lock.Unlock()
		return errors.New("pipeline: runner is already running")
	}
	r.ctx = runCtx
	for _, g := range r.pending {
		r.launch(runCtx, g, r.graphs[g])
	}
	r.pending = nil
	r.lock.Unlock()

	select {
	case err := <-r.done:
		return err
	case <-runCtx.Done():
		return nil
	}
}

// Close closes every graph the runner was given, and every graph added later.
// It is safe to call after Run has returned.
func (r *Runner) Close() error {
	r.lock.Lock()
	graphs := r.graphs
	r.graphs = nil
	r.pending = nil
	r.closed = true
	r.lock.Unlock()

	var errs []error
	for g := range graphs {
		if err := g.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// launch drives one graph, reporting the first event that ends the run. It is
// called with the lock held.
func (r *Runner) launch(ctx context.Context, g *Graph, st *graphRun) {
	ctx, st.cancel = context.WithCancel(ctx)
	st.done = make(chan struct{})
	go func() {
		defer close(st.done)
		err := g.Run(ctx)
		r.lock.Lock()
		removed := st.removed
		r.lock.Unlock()
		if removed {
			return
		}
		// A cancelled graph is the run shutting down, and io.EOF is a
		// downstream that stopped taking packets. Neither is a failure.
		if errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) {
			err = nil
		}
		if err == nil && !g.HasTerminal() {
			return
		}
		select {
		case r.done <- err:
		default:
			// Run is already returning with an earlier event.
		}
	}()
}
