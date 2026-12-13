package mrtp

import (
	"errors"
	"fmt"
)

// ErrUnsupportedControl is returned by Control for an event the element does
// not handle.
var ErrUnsupportedControl = errors.New("mrtp: unsupported control event")

// ControlEvent is a request sent against the data flow, from a downstream
// element or the transport towards a source.
type ControlEvent interface {
	controlEvent()
}

// Controllable accepts control events sent against the data flow.
type Controllable interface {
	// Control handles e, or returns an error wrapping ErrUnsupportedControl.
	// It may be called concurrently with the element's data path.
	Control(e ControlEvent) error
}

// TargetBitrate asks a source to produce Bps bits per second.
type TargetBitrate struct {
	Bps int
}

// KeyFrameRequest asks a source to make its next frame a keyframe.
type KeyFrameRequest struct {
	// Layer is the requested layer, indexed from the lowest quality up.
	// Single-layer sources ignore it.
	Layer int
}

// LayerWant is what the subscribers of one layer ask for.
type LayerWant struct {
	// Wanted is set if the layer has subscribers.
	Wanted bool
	// MaxBps is the highest rate in bit/s a subscriber of the layer can use,
	// 0 if one has no limit.
	MaxBps int
}

// LayerDemand tells a source which layers its subscribers want and at which
// rates. It replaces the individual rate requests of the subscribers.
type LayerDemand struct {
	// Layers is indexed like the track's layers, from the lowest quality up.
	Layers []LayerWant
}

func (TargetBitrate) controlEvent()   {}
func (KeyFrameRequest) controlEvent() {}
func (LayerDemand) controlEvent()     {}

// UnsupportedControl returns an error wrapping ErrUnsupportedControl for e.
func UnsupportedControl(e ControlEvent) error {
	return fmt.Errorf("%w: %T", ErrUnsupportedControl, e)
}

// ControlLinker is implemented by an element that sends control events against
// the data flow. The graph calls LinkControl with the element's upstream for
// each edge whose upstream is Controllable, before the edge is negotiated.
type ControlLinker interface {
	LinkControl(up Controllable)
}

// ControlAll sends e to every upstream. It reports ErrUnsupportedControl only
// if none of them handled e, and joins the other errors.
func ControlAll(ups []Controllable, e ControlEvent) error {
	var errs []error
	handled := false
	for _, up := range ups {
		err := up.Control(e)
		switch {
		case err == nil:
			handled = true
		case errors.Is(err, ErrUnsupportedControl):
		default:
			handled = true
			errs = append(errs, err)
		}
	}
	if !handled {
		return UnsupportedControl(e)
	}
	return errors.Join(errs...)
}
