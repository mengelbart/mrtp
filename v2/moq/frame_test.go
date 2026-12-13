package moq

import (
	"bytes"
	"slices"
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

type objectCollector struct {
	got []Object
	eos bool
}

func (c *objectCollector) Negotiate(mrtp.Format) error { return nil }
func (c *objectCollector) Close() error                { return nil }
func (c *objectCollector) EndOfStream() error          { c.eos = true; return nil }
func (c *objectCollector) Write(p mrtp.Packet[Object]) error {
	c.got = append(c.got, *p.Value())
	p.Release()
	return nil
}

type frameCollector struct{ got []mrtp.EncodedFrame }

func (c *frameCollector) Negotiate(mrtp.Format) error { return nil }
func (c *frameCollector) Close() error                { return nil }
func (c *frameCollector) EndOfStream() error          { return nil }
func (c *frameCollector) Write(p mrtp.Packet[mrtp.EncodedFrame]) error {
	f := *p.Value()
	f.Data = append([]byte(nil), f.Data...)
	c.got = append(c.got, f)
	p.Release()
	return nil
}

func writeFrame(t *testing.T, m *FrameToObject, f mrtp.EncodedFrame) {
	t.Helper()
	p := framePool.Get()
	*p.Value() = f
	if err := m.Write(p); err != nil {
		t.Fatal(err)
	}
}

func TestFrameToObjectNumbersGroups(t *testing.T) {
	m := NewFrameToObject()
	out := &objectCollector{}
	if err := m.Connect(out); err != nil {
		t.Fatal(err)
	}
	for _, key := range []bool{true, false, false, true, false} {
		writeFrame(t, m, mrtp.EncodedFrame{Data: []byte("x"), Keyframe: key})
	}
	var ids [][2]uint64
	for _, o := range out.got {
		ids = append(ids, [2]uint64{o.Group, o.ID})
	}
	want := [][2]uint64{{0, 0}, {0, 1}, {0, 2}, {1, 0}, {1, 1}}
	if !slices.Equal(ids, want) {
		t.Fatalf("ids %v, want %v", ids, want)
	}
}

func TestFrameToObjectKeepsFrameIDs(t *testing.T) {
	m := NewFrameToObject()
	out := &objectCollector{}
	_ = m.Connect(out)
	writeFrame(t, m, mrtp.EncodedFrame{Keyframe: true, Group: 7, Object: 0})
	writeFrame(t, m, mrtp.EncodedFrame{Group: 7, Object: 1})
	if g, o := out.got[1].Group, out.got[1].ID; g != 7 || o != 1 {
		t.Fatalf("second object at %v/%v, want 7/1", g, o)
	}
}

func TestObjectToFrameRestoresFrames(t *testing.T) {
	cfg := &mrtp.VideoConfig{Width: 64, Height: 48, InitData: []byte{9}}
	in := mrtp.EncodedFrame{Data: []byte("frame"), PTS: 40 * time.Millisecond, Duration: 20 * time.Millisecond, Keyframe: true, Config: cfg}
	to := NewFrameToObject()
	objs := &objectCollector{}
	_ = to.Connect(objs)
	writeFrame(t, to, in)
	objs.got[0].Group = 3

	from := NewObjectToFrame()
	frames := &frameCollector{}
	_ = from.Connect(frames)
	p := objectPool.Get()
	*p.Value() = objs.got[0]
	if err := from.Write(p); err != nil {
		t.Fatal(err)
	}
	f := frames.got[0]
	if string(f.Data) != "frame" || f.PTS != in.PTS || f.Duration != in.Duration || !f.Keyframe ||
		f.Config == nil || f.Config.Width != 64 || !bytes.Equal(f.Config.InitData, cfg.InitData) ||
		f.Group != 3 || f.Object != 0 || f.Ingress.IsZero() {
		t.Fatalf("restored frame %+v", f)
	}
}
