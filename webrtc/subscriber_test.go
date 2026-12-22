package webrtc

import (
	"fmt"
	"testing"

	"github.com/mengelbart/rtc/jsep"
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
