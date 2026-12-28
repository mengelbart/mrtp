package webrtc

import (
	"fmt"
	"slices"
	"testing"

	"github.com/mengelbart/rtc/jsep"
	"github.com/mengelbart/rtc/media/pacer"
	"github.com/pion/rtcp"
)

func TestPayloadTypes(t *testing.T) {
	s := &subscriber{pts: map[codecConfig]outCodec{}}
	video := func(name, fmtp string) trackInfo {
		return trackInfo{kind: jsep.KindVideo, codec: jsep.Codec{Name: name, ClockRate: 90000, Fmtp: fmtp}}
	}
	alloc := func(ti trackInfo) outCodec {
		t.Helper()
		oc, ok := s.payloadTypesLocked(ti)
		if !ok {
			t.Fatalf("no payload type for %v", ti.codec)
		}
		return oc
	}

	h1 := alloc(video("H264", "profile-level-id=42e01f"))
	if h1 != outCodecs["h264"] {
		t.Errorf("first H264 = %v, want %v", h1, outCodecs["h264"])
	}
	if got := alloc(video("h264", "profile-level-id=42e01f")); got != h1 {
		t.Errorf("same configuration = %v, want %v", got, h1)
	}
	if h2 := alloc(video("H264", "profile-level-id=640c1f")); h2 == h1 {
		t.Errorf("second H264 configuration shares %v", h1)
	}
	alloc(video("VP8", ""))
	if opus := alloc(trackInfo{kind: jsep.KindAudio, codec: jsep.Codec{Name: "opus", ClockRate: 48000, Channels: 2}}); opus != outCodecs["opus"] {
		t.Errorf("opus = %v, want %v", opus, outCodecs["opus"])
	}

	used := map[uint8]bool{}
	for cfg, oc := range s.pts {
		for _, pt := range []uint8{oc.pt, oc.rtxPT} {
			if pt == 0 {
				continue
			}
			if used[pt] {
				t.Errorf("%v: payload type %d used twice", cfg, pt)
			}
			used[pt] = true
		}
	}

	for i := range 100 {
		if _, ok := s.payloadTypesLocked(video("VP9", fmt.Sprintf("profile-id=%d", i))); !ok {
			return
		}
	}
	t.Error("allocation never ran out of payload types")
}

// answerOffer answers offer, accepting CCFB for the sections in ccfb.
func answerOffer(t *testing.T, offer jsep.Local, ccfb ...bool) string {
	t.Helper()
	raw, err := jsep.Offer(offer)
	if err != nil {
		t.Fatal(err)
	}
	desc, err := jsep.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	l := jsep.Local{Transport: testParameters}
	for i, m := range offer.Media {
		a := jsep.Media{Mid: m.Mid, Kind: m.Kind, Direction: jsep.DirectionRecvOnly, Codecs: slices.Clone(m.Codecs[:1])}
		a.Codecs[0].Feedback = nil
		if ccfb[i] {
			a.Feedback = []string{jsep.FeedbackCCFB}
		}
		l.Media = append(l.Media, a)
	}
	answer, err := jsep.Answer(desc, l)
	if err != nil {
		t.Fatal(err)
	}
	return answer
}

// TestAnswerWithoutCCFB checks that a track added without CCFB to a connection
// relying on it is sent unpaced, and that active tracks cannot drop CCFB.
func TestAnswerWithoutCCFB(t *testing.T) {
	vp8 := jsep.Codec{PayloadType: 96, Name: "VP8", ClockRate: 90000}
	_, tr := testPublisher(t, vp8)
	s := testSubscriber()
	s.ccfb = true
	s.pacer = startPacer(t, pacer.Options{}, &sentPackets{})
	s.unpaced = startPacer(t, pacer.Options{}, &sentPackets{})
	d0 := newDownTrack(s, tr, vp8Info, outCodec{pt: 96, rtxPT: 97})
	d1 := newDownTrack(s, tr, vp8Info, outCodec{pt: 96, rtxPT: 97})
	t.Cleanup(d0.stop)
	t.Cleanup(d1.stop)
	offer := jsep.Local{Transport: testParameters, Media: []jsep.Media{subscribeMedia("0", d0), subscribeMedia("1", d1)}}
	answer := func(ccfb ...bool) error {
		s.offered, s.offeredDowns = &offer, []*downTrack{d0, d1}
		return s.handleAnswer(answerOffer(t, offer, ccfb...))
	}

	if err := answer(true, false); err != nil {
		t.Fatal(err)
	}
	if d0.pacer != s.pacer || !d0.usesCCFB() || d0.responder != nil {
		t.Error("track with CCFB is not paced with CCFB")
	}
	if d1.pacer != s.unpaced || d1.usesCCFB() || d1.responder == nil {
		t.Error("track without CCFB is not sent unpaced with retransmissions")
	}
	if err := answer(true, false); err != nil {
		t.Errorf("same answer again: %v", err)
	}
	if err := answer(false, false); err == nil {
		t.Error("answer dropping CCFB of an active track accepted")
	}
}

func TestSelectedFeedback(t *testing.T) {
	ccfb, tcc, nack := &rtcp.CCFeedbackReport{}, &rtcp.TransportLayerCC{}, &rtcp.TransportLayerNack{}
	pkts := []rtcp.Packet{ccfb, tcc, nack}
	if got := selectedFeedback(pkts, true); !slices.Equal(got, []rtcp.Packet{ccfb, nack}) {
		t.Errorf("with CCFB: %v", got)
	}
	if got := selectedFeedback(pkts, false); !slices.Equal(got, []rtcp.Packet{tcc, nack}) {
		t.Errorf("without CCFB: %v", got)
	}
}
