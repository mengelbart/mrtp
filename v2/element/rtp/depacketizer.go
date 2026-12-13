package rtp

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/mrtp/v2/pipeline"
	"github.com/mengelbart/webrtc-go/media/keyframe"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
)

const (
	// maxPending bounds the packets held back behind a gap. Past it the gap
	// is skipped without waiting.
	maxPending = 1024
	// maxJump is the sequence number distance that is taken to be a restart of
	// the stream rather than reordering.
	maxJump = 3000
)

func newPayloadReader(c mrtp.Codec) (rtp.Depacketizer, error) {
	switch c {
	case mrtp.VP8:
		return &codecs.VP8Packet{}, nil
	case mrtp.VP9:
		return &codecs.VP9Packet{}, nil
	case mrtp.H264:
		return &codecs.H264Packet{}, nil
	case mrtp.AV1:
		return &codecs.AV1Depacketizer{}, nil
	case mrtp.Fake:
		return passthrough{}, nil
	}
	return nil, fmt.Errorf("rtp: unsupported codec %v", c)
}

// passthrough reads a payload that is the media itself.
type passthrough struct{}

func (passthrough) Unmarshal(p []byte) ([]byte, error)         { return p, nil }
func (passthrough) IsPartitionHead([]byte) bool                { return true }
func (passthrough) IsPartitionTail(marker bool, _ []byte) bool { return marker }

type pendingPacket struct {
	pkt *rtp.Packet
	at  time.Time
}

// Depacketizer reassembles encoded frames from RTP packets. It restores the
// packet order in a small reorder buffer and ends a frame at its marker bit.
//
// Loss handling: a missing packet is waited for at most the configured time,
// counted from when the gap was first seen and checked whenever a packet
// arrives, as the element has no timer of its own. Once that wait has run out,
// further gaps are skipped at once until the buffer drains. Each skipped gap
// drops the frame it hits, and the frame after it too, because the lost packet
// may have started that one. VP8, VP9, H264 and AV1 frames depend on earlier ones,
// so after any loss, and at the start of the stream, frames are dropped until
// the next keyframe. Fake frames are independent, only their loss is skipped.
// A frame whose payload does not parse is dropped like a lost one.
//
// Emitted frames carry the PTS from the RTP timestamp, unwrapped over 32-bit
// overflow and not offset to start at zero, and the duration since the
// previously emitted frame. Keyframes of VP8, VP9 and H264 carry a Config with
// the picture size where the bitstream gives it. The frame ingress time is when
// its first packet was written. Group, Object and Layer are left zero. Fake
// has no keyframes on the wire, so its first frame is marked as one.
type Depacketizer struct {
	pipeline.UpControl
	// OnLoss, if set, is called when a loss makes the depacketizer wait for a
	// keyframe, so that the caller can request one.
	OnLoss func()

	maxWait time.Duration
	now     func() time.Time

	codec     mrtp.Codec
	clockRate uint32
	payload   rtp.Depacketizer

	started  bool
	next     uint16
	pending  map[uint16]pendingPacket
	gapSince time.Time
	fastSkip bool

	haveFrame     bool
	frameTS       uint32
	frameData     []byte
	frameIngress  time.Time
	frameKey      bool
	dropping      bool
	gapAtBoundary bool
	needKeyframe  bool

	haveTS     bool
	lastTS     uint32
	extTS      int64
	haveLast   bool
	lastEmit   int64
	emittedAny bool

	pool *pipeline.Pool[mrtp.EncodedFrame]
	down mrtp.Sink[mrtp.EncodedFrame]
}

// NewDepacketizer returns a Depacketizer that waits at most maxWait for a
// missing packet.
func NewDepacketizer(maxWait time.Duration) *Depacketizer {
	return &Depacketizer{
		maxWait: maxWait,
		now:     time.Now,
		pool: pipeline.NewPool(
			func() *mrtp.EncodedFrame { return &mrtp.EncodedFrame{} },
			func(f *mrtp.EncodedFrame) { *f = mrtp.EncodedFrame{Data: f.Data[:0]} },
		),
	}
}

