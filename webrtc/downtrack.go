package webrtc

import (
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mengelbart/mrtp"
	"github.com/mengelbart/mrtp/pipeline"
	"github.com/mengelbart/mrtp/relay"
	"github.com/mengelbart/rtc/jsep"
	"github.com/mengelbart/rtc/media/keyframe"
	"github.com/mengelbart/rtc/media/nack"
	"github.com/mengelbart/rtc/media/pacer"
	"github.com/mengelbart/rtc/media/rewrite"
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
	// keyRequestInterval is the minimum time between two keyframe requests of
	// one downTrack.
	keyRequestInterval = 100 * time.Millisecond
	// defaultJoinMaxAge is Config.JoinMaxAge if that is zero.
	defaultJoinMaxAge = 500 * time.Millisecond
)

// downTrack forwards one track to one subscriber. It is the sink of a
// subscriber graph that reads the track's layer caches.
type downTrack struct {
	sub           *subscriber
	up            upstream
	info          trackInfo
	ssrc, rtxSSRC uint32
	pt, rtxPT     uint8

	video bool

	mu sync.Mutex
	// pacer is nil until the subscriber accepted the track.
	pacer *pacer.Pacer
	rtx   bool
	// ccfb is set if pacer relies on CCFB for the track.
	ccfb bool
	// graph is the subscriber graph, nil until the track is accepted. cur is
	// the cursor of its running graph.
	graph *relay.Subscription
	cur   *relay.LayerCursor[mrtp.RTPPacket]
	// target is the layer to forward, always 0 for audio.
	target int
	// src is the SSRC forwarded, valid if hasSrc.
	src    uint32
	hasSrc bool
	// lastRequest is when a keyframe was requested last.
	lastRequest time.Time
	// responder is nil if NACKs are not answered.
	responder *nack.Responder
	rw        *rewrite.Rewriter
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
		video:   t.kind == jsep.KindVideo,
	}
	d.rw = rewrite.New(d.ssrc, t.codec.ClockRate)
	return d
}

// activate starts forwarding through p once the subscriber accepted the
// track. With CCFB, NACKs are only answered over RTX, since feedback for a
// retransmission with the original sequence number is ambiguous.
func (d *downTrack) activate(p *pacer.Pacer, rtx, ccfb bool) {
	d.mu.Lock()
	if d.pacer != nil {
		d.mu.Unlock()
		return
	}
	d.pacer, d.rtx, d.ccfb = p, rtx, ccfb
	if d.video && (rtx || !ccfb) {
		cfg := nack.ResponderConfig{SSRC: d.ssrc}
		if rtx {
			cfg.RTX = &nack.RTX{SSRC: d.rtxSSRC, PayloadType: d.rtxPT}
		}
		d.responder = nack.NewResponder(cfg)
	}
	d.mu.Unlock()

	log := d.sub.client.log
	s, err := relay.SubscribeLayers(d.up.relayTrack(), relay.LayerConfig{MaxJoinAge: d.sub.joinAge}, d.build)
	if err != nil {
		log.Debug("subscribe", "track", d.info.name, "err", err)
		return
	}
	d.mu.Lock()
	d.graph = s
	d.mu.Unlock()
	go func() {
		<-s.Done()
		if err := s.Err(); err != nil {
			log.Info("downtrack ended", "track", d.info.name, "err", err)
		}
	}()
}

// build makes the subscriber graph reading cur.
func (d *downTrack) build(cur *relay.LayerCursor[mrtp.RTPPacket]) (*pipeline.Graph, error) {
	d.mu.Lock()
	d.cur = cur
	cur.SetTarget(d.target)
	d.mu.Unlock()
	g := pipeline.NewGraph()
	pump := pipeline.NewPump[mrtp.RTPPacket]()
	if err := errors.Join(g.Attach(cur, pump), g.Connect[mrtp.RTPPacket](pump, d)); err != nil {
		return nil, err
	}
	return g, nil
}

// stop ends the subscriber graph.
func (d *downTrack) stop() {
	d.mu.Lock()
	s := d.graph
	d.graph = nil
	d.mu.Unlock()
	if s != nil {
		s.Close()
	}
}

// active reports whether the subscriber accepted the track.
func (d *downTrack) active() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pacer != nil
}

// usesCCFB reports whether the track is accepted and its pacer relies on CCFB.
func (d *downTrack) usesCCFB() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.ccfb
}

// Negotiate implements mrtp.Sink. It accepts the codec the track was offered
// with.
func (d *downTrack) Negotiate(f mrtp.Format) error {
	name, ok := formatCodec(f)
	if !ok || name != strings.ToLower(d.info.codec.Name) {
		return fmt.Errorf("subscriber has no payload type for %v", f)
	}
	return nil
}

