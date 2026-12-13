package pipeline

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/mengelbart/mrtp/v2"
)

// Tee copies a push input to N outputs. Outputs may be added and removed while
// it runs, also from inside a branch's Write.
//
// Control events from the branches go to the tee's upstream. A TargetBitrate
// is the lowest rate any current branch asked for, so the slowest branch sets
// the pace.
type Tee[T any] struct {
	// outputs is replaced, never modified, so Write reads it without a lock.
	outputs atomic.Pointer[[]*teeOutput[T]]

	mu     sync.Mutex
	format mrtp.Format

	controlLock sync.Mutex
	up          mrtp.Controllable
}

// teeOutput is one branch of a tee and the rate it last asked for.
type teeOutput[T any] struct {
	tee  *Tee[T]
	sink mrtp.Sink[T]

	// Guarded by the tee's controlLock.
	bps     int
	set     bool
	removed bool
}

func NewTee[T any]() *Tee[T] {
	return &Tee[T]{}
}

// AddOutput adds a branch. A branch added after the tee has been negotiated is
// negotiated immediately, with the format the tee carries. A branch that is an
// [mrtp.ControlLinker] is linked to the tee for control.
func (t *Tee[T]) AddOutput(s mrtp.Sink[T]) error {
	o := &teeOutput[T]{tee: t, sink: s}
	if l, ok := s.(mrtp.ControlLinker); ok {
		l.LinkControl(o)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.format != nil {
		if err := s.Negotiate(t.format); err != nil {
			return err
		}
	}
	t.outputs.Store(new(append(slices.Clone(t.snapshot()), o)))
	return nil
}

// RemoveOutput detaches branch s. It neither ends nor closes s, which is left
// to the caller. If s held the lowest rate, the upstream is sent the lowest
// rate of the branches that remain.
func (t *Tee[T]) RemoveOutput(s mrtp.Sink[T]) error {
	t.mu.Lock()
	outputs := t.snapshot()
	i := slices.IndexFunc(outputs, func(o *teeOutput[T]) bool { return o.sink == s })
	if i < 0 {
		t.mu.Unlock()
		return errors.New("pipeline: sink is not an output of the tee")
	}
	removed := outputs[i]
	t.outputs.Store(new(slices.Delete(slices.Clone(outputs), i, i+1)))
	t.mu.Unlock()

	t.controlLock.Lock()
	removed.removed = true
	rate, ok := t.lowestLocked()
	raised := removed.set && ok && rate > removed.bps
	up := t.up
	t.controlLock.Unlock()
	if !raised {
		return nil
	}
	if err := controlUp(up, mrtp.TargetBitrate{Bps: rate}); !errors.Is(err, mrtp.ErrUnsupportedControl) {
		return err
	}
	return nil
}

// OwnedPorts implements OwnedPorts.
func (t *Tee[T]) OwnedPorts() []Edge {
	outputs := t.snapshot()
	edges := make([]Edge, 0, len(outputs))
	for _, o := range outputs {
		edges = append(edges, Edge{Up: t, Down: o.sink})
	}
	return edges
}

// Negotiate implements mrtp.Sink. It fans out to every branch and fails if any
// of them refuses.
func (t *Tee[T]) Negotiate(f mrtp.Format) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, o := range t.snapshot() {
		if err := o.sink.Negotiate(f); err != nil {
			return fmt.Errorf("tee output %d: %w", i, err)
		}
	}
	t.format = f
	return nil
}

// Write implements mrtp.Sink.
func (t *Tee[T]) Write(p mrtp.Packet[T]) error {
	var errs []error
	for _, o := range t.snapshot() {
		if err := o.sink.Write(p.Clone()); err != nil {
			errs = append(errs, err)
		}
	}
	p.Release()
	return errors.Join(errs...)
}

// EndOfStream implements mrtp.Sink.
func (t *Tee[T]) EndOfStream() error {
	var errs []error
	for _, o := range t.snapshot() {
		if err := o.sink.EndOfStream(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// LinkControl implements mrtp.ControlLinker.
func (t *Tee[T]) LinkControl(up mrtp.Controllable) {
	t.controlLock.Lock()
	defer t.controlLock.Unlock()
	t.up = up
}

// Control implements mrtp.Controllable. It passes e on to the upstream as is,
// for a caller that holds the tee rather than a branch.
func (t *Tee[T]) Control(e mrtp.ControlEvent) error {
	t.controlLock.Lock()
	up := t.up
	t.controlLock.Unlock()
	return controlUp(up, e)
}

// Close implements mrtp.Element. The branches are closed by the graph.
func (t *Tee[T]) Close() error {
	return nil
}

func (t *Tee[T]) snapshot() []*teeOutput[T] {
	if p := t.outputs.Load(); p != nil {
		return *p
	}
	return nil
}

// lowestLocked is the lowest rate a current branch asked for, and whether any
// did.
func (t *Tee[T]) lowestLocked() (int, bool) {
	rate, ok := 0, false
	for _, o := range t.snapshot() {
		if o.set && (!ok || o.bps < rate) {
			rate, ok = o.bps, true
		}
	}
	return rate, ok
}

// Control handles e from this branch. A removed branch no longer reaches the
// upstream.
func (o *teeOutput[T]) Control(e mrtp.ControlEvent) error {
	t := o.tee
	t.controlLock.Lock()
	if o.removed {
		t.controlLock.Unlock()
		return mrtp.UnsupportedControl(e)
	}
	up := t.up
	if rate, ok := e.(mrtp.TargetBitrate); ok {
		o.bps, o.set = rate.Bps, true
		if lowest, ok := t.lowestLocked(); ok {
			rate.Bps = min(rate.Bps, lowest)
		}
		e = rate
	}
	t.controlLock.Unlock()
	return controlUp(up, e)
}

// controlUp passes e on to up, if there is one.
func controlUp(up mrtp.Controllable, e mrtp.ControlEvent) error {
	if up == nil {
		return mrtp.UnsupportedControl(e)
	}
	return up.Control(e)
}

var (
	_ mrtp.Sink[int]     = (*Tee[int])(nil)
	_ OwnedPorts         = (*Tee[int])(nil)
	_ mrtp.Controllable  = (*Tee[int])(nil)
	_ mrtp.ControlLinker = (*Tee[int])(nil)
)
