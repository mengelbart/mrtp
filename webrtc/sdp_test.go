package webrtc

import (
	"testing"

	"github.com/mengelbart/rtc/jsep"
)

func TestPickCodecFollowsOfferOrder(t *testing.T) {
	s := &jsep.Section{Kind: jsep.KindVideo, Codecs: []jsep.Codec{
		{PayloadType: 35, Name: "AV1"},
		{PayloadType: 36, Name: "rtx", Fmtp: "apt=35"},
		{PayloadType: 96, Name: "VP8"},
		{PayloadType: 98, Name: "VP9"},
	}}
	if c := pickCodec(s); c == nil || c.Name != "AV1" {
		t.Fatalf("pickCodec = %v, want AV1", c)
	}
	s.Codecs = []jsep.Codec{{PayloadType: 100, Name: "red"}, {PayloadType: 98, Name: "VP9"}, {PayloadType: 96, Name: "VP8"}}
	if c := pickCodec(s); c == nil || c.Name != "VP9" {
		t.Fatalf("pickCodec = %v, want VP9", c)
	}
	s.Codecs = []jsep.Codec{{PayloadType: 100, Name: "red"}}
	if c := pickCodec(s); c != nil {
		t.Fatalf("pickCodec = %v, want nil", c)
	}
}

func TestForwardableCodecs(t *testing.T) {
	s := &jsep.Section{Kind: jsep.KindVideo, Codecs: []jsep.Codec{
		{PayloadType: 96, Name: "VP8"},
		{PayloadType: 97, Name: "rtx", Fmtp: "apt=96"},
		{PayloadType: 100, Name: "red"},
		{PayloadType: 102, Name: "H264"},
	}}
	got := forwardableCodecs(s)
	if len(got) != 2 || got[0].codec.Name != "VP8" || got[1].codec.Name != "H264" {
		t.Fatalf("forwardableCodecs = %v", got)
	}
	if got[0].rtx == nil || got[0].rtx.PayloadType != 97 || got[1].rtx != nil {
		t.Fatalf("retransmission codecs = %v, %v", got[0].rtx, got[1].rtx)
	}
}

func TestOfferFmtp(t *testing.T) {
	const h264 = "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"
	for _, tc := range []struct{ name, fmtp, want string }{
		{"VP8", "", ""},
		{"VP8", "max-fs=12288;max-fr=60", ""},
		{"VP9", "", "profile-id=0"},
		{"VP9", "max-fs=12288;max-fr=60", "profile-id=0"},
		{"VP9", "profile-id=2", "profile-id=2"},
		{"AV1", "", "profile=0"},
		{"AV1", "level-idx=5;profile=1;tier=0", "profile=1"},
		{"H264", h264, h264},
		{"h264", "profile-level-id=42E034; level-asymmetry-allowed=1; packetization-mode=1", h264},
		{"H264", "profile-level-id=640c1f", "level-asymmetry-allowed=1;packetization-mode=0;profile-level-id=640c1f"},
		{"H264", "", "level-asymmetry-allowed=1;packetization-mode=0;profile-level-id=42001f"},
		{"opus", "maxplaybackrate=48000;stereo=1;useinbandfec=1", "minptime=10;useinbandfec=1"},
	} {
		if got := offerFmtp(jsep.Codec{Name: tc.name, Fmtp: tc.fmtp}); got != tc.want {
			t.Errorf("offerFmtp(%s %q) = %q, want %q", tc.name, tc.fmtp, got, tc.want)
		}
	}
}
