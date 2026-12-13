package webrtc

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/mrtp/v2/element/rtp"
	"github.com/mengelbart/mrtp/v2/pipeline"
	"github.com/mengelbart/mrtp/v2/relay"
	"github.com/mengelbart/webrtc-go/jsep"
)

// depacketizeWait is how long the depacketizer of a bridged track waits for a
// missing packet, such as a retransmission.
const depacketizeWait = 100 * time.Millisecond

// rtpToFrames derives the frame cache of a layer from its RTP cache. A loss
// asks for a keyframe of the layer.
func (s *Server) rtpToFrames(layer int, cur *pipeline.CacheCursor[mrtp.RTPPacket]) (*pipeline.Graph, *pipeline.Cache[mrtp.EncodedFrame], error) {
	f, ok := cur.Format().(mrtp.RTP)
	if !ok {
		return nil, nil, fmt.Errorf("webrtc: RTP cache has format %v", cur.Format())
	}
	cache := relay.NewFrameCache(s.cfg.Cache, layer)
	if err := cache.Negotiate(mrtp.EncodedVideo{Codec: f.Codec}); err != nil {
		return nil, nil, err
	}
	pump := pipeline.NewPump[mrtp.RTPPacket]()
	d := rtp.NewDepacketizer(depacketizeWait)
	d.OnLoss = func() { _ = cur.Control(mrtp.KeyFrameRequest{Layer: layer}) }
	g := pipeline.NewGraph()
	if err := errors.Join(g.Attach(cur, pump), g.Connect(pump, d), g.Connect[mrtp.EncodedFrame](d, cache)); err != nil {
		return nil, nil, err
	}
	return g, cache, nil
}

// framePolicy is the pipeline.CachePolicy of an RTP cache derived from
// frames. The first packet of a keyframe starts a group, which frameMarker
// tells it from the frame.
type framePolicy struct {
	mu sync.Mutex
	// began is set once the first frame was marked, pending if the next
	// packet starts a group.
	began, pending bool
}

// begin is called before the packets of a frame are written.
func (p *framePolicy) begin(key bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// The cache starts its first group without asking the policy.
	p.pending, p.began = p.began && key, true
}

// StartsGroup implements pipeline.CachePolicy.
func (p *framePolicy) StartsGroup(*mrtp.RTPPacket) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	start := p.pending
	p.pending = false
	return start
}

// Size implements pipeline.CachePolicy.
func (*framePolicy) Size(pkt *mrtp.RTPPacket) int { return len(pkt.Data) }

// frameMarker passes frames on and tells pol which of them are keyframes.
type frameMarker struct {
	pol    *framePolicy
	format mrtp.Format
	down   mrtp.Sink[mrtp.EncodedFrame]
}

func (m *frameMarker) Negotiate(mrtp.Format) error { return nil }

func (m *frameMarker) Format() mrtp.Format { return m.format }

func (m *frameMarker) Connect(s mrtp.Sink[mrtp.EncodedFrame]) error {
	if m.down != nil {
		return errors.New("webrtc: frame marker is already connected")
	}
	m.down = s
	return nil
}

func (m *frameMarker) Write(p mrtp.Packet[mrtp.EncodedFrame]) error {
	m.pol.begin(p.Value().Keyframe)
	return m.down.Write(p)
}

func (m *frameMarker) EndOfStream() error { return m.down.EndOfStream() }

func (m *frameMarker) Close() error { return nil }

// framesToRTP derives the RTP cache of a layer from its frame cache. Each
// derived cache has its own SSRC, so a downTrack sees a rebuilt cache as a new
// source. The payload type is rewritten by every downTrack.
func (s *Server) framesToRTP(layer int, cur *pipeline.CacheCursor[mrtp.EncodedFrame]) (*pipeline.Graph, *pipeline.Cache[mrtp.RTPPacket], error) {
	v, ok := cur.Format().(mrtp.EncodedVideo)
	if !ok {
		return nil, nil, fmt.Errorf("webrtc: frame cache has format %v", cur.Format())
	}
	pk := rtp.NewPacketizer(rtp.PacketizerConfig{
		Codec:       v.Codec,
		PayloadType: mrtp.DefaultPayloadType,
		SSRC:        rand.Uint32() | 1,
	})
	pol := &framePolicy{}
	cache := pipeline.NewCache(s.cfg.Cache, pol)
	if err := cache.Negotiate(pk.Format()); err != nil {
		return nil, nil, err
	}
	pump := pipeline.NewPump[mrtp.EncodedFrame]()
	m := &frameMarker{pol: pol, format: v}
	g := pipeline.NewGraph()
	if err := errors.Join(g.Attach(cur, pump), g.Connect(pump, m), g.Connect[mrtp.EncodedFrame](m, pk), g.Connect[mrtp.RTPPacket](pk, cache)); err != nil {
		return nil, nil, err
	}
	return g, cache, nil
}

