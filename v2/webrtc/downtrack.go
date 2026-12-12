package webrtc

import (
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/mrtp/v2/webrtc/internal/forward"
	"github.com/mengelbart/webrtc-go/jsep"
	"github.com/mengelbart/webrtc-go/media/nack"
	"github.com/mengelbart/webrtc-go/media/pacer"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

const (
	// upswitchHold is how long the budget has to fit a higher layer before
	// switching up.
	upswitchHold = 3 * time.Second
	// rtxMinInterval is the minimum time between two retransmissions of one
	// packet.
	rtxMinInterval = 50 * time.Millisecond
	// paddingSize is the padding of one probe packet.
	paddingSize = 255
)

// downTrack forwards one track to one subscriber.
type downTrack struct {
	sub           *subscriber
	up            upstream
	info          trackInfo
	ssrc, rtxSSRC uint32
	pt, rtxPT     uint8

	mu sync.Mutex
	// pacer is nil until the subscriber accepted the track.
	pacer *pacer.Pacer
	rtx   bool
	// sel and responder are nil for audio.
	sel       *forward.Selector
	responder *nack.Responder
	rw        *forward.Rewriter
	// upSince is when the budget started to fit a higher layer, zero while
	// it does not.
	upSince time.Time
	rtxSeq  uint16
	// lastTS is the timestamp of the latest forwarded packet, valid if sent.
	lastTS uint32
	sent   bool
}

func newDownTrack(s *subscriber, up upstream, t trackInfo, oc outCodec) *downTrack {
	d := &downTrack{
		sub:     s,
		up:      up,
		info:    t,
		ssrc:    rand.Uint32() | 1,
		rtxSSRC: rand.Uint32() | 1,
		pt:      oc.pt,
		rtxPT:   oc.rtxPT,
	}
	if t.kind == jsep.KindVideo {
		d.sel = forward.NewSelector(t.kf, len(t.rids))
	}
	d.rw = forward.NewRewriter(d.ssrc, t.codec.ClockRate)
	return d
}

// activate starts forwarding through p once the subscriber accepted the
// track.
func (d *downTrack) activate(p *pacer.Pacer, rtx bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pacer != nil {
		return
	}
	d.pacer, d.rtx = p, rtx
	if d.sel != nil {
		cfg := nack.ResponderConfig{SSRC: d.ssrc}
		if rtx {
			cfg.RTX = &nack.RTX{SSRC: d.rtxSSRC, PayloadType: d.rtxPT}
		}
		d.responder = nack.NewResponder(cfg)
	}
}

// active reports whether the subscriber accepted the track.
func (d *downTrack) active() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pacer != nil
}

// forward rewrites and enqueues a packet of layer i if that layer is
// selected. While a layer switch waits, it asks the upstream for a keyframe.
func (d *downTrack) forward(i int, pkt *rtp.Packet, now time.Time) {
	d.mu.Lock()
	layer, need := d.forwardLocked(i, pkt, now)
	d.mu.Unlock()
	if need {
		d.control(mrtp.KeyFrameRequest{Layer: layer})
	}
}

// forwardLocked returns the layer to request a keyframe of, if any.
func (d *downTrack) forwardLocked(i int, pkt *rtp.Packet, now time.Time) (layer int, need bool) {
	if d.pacer == nil || !d.sub.conn.isReady() {
		return 0, false
	}
	if d.sel == nil {
		d.rw.Switch(pkt.SSRC)
	} else {
		fwd, switched := d.sel.Process(i, pkt)
		layer, need = d.sel.Pending()
		if !fwd {
			return layer, need
		}
		if switched {
			d.sub.client.log.Debug("layer switch", "track", d.info.name, "rid", d.info.rids[i])
			d.rw.Switch(pkt.SSRC)
		}
	}
	h := rtp.Header{
		Version:        2,
		Marker:         pkt.Marker,
		PayloadType:    d.pt,
		SequenceNumber: pkt.SequenceNumber,
		Timestamp:      pkt.Timestamp,
		SSRC:           pkt.SSRC,
	}
	if !d.rw.Rewrite(&h, now) {
		return layer, need
	}
	out := &rtp.Packet{Header: h, Payload: slices.Clone(pkt.Payload)}
	if len(out.Payload) == 0 {
		out.Padding, out.PaddingSize = true, max(pkt.PaddingSize, 1)
	}
	if d.responder != nil {
		d.responder.Record(out, now)
	}
	d.lastTS, d.sent = h.Timestamp, true
	d.enqueueLocked(out)
	return layer, need
}

