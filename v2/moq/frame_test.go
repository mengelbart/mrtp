package moq

import (
	"bytes"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/mrtp/v2/pipeline"
	"github.com/mengelbart/mrtp/v2/relay"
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
			h, err := parseFrame(appendFrame(nil, &in, mrtp.VP9, sent))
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
	p := appendFrame(nil, &in, mrtp.VP9, time.UnixMicro(1))
	for _, n := range []int{len(p) - 1, len(p) - 3} {
		if _, err := parseFrame(p[:n]); err == nil {
			t.Errorf("payload cut to %v bytes parsed", n)
		}
	}
}

func TestFrameRoundTrip(t *testing.T) {
	sent := time.UnixMicro(1_700_000_000_123_456)
	in := mrtp.EncodedFrame{Data: []byte("frame"), PTS: 40 * time.Millisecond, Duration: 20 * time.Millisecond, Keyframe: true}
	h, err := parseFrame(appendFrame(nil, &in, mrtp.VP9, sent))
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

type frameCollector struct {
	got     []mrtp.EncodedFrame
	formats []mrtp.Format
}

func (c *frameCollector) Negotiate(f mrtp.Format) error { c.formats = append(c.formats, f); return nil }
func (c *frameCollector) Close() error                  { return nil }
func (c *frameCollector) EndOfStream() error            { return nil }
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

	from := NewObjectToFrame(mrtp.Fake)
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

func TestFrameCodecRoundTrip(t *testing.T) {
	key := mrtp.EncodedFrame{Data: []byte("k"), Keyframe: true}
	h, err := parseFrame(appendFrame(nil, &key, mrtp.AV1, time.UnixMicro(1)))
	if err != nil || !h.hasCodec || h.codec != mrtp.AV1 || string(h.data) != "k" {
		t.Fatalf("keyframe header %+v, %v", h, err)
	}
	delta := mrtp.EncodedFrame{Data: []byte("d")}
	h, err = parseFrame(appendFrame(nil, &delta, mrtp.AV1, time.UnixMicro(1)))
	if err != nil || h.hasCodec || string(h.data) != "d" {
		t.Fatalf("delta header %+v, %v", h, err)
	}
	withConfig := mrtp.EncodedFrame{Data: []byte("c"), Config: &mrtp.VideoConfig{Width: 2, Height: 3, InitData: []byte{7}}}
	h, err = parseFrame(appendFrame(nil, &withConfig, mrtp.VP8, time.UnixMicro(1)))
	if err != nil || !h.hasCodec || h.codec != mrtp.VP8 || h.config == nil || h.config.Height != 3 || string(h.data) != "c" {
		t.Fatalf("config header %+v, %v", h, err)
	}
}

func TestFrameToObjectWritesNegotiatedCodec(t *testing.T) {
	m := NewFrameToObject()
	out := &objectCollector{}
	_ = m.Connect(out)
	if err := m.Negotiate(mrtp.EncodedVideo{Codec: mrtp.VP9}); err != nil {
		t.Fatal(err)
	}
	if f := m.Format(); f != (Objects{Codec: mrtp.VP9, HasCodec: true}) {
		t.Fatalf("format %v", f)
	}
	writeFrame(t, m, mrtp.EncodedFrame{Data: []byte("x"), Keyframe: true})
	writeFrame(t, m, mrtp.EncodedFrame{Data: []byte("x")})
	// A codec change starts a group even without a keyframe flag.
	_ = m.Negotiate(mrtp.EncodedVideo{Codec: mrtp.AV1})
	writeFrame(t, m, mrtp.EncodedFrame{Data: []byte("x"), Keyframe: true})
	h0, _ := parseFrame(out.got[0].Payload)
	h2, _ := parseFrame(out.got[2].Payload)
	if !h0.hasCodec || h0.codec != mrtp.VP9 || !h2.hasCodec || h2.codec != mrtp.AV1 || out.got[2].Group != 1 {
		t.Fatalf("headers %+v %+v, group %v", h0, h2, out.got[2].Group)
	}
}

func TestObjectToFrameTakesCodecFromHeader(t *testing.T) {
	from := NewObjectToFrame(mrtp.VP8)
	frames := &frameCollector{}
	_ = from.Connect(frames)
	write := func(f mrtp.EncodedFrame, codec mrtp.Codec, group uint64) {
		t.Helper()
		p := objectPool.Get()
		*p.Value() = Object{Group: group, Payload: appendFrame(nil, &f, codec, time.Now())}
		if err := from.Write(p); err != nil {
			t.Fatal(err)
		}
	}
	write(mrtp.EncodedFrame{Keyframe: true}, mrtp.VP8, 0)
	write(mrtp.EncodedFrame{}, mrtp.VP8, 0)
	if len(frames.formats) != 0 {
		t.Fatalf("renegotiated for the same codec: %v", frames.formats)
	}
	write(mrtp.EncodedFrame{Keyframe: true}, mrtp.H264, 1)
	if len(frames.formats) != 1 || frames.formats[0] != (mrtp.EncodedVideo{Codec: mrtp.H264}) {
		t.Fatalf("formats %v, want one renegotiation to H264", frames.formats)
	}
	if from.Format() != (mrtp.EncodedVideo{Codec: mrtp.H264}) || len(frames.got) != 3 {
		t.Fatalf("format %v, %d frames", from.Format(), len(frames.got))
	}
}

type controlRecorder struct{ got []mrtp.ControlEvent }

func (c *controlRecorder) Control(e mrtp.ControlEvent) error {
	c.got = append(c.got, e)
	return nil
}

func TestFrameMappersPassControlUpstream(t *testing.T) {
	for name, e := range map[string]interface {
		mrtp.Controllable
		mrtp.ControlLinker
	}{"frame to object": NewFrameToObject(), "object to frame": NewObjectToFrame(mrtp.VP8)} {
		rec := &controlRecorder{}
		e.LinkControl(rec)
		want := mrtp.KeyFrameRequest{Layer: 1}
		if err := e.Control(want); err != nil || len(rec.got) != 1 || rec.got[0] != want {
			t.Fatalf("%s: err %v, upstream got %v", name, err, rec.got)
		}
	}
}

func TestObjectCacheControlReachesFrameSource(t *testing.T) {
	frames := relay.NewFrameCache(pipeline.CacheConfig{}, 0)
	if err := frames.Negotiate(mrtp.EncodedVideo{Codec: mrtp.VP8}); err != nil {
		t.Fatal(err)
	}
	rec := &controlRecorder{}
	frames.HandleControl(rec)
	objects := newObjectCache(pipeline.CacheConfig{})
	pump := pipeline.NewPump[mrtp.EncodedFrame]()
	m := NewFrameToObject()
	g := pipeline.NewGraph()
	if err := errors.Join(g.Attach(frames.Cursor(), pump), g.Connect(pump, m), g.Connect[Object](m, objectSink{objects})); err != nil {
		t.Fatal(err)
	}
	if err := g.Bind(); err != nil {
		t.Fatal(err)
	}
	want := mrtp.KeyFrameRequest{Layer: 3}
	if err := objects.Cursor().Control(want); err != nil || len(rec.got) != 1 || rec.got[0] != want {
		t.Fatalf("err %v, frame cache handler got %v", err, rec.got)
	}
}
