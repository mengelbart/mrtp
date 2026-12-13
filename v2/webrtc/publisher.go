package webrtc

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/mrtp/v2/pipeline"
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
	// codecs are the forwardable codecs of the section, the first is the
	// publisher's preferred one.
	codecs []trackCodec
	nack   bool
	// rids are the layers from the lowest quality up, one empty rid without
	// simulcast.
	rids  []string
	rates *forward.Rates

	// layers is indexed like rids, nil until a layer's first packet.
	layers []*layer
	// current is the codec each layer's cache carries and written tells
	// whether it holds a packet, both indexed like layers.
	current []*trackCodec
	written []bool
	// caches and policies are the RTP caches of the layers.
	caches   []*pipeline.Cache[mrtp.RTPPacket]
	policies []*rtpPolicy
	// downs is replaced as a whole on change.
	downs []*downTrack
}

// trackCodec is a codec a track's publisher may send.
type trackCodec struct {
	codec jsep.Codec
	// rtxPT is the retransmission payload type or zero.
	rtxPT  uint8
	kf     keyframe.Codec
	format mrtp.Format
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
			pub:  p,
			id:   m.trackID(),
			mid:  m.Mid,
			kind: m.Kind,
			rids: m.rids(),
		}
		for _, pc := range m.codecs {
			tc := trackCodec{codec: *pc.codec, format: rtpFormat(*pc.codec)}
			if t.kind == jsep.KindVideo {
				tc.kf = keyframeCodec(tc.codec)
				if pc.rtx != nil {
					tc.rtxPT = pc.rtx.PayloadType
				}
			}
			tc.codec.Feedback = nil
			t.codecs = append(t.codecs, tc)
		}
		if t.kind == jsep.KindVideo {
			t.nack = slices.Contains(m.codec.Feedback, jsep.FeedbackNACK)
		}
		t.rates = forward.NewRates(len(t.rids))
		t.layers = make([]*layer, len(t.rids))
		t.current = make([]*trackCodec, len(t.rids))
		t.written = make([]bool, len(t.rids))
		p.tracks = append(p.tracks, t)
		for _, s := range m.SSRCs {
			mids[s.SSRC] = m.Mid
		}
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
		if err = t.setCaches(c.srv.cfg.Cache); err != nil {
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
	c := t.codecs[0].codec
	name, err := mrtp.NewCodec(c.Name)
	if err != nil {
		return nil
	}
	return mrtp.RTP{Codec: name, PayloadType: c.PayloadType, ClockRate: c.ClockRate}
}

// setCaches makes an RTP cache of each layer, carrying the first codec.
func (t *track) setCaches(cfg pipeline.CacheConfig) error {
	if t.kind == jsep.KindAudio {
		cfg.MaxGroups = max(cfg.MaxGroups, audioMinGroups)
	}
	for i := range t.rids {
		pol := newRTPPolicy(t.kind, t.codecs[0].kf)
		c := pipeline.NewCache(cfg, pol)
		_ = c.Negotiate(t.codecs[0].format)
		c.HandleControl(layerControl{t: t, layer: i})
		if err := relay.SetCache(t.rt, i, c); err != nil {
			return err
		}
		t.caches = append(t.caches, c)
		t.policies = append(t.policies, pol)
		t.current[i] = &t.codecs[0]
	}
	return nil
}

// layerControl handles the control events of the subscribers of one layer.
type layerControl struct {
	t     *track
	layer int
}

// Control implements mrtp.Controllable. A KeyFrameRequest asks the publisher
// for a keyframe of the layer.
func (c layerControl) Control(e mrtp.ControlEvent) error {
	if _, ok := e.(mrtp.KeyFrameRequest); !ok {
		return mrtp.UnsupportedControl(e)
	}
	return c.t.Control(mrtp.KeyFrameRequest{Layer: c.layer})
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
	rx, ok := p.receive(pkt, len(in.Data), now)
	var downs []*downTrack
	if ok {
		downs = rx.t.downs
	}
	p.mu.Unlock()

	if touch {
		p.client.rs.Touch()
	}
	if !ok {
		return
	}
	p.write(rx)
	for _, d := range downs {
		d.forward(rx.layer, rx.pkt, now)
	}
}

