package webrtc

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/mrtp/v2/relay"
	"github.com/mengelbart/mrtp/v2/webrtc/internal/forward"
	"github.com/mengelbart/webrtc-go/jsep"
	"github.com/mengelbart/webrtc-go/media/feedback"
	"github.com/mengelbart/webrtc-go/media/keyframe"
	"github.com/mengelbart/webrtc-go/media/nack"
	"github.com/mengelbart/webrtc-go/media/streams"
	"github.com/mengelbart/webrtc-go/transport"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

const (
	// serverSSRC is the sender SSRC of RTCP the server originates.
	serverSSRC = 1
	// publisherTick is how often due RTCP is sent to a publisher.
	publisherTick = 10 * time.Millisecond
	// touchInterval rate-limits relay.Session.Touch on media activity.
	touchInterval = time.Second
	nackInterval  = 50 * time.Millisecond
	nackRetries   = 5
)

// publisher receives the tracks of one client.
type publisher struct {
	client   *client
	conn     *connection
	tracks   []*track
	resolver *streams.Resolver

	// mu guards the fields below and the layers and downs of the tracks.
	mu sync.Mutex
	// fb records packets for transport-cc, nil if not negotiated.
	fb      *feedback.Recorder
	unknown map[uint32]bool
	touched time.Time
}

// track is one published media stream.
type track struct {
	pub  *publisher
	rt   *relay.Track
	id   string
	mid  string
	kind jsep.Kind
	// codec is the publisher's codec, rtxPT its retransmission payload type
	// or zero.
	codec jsep.Codec
	rtxPT uint8
	kf    keyframe.Codec
	nack  bool
	// rids are the layers from the lowest quality up, one empty rid without
	// simulcast.
	rids  []string
	rates *forward.Rates

	// layers is indexed like rids, nil until a layer's first packet.
	layers []*layer
	// downs is replaced as a whole on change.
	downs []*downTrack
}

// layer is one received encoding of a track.
type layer struct {
	ssrc uint32
	// nack and keyframes are nil for audio.
	nack      *nack.Generator
	keyframes *keyframe.Requester
}

func newPublisher(c *client, o *publishOffer) (_ *publisher, err error) {
	p := &publisher{client: c, unknown: map[uint32]bool{}}
	var ext streams.Extensions
	mids := map[uint32]string{}
	for _, m := range o.media {
		if !m.sends() {
			continue
		}
		ext.MID = cmpOr(ext.MID, uint8(m.midExt))
		ext.RID = cmpOr(ext.RID, uint8(m.ridExt))
		ext.RepairedRID = cmpOr(ext.RepairedRID, uint8(m.rridExt))
		if p.fb == nil && m.tcc != 0 {
			p.fb, err = feedback.New(feedback.Config{ExtensionID: uint8(m.tcc), SenderSSRC: serverSSRC})
			if err != nil {
				return nil, err
			}
		}
		t := &track{
			pub:   p,
			id:    m.trackID(),
			mid:   m.Mid,
			kind:  m.Kind,
			codec: *m.codec,
			rids:  m.rids(),
		}
		if t.kind == jsep.KindVideo {
			t.kf = keyframeCodec(t.codec)
			t.nack = slices.Contains(m.codec.Feedback, jsep.FeedbackNACK)
			if m.rtx != nil {
				t.rtxPT = m.rtx.PayloadType
			}
		}
		t.rates = forward.NewRates(len(t.rids))
		t.layers = make([]*layer, len(t.rids))
		p.tracks = append(p.tracks, t)
		for _, s := range m.SSRCs {
			mids[s.SSRC] = m.Mid
		}
		t.codec.Feedback = nil
	}
	if len(p.tracks) == 0 {
		return nil, errors.New("publish offer has no forwardable media")
	}
	p.resolver = streams.NewResolver(ext)
	for ssrc, mid := range mids {
		p.resolver.Bind(ssrc, streams.Stream{MID: mid})
	}

	defer func() {
		if err != nil {
			p.close()
		}
	}()
	ns := c.room + "/" + c.name
	for _, t := range p.tracks {
		info := relay.TrackInfo{Name: relay.TrackName{Namespace: ns, Name: t.id}, Format: t.format()}
		if len(t.rids) > 1 {
			info.Layers = t.rids
		}
		if t.rt, err = c.rs.Publish(info); err != nil {
			return nil, err
		}
	}
	if p.conn, err = c.srv.newConnection(c.log.With("transport", "publish")); err != nil {
		return nil, err
	}
	p.conn.t.OnRTP(p.onRTP)
	return p, nil
}

