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
type KeyFrameRequest struct{}

func (TargetBitrate) controlEvent()   {}
func (KeyFrameRequest) controlEvent() {}

// UnsupportedControl returns an error wrapping ErrUnsupportedControl for e.
func UnsupportedControl(e ControlEvent) error {
	return fmt.Errorf("%w: %T", ErrUnsupportedControl, e)
}
