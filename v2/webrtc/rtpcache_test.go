package webrtc

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/mrtp/v2/pipeline"
	"github.com/mengelbart/mrtp/v2/relay"
	"github.com/mengelbart/webrtc-go/jsep"
	"github.com/mengelbart/webrtc-go/media/keyframe"
	"github.com/mengelbart/webrtc-go/media/streams"
	"github.com/pion/rtp"
)

var (
	vp8Key   = []byte{0x10, 0x00, 0x9d, 0x01, 0x2a}
	vp8Delta = []byte{0x10, 0x01, 0x00, 0x00}
	h264SPS  = []byte{0x67, 0x42}
	h264IDR  = []byte{0x65, 0x88}
)

func rtpData(t *testing.T, pt uint8, ssrc uint32, seq uint16, ts uint32, payload []byte) []byte {
	t.Helper()
	b, err := (&rtp.Packet{
		Header:  rtp.Header{Version: 2, PayloadType: pt, SSRC: ssrc, SequenceNumber: seq, Timestamp: ts},
		Payload: payload,
	}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRTPPolicyVideo(t *testing.T) {
	pol := newRTPPolicy(jsep.KindVideo, keyframe.VP8)
	starts := func(seq uint16, ts uint32, payload []byte) bool {
		return pol.StartsGroup(&mrtp.RTPPacket{Data: rtpData(t, 96, 1, seq, ts, payload)})
	}
	for _, tc := range []struct {
		name    string
		seq     uint16
		ts      uint32
		payload []byte
		want    bool
	}{
		{"delta before any keyframe", 1, 1000, vp8Delta, false},
		{"keyframe", 2, 2000, vp8Key, true},
		{"delta", 3, 2000, vp8Delta, false},
		{"duplicate keyframe packet", 2, 2000, vp8Key, false},
		{"next keyframe", 4, 5000, vp8Key, true},
		{"retransmitted older keyframe", 2, 2000, vp8Key, false},
		{"retransmitted current keyframe", 4, 5000, vp8Key, false},
	} {
		if got := starts(tc.seq, tc.ts, tc.payload); got != tc.want {
			t.Errorf("%s: StartsGroup = %v, want %v", tc.name, got, tc.want)
		}
	}

	pkt := &mrtp.RTPPacket{Data: rtpData(t, 96, 1, 9, 9000, vp8Key)}
	pol.Restart()
	if !pol.StartsGroup(&mrtp.RTPPacket{Data: rtpData(t, 96, 1, 8, 8000, vp8Delta)}) {
		t.Error("packet after Restart does not start a group")
	}
	if pol.StartsGroup(&mrtp.RTPPacket{Data: rtpData(t, 96, 1, 8, 8000, vp8Delta)}) {
		t.Error("Restart outlasts one packet")
	}
	// The new source's timestamps are behind the old source's keyframe.
	if !pol.StartsGroup(&mrtp.RTPPacket{Data: rtpData(t, 96, 1, 10, 100, vp8Key)}) {
		t.Error("keyframe of the new source does not start a group")
	}
	pol.Seed(pkt)
	if pol.StartsGroup(pkt) {
		t.Error("packet seeded as a group start starts another")
	}
	if got := pol.Size(pkt); got != len(pkt.Data) {
		t.Errorf("Size = %d, want %d", got, len(pkt.Data))
	}
}

func TestRTPPolicyH264ParameterSets(t *testing.T) {
	pol := newRTPPolicy(jsep.KindVideo, keyframe.H264)
	sps := &mrtp.RTPPacket{Data: rtpData(t, 102, 1, 1, 3000, h264SPS)}
	idr := &mrtp.RTPPacket{Data: rtpData(t, 102, 1, 2, 3000, h264IDR)}
	if !pol.StartsGroup(sps) || pol.StartsGroup(idr) {
		t.Error("a keyframe of SPS and IDR must start one group")
	}
	pol.SetCodec(keyframe.VP8)
	if pol.StartsGroup(sps) {
		t.Error("H264 packet starts a VP8 group")
	}
}

func TestRTPPolicyAudio(t *testing.T) {
	pol := newRTPPolicy(jsep.KindAudio, 0)
	for i := range 3 {
		if !pol.StartsGroup(&mrtp.RTPPacket{Data: rtpData(t, 111, 1, uint16(i), uint32(i)*960, []byte{1, 2})}) {
			t.Fatalf("audio packet %d does not start a group", i)
		}
	}
}

// testPublisher returns a publisher with one video track of two layers that
// forwards the given codecs, and the relay track it publishes.
func testPublisher(t *testing.T, codecs ...jsep.Codec) (*publisher, *track) {
	t.Helper()
	r := relay.New(relay.Config{})
	t.Cleanup(func() { _ = r.Close() })
	rs, err := r.NewSession(Protocol)
	if err != nil {
		t.Fatal(err)
	}
	p := &publisher{
		client:   &client{log: slog.New(slog.NewTextHandler(io.Discard, nil))},
		resolver: streams.NewResolver(streams.Extensions{}),
		unknown:  map[uint32]bool{},
	}
	tr := &track{pub: p, id: "v", mid: "0", kind: jsep.KindVideo, rids: []string{"q", "h"}}
	for _, c := range codecs {
		tc := trackCodec{codec: c, kf: keyframeCodec(c), format: rtpFormat(c)}
		if c.PayloadType == 96 {
			tc.rtxPT = 97
		}
		tr.codecs = append(tr.codecs, tc)
	}
	tr.layers = make([]*layer, 2)
	tr.current = make([]*trackCodec, 2)
	tr.written = make([]bool, 2)
	tr.nack = true
	tr.rates = newTestRates()
	tr.rt, err = rs.Publish(relay.TrackInfo{Name: relay.TrackName{Namespace: "r/p", Name: "v"}, Layers: tr.rids})
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.setCaches(pipeline.CacheConfig{MaxGroups: 4}); err != nil {
		t.Fatal(err)
	}
	p.tracks = []*track{tr}
	p.resolver.Bind(100, streams.Stream{MID: "0", RID: "q"})
	p.resolver.Bind(200, streams.Stream{MID: "0", RID: "h"})
	p.resolver.Bind(300, streams.Stream{MID: "0", RID: "q"})
	return p, tr
}

func (p *publisher) feed(t *testing.T, data []byte) {
	t.Helper()
	pkt := &rtp.Packet{}
	if err := pkt.Unmarshal(data); err != nil {
		t.Fatal(err)
	}
	if rx, ok := p.receive(pkt, len(data), time.Now()); ok {
		p.write(rx)
	}
}

func TestPublisherWritesLayerCaches(t *testing.T) {
	vp8 := jsep.Codec{PayloadType: 96, Name: "VP8", ClockRate: 90000}
	p, tr := testPublisher(t, vp8)
	p.feed(t, rtpData(t, 96, 100, 1, 1000, vp8Key))
	p.feed(t, rtpData(t, 96, 100, 2, 1000, vp8Delta))
	p.feed(t, rtpData(t, 96, 100, 3, 4000, vp8Delta))
	p.feed(t, rtpData(t, 96, 200, 50, 1000, vp8Key))
	p.feed(t, rtpData(t, 96, 100, 4, 7000, vp8Key))
	// A retransmission of the first keyframe packet is dropped by NACK
	// filtering, a new SSRC of the layer starts a group.
	p.feed(t, rtpData(t, 96, 100, 1, 1000, vp8Key))
	p.feed(t, rtpData(t, 96, 300, 1, 9000, vp8Delta))

	count := func(c *pipeline.Cache[mrtp.RTPPacket], from uint64) (groups []int) {
		cur := c.CursorAt(from)
		for {
			ctx, cancel := timeoutCtx()
			pkt, e, err := cur.Next(ctx)
			cancel()
			if err != nil {
				return groups
			}
			pkt.Release()
			for uint64(len(groups)) <= e.Group-from {
				groups = append(groups, 0)
			}
			groups[e.Group-from]++
		}
	}
	if got := count(tr.caches[0], 0); len(got) != 3 || got[0] != 3 || got[1] != 1 || got[2] != 1 {
		t.Errorf("layer 0 groups = %v, want [3 1 1]", got)
	}
	if got := count(tr.caches[1], 0); len(got) != 1 || got[0] != 1 {
		t.Errorf("layer 1 groups = %v, want [1]", got)
	}
}

func TestPublisherCodecChange(t *testing.T) {
	vp8 := jsep.Codec{PayloadType: 96, Name: "VP8", ClockRate: 90000}
	h264 := jsep.Codec{PayloadType: 102, Name: "H264", ClockRate: 90000}
	p, tr := testPublisher(t, vp8, h264)
	p.feed(t, rtpData(t, 96, 100, 1, 1000, vp8Key))
	cur := tr.caches[0].Cursor()
	p.feed(t, rtpData(t, 96, 100, 2, 1000, vp8Delta))
	p.feed(t, rtpData(t, 102, 100, 3, 4000, h264SPS))
	p.feed(t, rtpData(t, 102, 100, 4, 4000, h264IDR))

	ctx, cancel := timeoutCtx()
	defer cancel()
	for range 2 {
		pkt, _, err := cur.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		pkt.Release()
	}
	_, _, err := cur.Next(ctx)
	fc, ok := asFormatChange(err)
	if !ok {
		t.Fatalf("Next = %v, want a format change", err)
	}
	if want := rtpFormat(h264); fc.Format != want {
		t.Fatalf("new format %v, want %v", fc.Format, want)
	}
	n := 0
	next := tr.caches[0].CursorAt(fc.Group)
	for {
		pkt, e, err := next.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		pkt.Release()
		if e.Group != fc.Group {
			t.Fatalf("keyframe of SPS and IDR split into groups")
		}
		if n++; n == 2 {
			break
		}
	}
}
