package moq

import (
	"bytes"
	"testing"
	"time"

	"github.com/mengelbart/mrtp/v2"
)

func TestFrameConfigRoundTrip(t *testing.T) {
	sent := time.UnixMicro(1_700_000_000_123_456)
	for _, tc := range []struct {
		name   string
		config *mrtp.VideoConfig
	}{
		{"none", nil},
		{"size only", &mrtp.VideoConfig{Width: 1280, Height: 720}},
		{"init data", &mrtp.VideoConfig{Width: 64, Height: 48, InitData: []byte{1, 2, 3}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := mrtp.EncodedFrame{Data: []byte("frame"), PTS: 40 * time.Millisecond, Keyframe: true, Config: tc.config}
			h, err := parseFrame(appendFrame(nil, &in, sent))
			if err != nil {
				t.Fatal(err)
			}
			if string(h.data) != "frame" || !h.keyframe || !h.sent.Equal(sent) {
				t.Fatalf("round trip mismatch: %+v", h)
			}
			if tc.config == nil {
				if h.config != nil {
					t.Fatalf("config %+v, want nil", h.config)
				}
				return
			}
			if h.config == nil || h.config.Width != tc.config.Width || h.config.Height != tc.config.Height ||
				!bytes.Equal(h.config.InitData, tc.config.InitData) {
				t.Fatalf("config %+v, want %+v", h.config, tc.config)
			}
		})
	}
}

func TestFrameConfigTruncated(t *testing.T) {
	in := mrtp.EncodedFrame{Config: &mrtp.VideoConfig{Width: 1, Height: 2, InitData: []byte{1, 2, 3}}}
	p := appendFrame(nil, &in, time.UnixMicro(1))
	for _, n := range []int{len(p) - 1, len(p) - 3} {
		if _, err := parseFrame(p[:n]); err == nil {
			t.Errorf("payload cut to %v bytes parsed", n)
		}
	}
}

func TestFrameRoundTrip(t *testing.T) {
	sent := time.UnixMicro(1_700_000_000_123_456)
	in := mrtp.EncodedFrame{Data: []byte("frame"), PTS: 40 * time.Millisecond, Duration: 20 * time.Millisecond, Keyframe: true}
	h, err := parseFrame(appendFrame(nil, &in, sent))
	if err != nil {
		t.Fatal(err)
	}
	if !h.keyframe || h.pts != in.PTS || h.duration != in.Duration || !h.sent.Equal(sent) || string(h.data) != string(in.Data) {
		t.Fatalf("round trip mismatch: %+v", h)
	}
	if _, err := parseFrame([]byte{0, 0x80}); err == nil {
		t.Fatal("truncated header parsed")
	}
}
