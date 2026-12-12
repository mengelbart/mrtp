package forward

import (
	"github.com/mengelbart/webrtc-go/media/keyframe"
	"github.com/pion/rtp"
)

// Selector chooses one layer of a track for one subscriber and changes
// layers only at a keyframe of the target layer. A new source of the current
// layer also waits for a keyframe. Layers are indexed from the lowest quality
// up. It is not safe for concurrent use.
type Selector struct {
	codec   keyframe.Codec
	target  int
	current int
	// src is the forwarded source of the current layer. stale is set while a
	// new source of it waits for a keyframe.
	src   uint32
	stale bool
	ssrcs []uint32
	seen  []bool
}

// NewSelector returns a Selector over n layers of a codec. It targets the
// lowest layer and forwards nothing before its first keyframe.
func NewSelector(codec keyframe.Codec, n int) *Selector {
	return &Selector{
		codec:   codec,
		current: -1,
		ssrcs:   make([]uint32, n),
		seen:    make([]bool, n),
	}
}

// Layers returns the number of layers.
func (s *Selector) Layers() int { return len(s.ssrcs) }

// SetTarget selects the layer to switch to at its next keyframe.
func (s *Selector) SetTarget(i int) {
	if i >= 0 && i < len(s.ssrcs) {
		s.target = i
	}
}

// Target returns the layer the selector switches to.
func (s *Selector) Target() int { return s.target }

// Current returns the forwarded layer, false before the first keyframe.
func (s *Selector) Current() (int, bool) { return s.current, s.current >= 0 }

// Pending returns the SSRC that waits for a keyframe: the target layer's
// while a switch to it waits, else the current layer's new source. It stays
// true until the keyframe arrives, so callers rate-limit their requests.
func (s *Selector) Pending() (ssrc uint32, ok bool) {
	switch {
	case s.current != s.target && s.seen[s.target]:
		return s.ssrcs[s.target], true
	case s.stale:
		return s.ssrcs[s.current], true
	}
	return 0, false
}

// Process reports whether pkt of layer i is forwarded, and whether it is the
// first packet after a switch of layer or source.
func (s *Selector) Process(i int, pkt *rtp.Packet) (forward, switched bool) {
	if i < 0 || i >= len(s.ssrcs) {
		return false, false
	}
	s.ssrcs[i], s.seen[i] = pkt.SSRC, true
	if i != s.target && i != s.current {
		return false, false
	}
	if i == s.current && pkt.SSRC == s.src {
		s.stale = false
		return true, false
	}
	if !keyframe.Starts(s.codec, pkt.Payload) {
		if i == s.current {
			s.stale = true
		}
		return false, false
	}
	s.current, s.src, s.stale = i, pkt.SSRC, false
	return true, true
}
