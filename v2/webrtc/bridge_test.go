package webrtc

import (
	"testing"

	"github.com/mengelbart/mrtp/v2"
)

func TestFramePolicy(t *testing.T) {
	p := &framePolicy{}
	// The cache starts its first group itself, without asking.
	p.begin(true)
	// Frames of two packets: only the first packet of a keyframe asks.
	for i, tc := range []struct {
		key  bool
		want bool
	}{{false, false}, {true, true}, {false, false}, {true, true}} {
		p.begin(tc.key)
		if got := p.StartsGroup(nil); got != tc.want {
			t.Errorf("frame %d: first packet starts group = %v, want %v", i, got, tc.want)
		}
		if p.StartsGroup(nil) {
			t.Errorf("frame %d: second packet starts a group", i)
		}
	}
}

func TestBridgeCodec(t *testing.T) {
	for _, tc := range []struct {
		name string
		ok   bool
	}{{"VP8", true}, {"VP9", true}, {"H264", true}, {"AV1", true}, {"FAKE", false}} {
		c, _ := mrtp.NewCodec(tc.name)
		if _, ok := bridgeCodec(c); ok != tc.ok {
			t.Errorf("%s: ok = %v", tc.name, ok)
		}
	}
}