// start connects the transport as DTLS server and sends RTCP until it closes.
func (p *publisher) start(remote transport.Parameters) error {
	if err := p.conn.t.Start(remote, transport.DTLSServer); err != nil {
		return err
	}
	go p.run()
	return nil
}

// close unpublishes the tracks and closes the connection.
func (p *publisher) close() {
	for _, t := range p.tracks {
		if t.rt != nil {
			t.rt.Unpublish()
		}
	}
	if p.conn != nil {
		p.conn.close()
	}
}

// format returns the relay format of t, nil for codecs mrtp does not name.
func (t *track) format() mrtp.Format {
	c, err := mrtp.NewCodec(t.codec.Name)
	if err != nil {
		return nil
	}
	return mrtp.RTP{Codec: c, PayloadType: t.codec.PayloadType, ClockRate: t.codec.ClockRate}
}

func (p *publisher) onRTP(in transport.Packet) {
	pkt := &rtp.Packet{}
	if err := pkt.Unmarshal(in.Data); err != nil {
		return
	}
	now := time.Now()
	p.mu.Lock()
	if p.fb != nil {
		if err := p.fb.Record(in.Data, in.Received, uint8(in.ECN)); err != nil && !errors.Is(err, feedback.ErrNoExtension) {
			p.client.log.Debug("record feedback", "err", err)
		}
	}
	touch := now.Sub(p.touched) >= touchInterval
	if touch {
		p.touched = now
	}
	t, i, pkt, ok := p.receive(pkt, len(in.Data), now)
	var downs []*downTrack
	if ok {
		downs = t.downs
	}
	p.mu.Unlock()

	if touch {
		p.client.rs.Touch()
	}
	for _, d := range downs {
		d.forward(i, pkt, now)
	}
}

// upstreams returns the tracks of p for subscribers.
func (p *publisher) upstreams() []upstream {
	ups := make([]upstream, len(p.tracks))
	for i, t := range p.tracks {
		ups[i] = t
	}
	return ups
}

// receive attributes pkt to a track and layer and restores retransmissions
// to the original packet. ok is false for packets that are not forwarded.
// The caller holds p.mu.
func (p *publisher) receive(pkt *rtp.Packet, size int, now time.Time) (t *track, i int, out *rtp.Packet, ok bool) {
	s, _ := p.resolver.Resolve(&pkt.Header)
	for _, x := range p.tracks {
		if x.mid == s.MID {
			t = x
		}
	}
	if t == nil {
		if !p.unknown[pkt.SSRC] {
			p.unknown[pkt.SSRC] = true
			p.client.log.Warn("RTP stream of no track", "ssrc", pkt.SSRC, "mid", s.MID)
		}
		return nil, 0, nil, false
	}
	if i = slices.Index(t.rids, s.RID); i < 0 {
		if len(t.rids) > 1 || s.RID != "" {
			if !p.unknown[pkt.SSRC] {
				p.unknown[pkt.SSRC] = true
				p.client.log.Warn("RTP stream of no layer", "ssrc", pkt.SSRC, "track", t.id, "rid", s.RID)
			}
			return nil, 0, nil, false
		}
		i = 0
	}
	l := t.layers[i]
	repair := t.rtxPT != 0 && pkt.PayloadType == t.rtxPT
	switch {
	case repair:
		if l == nil {
			return nil, 0, nil, false
		}
		orig, err := nack.DecapsulateRTX(pkt, l.ssrc, t.codec.PayloadType)
		if err != nil {
			return nil, 0, nil, false
		}
		pkt = orig
	case pkt.PayloadType != t.codec.PayloadType:
		return nil, 0, nil, false
	case l == nil || l.ssrc != pkt.SSRC:
		l = t.newLayer(pkt.SSRC)
		t.layers[i] = l
		p.client.log.Info("RTP stream", "ssrc", pkt.SSRC, "track", t.id, "kind", t.kind, "rid", t.rids[i])
	}
	if l.nack != nil && !l.nack.OnPacket(pkt.SequenceNumber, now) {
		return nil, 0, nil, false
	}
	if !repair {
		t.rates.Add(i, size, now)
	}
	if l.keyframes != nil && keyframe.Starts(t.kf, pkt.Payload) {
		l.keyframes.KeyframeReceived(now)
	}
	return t, i, pkt, true
}