// Negotiate implements mrtp.Sink. It takes RTP of a supported codec and resets
// the stream state.
func (d *Depacketizer) Negotiate(f mrtp.Format) error {
	format, ok := f.(mrtp.RTP)
	if !ok {
		return fmt.Errorf("rtp: depacketizer takes RTP, not %v", f)
	}
	pl, err := newPayloadReader(format.Codec)
	if err != nil {
		return err
	}
	d.codec = format.Codec
	d.clockRate = format.ClockRate
	if d.clockRate == 0 {
		d.clockRate = uint32(format.Codec.ClockRate())
	}
	d.payload = pl
	d.started = false
	d.pending = make(map[uint16]pendingPacket)
	d.gapSince = time.Time{}
	d.fastSkip = false
	d.haveFrame = false
	d.frameData = d.frameData[:0]
	d.dropping = false
	d.gapAtBoundary = false
	d.needKeyframe = format.Codec != mrtp.Fake
	d.haveTS = false
	d.haveLast = false
	d.emittedAny = false
	return nil
}

// Format implements mrtp.Source.
func (d *Depacketizer) Format() mrtp.Format {
	return mrtp.EncodedVideo{Codec: d.codec}
}

// Connect implements mrtp.Source.
func (d *Depacketizer) Connect(s mrtp.Sink[mrtp.EncodedFrame]) error {
	if d.down != nil {
		return errors.New("rtp: depacketizer is already connected")
	}
	d.down = s
	return nil
}

// Write implements mrtp.Sink. It passes on every frame the packet completes.
func (d *Depacketizer) Write(packet mrtp.Packet[mrtp.RTPPacket]) error {
	defer packet.Release()
	if d.payload == nil {
		return errors.New("rtp: depacketizer wrote before it was negotiated")
	}
	// the reorder buffer keeps the packet, which outlives the pooled buffer
	pkt := new(rtp.Packet)
	if err := pkt.Unmarshal(bytes.Clone(packet.Value().Data)); err != nil {
		return err
	}
	now := d.now()
	if !d.started {
		d.started = true
		d.next = pkt.SequenceNumber
	}
	diff := int16(pkt.SequenceNumber - d.next)
	switch {
	case diff < 0:
		return nil // late or duplicate
	case diff > maxJump:
		d.restart(pkt.SequenceNumber)
	}
	if _, ok := d.pending[pkt.SequenceNumber]; !ok {
		d.pending[pkt.SequenceNumber] = pendingPacket{pkt: pkt, at: now}
	}
	return d.drain(now, false)
}

// restart discards the buffered packets and continues at seq.
func (d *Depacketizer) restart(seq uint16) {
	clear(d.pending)
	d.next = seq
	d.gapSince = time.Time{}
	d.fastSkip = false
	d.haveFrame = false
	d.dropping = false
	d.gapAtBoundary = false
	d.markLoss()
}

// drain processes the packets in order, skipping gaps that have waited long
// enough, or all of them when flush is set.
func (d *Depacketizer) drain(now time.Time, flush bool) error {
	for {
		if e, ok := d.pending[d.next]; ok {
			delete(d.pending, d.next)
			d.next++
			d.gapSince = time.Time{}
			if err := d.process(e); err != nil {
				return err
			}
			continue
		}
		if len(d.pending) == 0 {
			d.fastSkip = false
			d.gapSince = time.Time{}
			return nil
		}
		if !flush && !d.fastSkip && len(d.pending) <= maxPending {
			if d.gapSince.IsZero() {
				d.gapSince = now
			}
			if now.Sub(d.gapSince) <= d.maxWait && d.maxWait > 0 {
				return nil
			}
			d.fastSkip = true
		}
		d.skipGap()
	}
}

// skipGap moves on to the nearest buffered packet.
func (d *Depacketizer) skipGap() {
	nearest := d.next
	best := uint16(0xffff)
	for seq := range d.pending {
		if dist := seq - d.next; dist < best {
			best, nearest = dist, seq
		}
	}
	d.next = nearest
	d.gapSince = time.Time{}
	d.markLoss()
	d.dropping = true
	d.gapAtBoundary = true
}