func (d *downTrack) control(e mrtp.ControlEvent) {
	if err := d.up.Control(e); err != nil {
		d.sub.client.log.Debug("control", "track", d.info.name, "event", e, "err", err)
	}
}

func (d *downTrack) enqueueLocked(pkt *rtp.Packet) {
	if err := d.pacer.Enqueue(pkt); err != nil {
		d.sub.client.log.Debug("enqueue", "err", err)
	}
}

// retransmit answers a NACK of the subscriber.
func (d *downTrack) retransmit(n *rtcp.TransportLayerNack, now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.responder == nil {
		return
	}
	for _, pkt := range d.responder.HandleNACK(n, rtxMinInterval, now) {
		if d.rtx {
			// Probes share the RTX sequence numbers.
			pkt.SequenceNumber = d.rtxSeq
			d.rtxSeq++
		}
		d.enqueueLocked(pkt)
	}
}

// probe enqueues one padding packet on the RTX stream and returns its size,
// 0 if the track cannot carry probes.
func (d *downTrack) probe() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pacer == nil || !d.rtx || !d.sent {
		return 0
	}
	pkt := &rtp.Packet{Header: rtp.Header{
		Version: 2, Padding: true, PaddingSize: paddingSize, PayloadType: d.rtxPT,
		SequenceNumber: d.rtxSeq, Timestamp: d.lastTS, SSRC: d.rtxSSRC,
	}}
	d.rtxSeq++
	size := pkt.MarshalSize()
	d.enqueueLocked(pkt)
	return size
}

// requestKeyframe forwards a keyframe request of the subscriber to the
// forwarded layer.
func (d *downTrack) requestKeyframe() {
	if d.sel == nil {
		return
	}
	d.mu.Lock()
	layer, ok := d.sel.Current()
	d.mu.Unlock()
	if ok {
		d.control(mrtp.KeyFrameRequest{Layer: layer})
	}
}

// allocate selects the video layer for a budget in bit/s. It returns the rate
// of the forwarded layer and the rate the next higher layer needs, which
// equals current on the highest active layer.
func (d *downTrack) allocate(budget uint64, now time.Time) (current, wanted uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.sel == nil {
		return 0, 0
	}
	n := d.sel.Layers()
	fit := func(b uint64) int {
		best := 0
		for i := range n {
			if r := d.up.bitrate(i, now); r > 0 && r <= b {
				best = i
			}
		}
		return best
	}
	prev := d.sel.Target()
	headroom := budget
	if budget != math.MaxUint64 {
		headroom = budget / 10 * 9
	}
	up, down := fit(headroom), fit(budget)
	target := prev
	switch {
	case up > prev:
		if d.upSince.IsZero() {
			d.upSince = now
		}
		if now.Sub(d.upSince) >= upswitchHold {
			target, d.upSince = up, time.Time{}
		}
	case down < prev:
		target, d.upSince = down, time.Time{}
	default:
		d.upSince = time.Time{}
	}
	d.sel.SetTarget(target)

	cur, ok := d.sel.Current()
	if !ok {
		return 0, 0
	}
	current = d.up.bitrate(cur, now)
	for i := cur + 1; i < n; i++ {
		if r := d.up.bitrate(i, now); r > 0 {
			return current, r / 9 * 10
		}
	}
	return current, current
}