func (t *track) newLayer(ssrc uint32) *layer {
	l := &layer{ssrc: ssrc}
	if t.kind == jsep.KindVideo {
		l.keyframes = keyframe.NewRequester(keyframe.Config{SenderSSRC: serverSSRC, MediaSSRC: ssrc})
		if t.nack {
			l.nack = nack.NewGenerator(nack.GeneratorConfig{
				SenderSSRC: serverSSRC, MediaSSRC: ssrc, MinInterval: nackInterval, MaxRetries: nackRetries,
			})
		}
	}
	return l
}

func (t *track) info() trackInfo {
	return trackInfo{
		name:   t.rt.Name(),
		stream: t.pub.client.name,
		id:     t.id,
		kind:   t.kind,
		codec:  t.codec,
		kf:     t.kf,
		rids:   t.rids,
	}
}

func (t *track) bitrate(i int, now time.Time) uint64 {
	return t.rates.Bitrate(i, now)
}

// Control implements mrtp.Controllable. It handles KeyFrameRequest of video
// tracks.
func (t *track) Control(e mrtp.ControlEvent) error {
	req, ok := e.(mrtp.KeyFrameRequest)
	if !ok || t.kind != jsep.KindVideo {
		return mrtp.UnsupportedControl(e)
	}
	if req.Layer < 0 || req.Layer >= len(t.layers) {
		return fmt.Errorf("track %s has no layer %d", t.id, req.Layer)
	}
	t.pub.mu.Lock()
	defer t.pub.mu.Unlock()
	if l := t.layers[req.Layer]; l != nil && l.keyframes != nil {
		l.keyframes.Request(time.Now())
	}
	return nil
}

// run sends due transport-cc reports, NACKs and keyframe requests until the
// transport closes, then ends the publication.
func (p *publisher) run() {
	tick := time.NewTicker(publisherTick)
	defer tick.Stop()
	for {
		select {
		case <-p.conn.closed:
			p.client.unpublish(p, "publisher transport closed")
			return
		case <-tick.C:
		}
		if !p.conn.isReady() {
			continue
		}
		for _, b := range p.dueRTCP(time.Now()) {
			if err := p.conn.t.WriteRTCP(b); err != nil {
				p.client.log.Debug("write RTCP", "err", err)
			}
		}
	}
}

func (p *publisher) dueRTCP(now time.Time) [][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	var groups [][]rtcp.Packet
	if p.fb != nil {
		if pkts := p.fb.Poll(now); len(pkts) > 0 {
			groups = append(groups, pkts)
		}
	}
	for _, t := range p.tracks {
		for _, l := range t.layers {
			if l == nil {
				continue
			}
			if l.nack != nil {
				if n := l.nack.Generate(now); n != nil {
					groups = append(groups, []rtcp.Packet{n})
				}
			}
			if l.keyframes != nil {
				if req := l.keyframes.Poll(now); req != nil {
					groups = append(groups, []rtcp.Packet{req})
				}
			}
		}
	}
	out := make([][]byte, 0, len(groups))
	for _, g := range groups {
		if b, err := rtcp.Marshal(g); err == nil {
			out = append(out, b)
		}
	}
	return out
}

func (t *track) subscribe(d *downTrack) {
	t.pub.mu.Lock()
	defer t.pub.mu.Unlock()
	t.downs = append(slices.Clip(t.downs), d)
}

func (t *track) unsubscribe(d *downTrack) {
	t.pub.mu.Lock()
	defer t.pub.mu.Unlock()
	t.downs = slices.DeleteFunc(slices.Clone(t.downs), func(x *downTrack) bool { return x == d })
}

func cmpOr(a, b uint8) uint8 {
	if a != 0 {
		return a
	}
	return b
}