// received is a packet attributed to a layer of a track.
type received struct {
	t     *track
	layer int
	pkt   *rtp.Packet
	codec *trackCodec
	// negotiate is set if the layer's cache has to switch to codec.
	negotiate bool
	// seed is set if the packet starts a group of the cache on its own.
	seed bool
	// restart is set if the packet's source is new on the layer.
	restart bool
}

// write puts a received packet into the cache of its layer.
func (p *publisher) write(rx received) {
	t, i := rx.t, rx.layer
	pkt := rtpPool.Get()
	size := rx.pkt.MarshalSize()
	buf := slices.Grow(pkt.Value().Data[:0], size)[:size]
	n, err := rx.pkt.MarshalTo(buf)
	if err != nil {
		pkt.Release()
		p.client.log.Debug("marshal RTP", "err", err)
		return
	}
	pkt.Value().Data = buf[:n]
	if rx.negotiate {
		t.policies[i].SetCodec(rx.codec.kf)
		_ = t.caches[i].Negotiate(rx.codec.format)
		p.client.log.Info("codec change", "track", t.id, "rid", t.rids[i], "codec", rx.codec.codec.Name)
	}
	switch {
	case rx.seed:
		t.policies[i].Seed(pkt.Value())
	case rx.restart:
		t.policies[i].Restart()
	}
	_ = t.caches[i].Write(pkt)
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
func (p *publisher) receive(pkt *rtp.Packet, size int, now time.Time) (rx received, ok bool) {
	s, _ := p.resolver.Resolve(&pkt.Header)
	var t *track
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
		return received{}, false
	}
	i := slices.Index(t.rids, s.RID)
	if i < 0 {
		if len(t.rids) > 1 || s.RID != "" {
			if !p.unknown[pkt.SSRC] {
				p.unknown[pkt.SSRC] = true
				p.client.log.Warn("RTP stream of no layer", "ssrc", pkt.SSRC, "track", t.id, "rid", s.RID)
			}
			return received{}, false
		}
		i = 0
	}
	l := t.layers[i]
	c, repair := t.codecOf(pkt.PayloadType)
	if c == nil {
		return received{}, false
	}
	rx = received{t: t, layer: i, codec: c}
	switch {
	case repair:
		if l == nil || t.current[i] != c {
			return received{}, false
		}
		orig, err := nack.DecapsulateRTX(pkt, l.ssrc, c.codec.PayloadType)
		if err != nil {
			return received{}, false
		}
		pkt = orig
	case l == nil || l.ssrc != pkt.SSRC:
		l = t.newLayer(pkt.SSRC)
		t.layers[i] = l
		rx.restart = t.written[i]
		p.client.log.Info("RTP stream", "ssrc", pkt.SSRC, "track", t.id, "kind", t.kind, "rid", t.rids[i])
	}
	if l.nack != nil && !l.nack.OnPacket(pkt.SequenceNumber, now) {
		return received{}, false
	}
	if !repair {
		t.rates.Add(i, size, now)
		if t.current[i] != c {
			t.current[i], rx.negotiate = c, true
		}
	}
	if l.keyframes != nil && keyframe.Starts(c.kf, pkt.Payload) {
		l.keyframes.KeyframeReceived(now)
	}
	rx.seed = !t.written[i] || rx.negotiate
	t.written[i] = true
	rx.pkt = pkt
	return rx, true
}

// codecOf returns the codec with payload type pt, or whose retransmission
// payload type it is.
func (t *track) codecOf(pt uint8) (c *trackCodec, repair bool) {
	for i := range t.codecs {
		switch {
		case t.codecs[i].codec.PayloadType == pt:
			return &t.codecs[i], false
		case t.codecs[i].rtxPT != 0 && t.codecs[i].rtxPT == pt:
			return &t.codecs[i], true
		}
	}
	return nil, false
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
		codec:  t.codecs[0].codec,
		kf:     t.codecs[0].kf,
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