// Write implements mrtp.Sink. It rewrites the packet and enqueues it in the
// pacer, or drops it if the pacer's queue is full. While the forwarded source
// has not sent a keyframe, it asks for one.
func (d *downTrack) Write(p mrtp.Packet[mrtp.RTPPacket]) error {
	defer p.Release()
	pkt := &rtp.Packet{}
	if err := pkt.Unmarshal(p.Value().Data); err != nil {
		return nil
	}
	now := time.Now()
	d.mu.Lock()
	cur := d.cur
	layer := 0
	if cur != nil {
		layer, _ = cur.Current()
	}
	need, err := d.writeLocked(pkt, now)
	need = need && now.Sub(d.lastRequest) >= keyRequestInterval
	if need {
		d.lastRequest = now
	}
	d.mu.Unlock()
	if need {
		d.control(cur, mrtp.KeyFrameRequest{Layer: layer})
	}
	return err
}

// writeLocked forwards pkt. need is set if the source has to send a keyframe
// first.
func (d *downTrack) writeLocked(pkt *rtp.Packet, now time.Time) (need bool, err error) {
	if d.pacer == nil || !d.sub.conn.isReady() {
		return false, nil
	}
	if !d.hasSrc || pkt.SSRC != d.src {
		if d.video && !keyframe.Starts(d.info.kf, pkt.Payload) {
			return true, nil
		}
		if d.video {
			d.sub.client.log.Debug("layer switch", "track", d.info.name, "ssrc", pkt.SSRC)
		}
		d.src, d.hasSrc = pkt.SSRC, true
		d.rw.SwitchTo(pkt.SSRC)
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
		return false, nil
	}
	out := &rtp.Packet{Header: h, Payload: slices.Clone(pkt.Payload)}
	if len(out.Payload) == 0 {
		out.Padding, out.PaddingSize = true, max(pkt.PaddingSize, 1)
	}
	if d.responder != nil {
		d.responder.Record(out, now)
	}
	d.lastTS, d.sent = h.Timestamp, true
	if err := d.pacer.Enqueue(out); err != nil {
		if errors.Is(err, pacer.ErrQueueFull) {
			d.sub.client.log.Debug("drop", "track", d.info.name, "err", err)
			return false, nil
		}
		return false, err
	}
	return false, nil
}

// EndOfStream implements mrtp.Sink.
func (d *downTrack) EndOfStream() error { return nil }

// Close implements mrtp.Element. The subscriber graph's elements are closed on
// every resubscription, so it does nothing, see stop.
func (d *downTrack) Close() error { return nil }

// control sends e through cur to the publisher.
func (d *downTrack) control(cur *relay.LayerCursor[mrtp.RTPPacket], e mrtp.ControlEvent) {
	if cur == nil {
		return
	}
	if err := cur.Control(e); err != nil {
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
	if !d.video {
		return
	}
	d.mu.Lock()
	cur := d.cur
	if cur == nil {
		d.mu.Unlock()
		return
	}
	layer, ok := cur.Current()
	if !ok {
		layer = cur.Target()
	}
	d.mu.Unlock()
	d.control(cur, mrtp.KeyFrameRequest{Layer: layer})
}

// demandBps is the rate a budget in bit/s states as demand, 0 for no limit.
func demandBps(budget uint64) int {
	if budget == math.MaxUint64 {
		return 0
	}
	return int(min(max(budget, 1), math.MaxInt))
}

// allocate selects the video layer for a budget in bit/s. It returns the rate
// of the forwarded layer and the rate the next higher layer needs, which
// equals current on the highest active layer. While the first packet or a
// switch to the target layer waits for its next group, it asks for a keyframe
// of that layer.
func (d *downTrack) allocate(budget uint64, now time.Time) (current, wanted uint64) {
	if !d.video {
		return 0, 0
	}
	d.mu.Lock()
	n := len(d.info.rids)
	fit := func(b uint64) int {
		best := 0
		for i := range n {
			if r := d.up.bitrate(i, now); r > 0 && r <= b {
				best = i
			}
		}
		return best
	}
	prev := d.target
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
	d.target = target
	cur, sub := d.cur, d.graph
	if cur == nil {
		d.mu.Unlock()
		return 0, 0
	}
	cur.SetTarget(target)
	layer, ok := cur.Current()
	need := (!ok || layer != target) && now.Sub(d.lastRequest) >= keyRequestInterval
	if need {
		d.lastRequest = now
	}
	d.mu.Unlock()
	if sub != nil {
		sub.SetDemand(target, demandBps(budget))
	}
	if need {
		d.control(cur, mrtp.KeyFrameRequest{Layer: target})
	}
	if !ok {
		return 0, 0
	}
	current = d.up.bitrate(layer, now)
	for i := layer + 1; i < n; i++ {
		if r := d.up.bitrate(i, now); r > 0 {
			return current, r / 9 * 10
		}
	}
	return current, current
}

var _ mrtp.Sink[mrtp.RTPPacket] = (*downTrack)(nil)