// frameUpstream is the upstream of a video track that another protocol
// published, forwarded as RTP packetized from its frames.
type frameUpstream struct {
	rt        *relay.Track
	trackInfo trackInfo
}

func (u *frameUpstream) info() trackInfo { return u.trackInfo }

func (u *frameUpstream) relayTrack() *relay.Track { return u.rt }

// bitrate is not measured, so the track is never switched or probed for.
func (*frameUpstream) bitrate(int, time.Time) uint64 { return 0 }

var _ upstream = (*frameUpstream)(nil)

// bridgeCodec returns the jsep codec the frames of c are offered with.
func bridgeCodec(c mrtp.Codec) (jsep.Codec, bool) {
	jc := jsep.Codec{Name: c.String(), ClockRate: uint32(c.ClockRate())}
	switch c {
	case mrtp.VP8, mrtp.AV1:
	case mrtp.VP9:
		jc.Fmtp = "profile-id=0"
	case mrtp.H264:
		jc.Fmtp = "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"
	default:
		return jsep.Codec{}, false
	}
	return jc, true
}

// sanitizeID returns name as an msid track id.
func sanitizeID(name string) string {
	b := []byte(name)
	for i, c := range b {
		if !validName(string(c)) {
			b[i] = '_'
		}
	}
	return string(b[:min(len(b), 64)])
}

// bridgeNames splits the namespace of a track into the room and participant
// it joins.
func bridgeNames(t *relay.Track) (room, participant string, ok bool) {
	room, participant, ok = strings.Cut(t.Name().Namespace, "/")
	ok = ok && room != "" && validName(participant) && t.Publisher().Protocol() != Protocol
	return room, participant, ok
}

// onTrack bridges the video tracks other protocols publish in a namespace
// room/participant to the room. It runs with the relay locked.
func (s *Server) onTrack(t *relay.Track, published bool) {
	room, participant, ok := bridgeNames(t)
	if !ok {
		return
	}
	if published {
		go s.bridge(t, room, participant)
	} else {
		go s.unbridge(t, room)
	}
}

// frameFormat returns the format of the frames of t once its codec is known.
func (s *Server) frameFormat(ctx context.Context, t *relay.Track) (mrtp.EncodedVideo, error) {
	if v, ok := t.Format().(mrtp.EncodedVideo); ok {
		return v, nil
	}
	if s.cfg.FrameFormat == nil {
		return mrtp.EncodedVideo{}, errors.New("no frame format")
	}
	return s.cfg.FrameFormat(ctx, t.Name())
}

// bridge adds t to its room once its codec is known.
func (s *Server) bridge(t *relay.Track, room, participant string) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-t.Done()
		cancel()
	}()
	v, err := s.frameFormat(ctx, t)
	if err != nil {
		s.log.Debug("track not bridged", "track", t.Name(), "err", err)
		return
	}
	codec, ok := bridgeCodec(v.Codec)
	if !ok {
		s.log.Warn("track not bridged, codec not supported", "track", t.Name(), "codec", v.Codec)
		return
	}
	up := &frameUpstream{rt: t, trackInfo: trackInfo{
		name:   t.Name(),
		stream: participant,
		id:     sanitizeID(t.Name().Name),
		kind:   jsep.KindVideo,
		codec:  codec,
		kf:     keyframeCodec(codec),
		rids:   []string{""},
	}}

	s.mu.Lock()
	select {
	case <-t.Done():
		s.mu.Unlock()
		return
	default:
	}
	r := s.roomLocked(room)
	r.bridged[t] = up
	var subs []*subscriber
	for _, c := range r.clients {
		c.sub.add([]upstream{up})
		subs = append(subs, c.sub)
	}
	s.mu.Unlock()
	s.log.Info("track bridged", "track", t.Name(), "codec", v.Codec)
	for _, sub := range subs {
		sub.negotiate()
	}
}

// unbridge removes t from its room.
func (s *Server) unbridge(t *relay.Track, room string) {
	s.mu.Lock()
	r := s.rooms[room]
	if r == nil || r.bridged[t] == nil {
		s.mu.Unlock()
		return
	}
	up := r.bridged[t]
	delete(r.bridged, t)
	var subs []*subscriber
	for _, c := range r.clients {
		c.sub.remove([]upstream{up})
		subs = append(subs, c.sub)
	}
	s.dropEmptyLocked(r)
	s.mu.Unlock()
	for _, sub := range subs {
		sub.negotiate()
	}
}