// markLoss discards the frame being assembled and, for codecs with
// dependencies between frames, waits for a keyframe.
func (d *Depacketizer) markLoss() {
	d.frameData = d.frameData[:0]
	d.frameKey = false
	// the payload reader may hold a partial fragment
	d.payload, _ = newPayloadReader(d.codec)
	if d.codec == mrtp.Fake || d.needKeyframe {
		return
	}
	d.needKeyframe = true
	if d.OnLoss != nil {
		d.OnLoss()
	}
}

// process adds one in-order packet to the frame being assembled.
func (d *Depacketizer) process(e pendingPacket) error {
	pkt := e.pkt
	switch {
	case !d.haveFrame || pkt.Timestamp != d.frameTS:
		if d.haveFrame && len(d.frameData) > 0 {
			// the marker packet never came, yet nothing was missing
			d.markLoss()
		}
		d.haveFrame = true
		d.frameTS = pkt.Timestamp
		d.frameData = d.frameData[:0]
		d.frameKey = false
		d.frameIngress = e.at
		d.dropping = d.gapAtBoundary
		d.gapAtBoundary = false
	default:
		d.gapAtBoundary = false
	}
	if d.dropping {
		if pkt.Marker {
			d.haveFrame = false
		}
		return nil
	}

	payload, err := d.payload.Unmarshal(pkt.Payload)
	if err != nil {
		d.markLoss()
		d.dropping = true
		return nil
	}
	switch d.codec {
	case mrtp.H264:
		d.frameKey = d.frameKey || keyframe.Starts(keyframe.H264, pkt.Payload)
	case mrtp.AV1:
		d.frameKey = d.frameKey || keyframe.Starts(keyframe.AV1, pkt.Payload)
	}
	d.frameData = append(d.frameData, payload...)
	if !pkt.Marker {
		return nil
	}
	d.haveFrame = false
	return d.emit()
}

// emit passes the assembled frame on, unless it is to be dropped.
func (d *Depacketizer) emit() error {
	key, cfg := d.frameKey, (*mrtp.VideoConfig)(nil)
	switch d.codec {
	case mrtp.VP8:
		key, cfg = vp8Config(d.frameData)
	case mrtp.VP9:
		key, cfg = vp9Config(d.frameData)
	case mrtp.H264:
		if key {
			cfg = h264Config(d.frameData)
		}
	case mrtp.AV1:
		if key {
			cfg = av1Config(d.frameData)
		}
	case mrtp.Fake:
		key = !d.emittedAny
	}
	if d.needKeyframe && !key {
		return nil
	}
	d.needKeyframe = false

	d.extTS = d.unwrap(d.frameTS)
	out := d.pool.Get()
	f := out.Value()
	f.Data = append(f.Data[:0], d.frameData...)
	f.PTS = ticksToDuration(d.extTS, d.clockRate)
	f.Duration = 0
	if d.haveLast {
		f.Duration = ticksToDuration(d.extTS-d.lastEmit, d.clockRate)
	}
	f.Keyframe = key
	f.Config = cfg
	f.Ingress = d.frameIngress
	d.lastEmit, d.haveLast, d.emittedAny = d.extTS, true, true
	return d.down.Write(out)
}

// unwrap extends a 32-bit RTP timestamp to a monotonic count of ticks.
func (d *Depacketizer) unwrap(ts uint32) int64 {
	if !d.haveTS {
		d.haveTS = true
		d.lastTS = ts
		return int64(ts)
	}
	ext := d.extTS + int64(int32(ts-d.lastTS))
	d.lastTS = ts
	return ext
}

// EndOfStream implements mrtp.Sink. Packets still held behind a gap are
// processed with the gap skipped.
func (d *Depacketizer) EndOfStream() error {
	if d.payload != nil {
		if err := d.drain(d.now(), true); err != nil {
			return err
		}
	}
	return d.down.EndOfStream()
}

// Close implements mrtp.Element.
func (d *Depacketizer) Close() error { return nil }

var (
	_ mrtp.Sink[mrtp.RTPPacket]      = (*Depacketizer)(nil)
	_ mrtp.Source[mrtp.EncodedFrame] = (*Depacketizer)(nil)
)
