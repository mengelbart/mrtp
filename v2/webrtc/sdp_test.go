package webrtc

import (
	"testing"

	"github.com/mengelbart/webrtc-go/jsep"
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
