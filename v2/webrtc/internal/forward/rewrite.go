// Package forward holds the per-subscriber parts of RTP forwarding: mapping
// switching sources onto one output stream, choosing a simulcast layer and
// measuring layer rates.
package forward

import (
	"time"

	"github.com/pion/rtp"
)

// guardSpan is how far output sequence numbers advance after a source switch
// before packets are no longer checked against the switch point.
const guardSpan = 1 << 14

// Rewriter maps the packets of one selected source onto an output stream with
// a fixed SSRC. Sequence numbers continue across source switches, gaps from
// loss are kept, and timestamps advance across a switch by the wall-clock time
// since the last forwarded packet. It is not safe for concurrent use.
type Rewriter struct {
	ssrc  uint32
	clock uint32

	src    uint32
	hasSrc bool
	// fresh is set until the first packet of a new source arrives.
	fresh  bool
	seqOff uint16
	tsOff  uint32
	// floor is the first output sequence number of the current source, packets
	// mapped below it belong before the switch. guard is set while it applies.
	floor uint16
	guard bool

	started bool
	maxSeq  uint16
	maxTS   uint32
	maxAt   time.Time
}

// NewRewriter returns a Rewriter writing ssrc. clockRate is the RTP clock
// rate of the stream in Hz.
func NewRewriter(ssrc, clockRate uint32) *Rewriter {
	return &Rewriter{ssrc: ssrc, clock: clockRate}
}

// SSRC returns the output SSRC.
func (r *Rewriter) SSRC() uint32 { return r.ssrc }

// Source returns the selected input SSRC, false before the first Switch.
func (r *Rewriter) Source() (uint32, bool) { return r.src, r.hasSrc }

// Switch selects the input source. Packets of other sources are dropped from
// now on. The new mapping starts at the next packet of src.
func (r *Rewriter) Switch(src uint32) {
	if r.hasSrc && r.src == src {
		return
	}
	r.src, r.hasSrc, r.fresh = src, true, true
}

// Rewrite maps h onto the output stream in place and reports whether the
// packet is forwarded. now is the packet's arrival time. h is unchanged if it
// returns false.
func (r *Rewriter) Rewrite(h *rtp.Header, now time.Time) bool {
	if !r.hasSrc || h.SSRC != r.src {
		return false
	}
	if r.fresh {
		r.fresh = false
		if r.started {
			r.seqOff = r.maxSeq + 1 - h.SequenceNumber
			r.tsOff = r.maxTS + ticks(now.Sub(r.maxAt), r.clock) - h.Timestamp
		}
		r.floor, r.guard = h.SequenceNumber+r.seqOff, true
	}
	seq := h.SequenceNumber + r.seqOff
	if r.guard {
		if int16(seq-r.floor) < 0 {
			return false
		}
		if seq-r.floor > guardSpan {
			r.guard = false
		}
	}
	ts := h.Timestamp + r.tsOff
	if !r.started || int16(seq-r.maxSeq) > 0 {
		r.started, r.maxSeq, r.maxTS, r.maxAt = true, seq, ts, now
	}
	h.SSRC, h.SequenceNumber, h.Timestamp = r.ssrc, seq, ts
	return true
}

// ticks converts d to clock ticks, at least one so timestamps increase.
func ticks(d time.Duration, clock uint32) uint32 {
	t := int64(d) * int64(clock) / int64(time.Second)
	if t < 1 {
		return 1
	}
	return uint32(t)
}
