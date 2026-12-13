package rtp

import (
	"bytes"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/mrtp/v2/pipeline"
	"github.com/pion/rtp"
)

const (
	testMTU      = 1200
	testPT       = 99
	testSSRC     = 0xdeadbeef
	testInterval = 40 * time.Millisecond // 3600 ticks, exact at 90 kHz
	testFrames   = 10
	testWidth    = 640
	testHeight   = 360
)

// isKeyIndex says where the test streams have keyframes.
func isKeyIndex(i int) bool { return i == 0 || i == 5 }

type bitWriter struct {
	b []byte
	n int
}

func (w *bitWriter) u(n int, v uint64) {
	for i := n - 1; i >= 0; i-- {
		if w.n%8 == 0 {
			w.b = append(w.b, 0)
		}
		w.b[len(w.b)-1] |= byte(v>>i&1) << (7 - w.n%8)
		w.n++
	}
}

func (w *bitWriter) ue(v uint64) {
	v++
	bits := 0
	for x := v; x > 1; x >>= 1 {
		bits++
	}
	w.u(bits, 0)
	w.u(bits+1, v)
}

func (w *bitWriter) trailing() []byte {
	w.u(1, 1)
	return w.b
}

// noise returns n bytes that are never zero, so they cannot form an Annex-B
// start code.
func noise(r *rand.Rand, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(1 + r.IntN(255))
	}
	return b
}

func vp8Frame(r *rand.Rand, key bool, w, h, size int) []byte {
	b := noise(r, size)
	if !key {
		b[0] |= 1
		return b
	}
	b[0] &^= 1
	copy(b[3:], []byte{0x9d, 0x01, 0x2a, byte(w), byte(w >> 8), byte(h), byte(h >> 8)})
	return b
}

func vp9Frame(r *rand.Rand, key bool, w, h, size int) []byte {
	var bw bitWriter
	bw.u(2, 2) // frame marker
	bw.u(2, 0) // profile 0
	bw.u(1, 0) // show_existing_frame
	if key {
		bw.u(1, 0)
	} else {
		bw.u(1, 1)
	}
	bw.u(2, 1) // show_frame, error_resilient_mode
	if key {
		bw.u(24, 0x498342)
		bw.u(3, 2) // color_space
		bw.u(1, 0) // color_range
		bw.u(16, uint64(w-1))
		bw.u(16, uint64(h-1))
	}
	return append(bw.b, noise(r, size)...)
}

func spsNAL(profile uint64, w, h, cropBottom int) []byte {
	if cropBottom == 0 {
		cropBottom = ((h+15)/16*16 - h) / 2
	}
	var bw bitWriter
	bw.u(8, profile)
	bw.u(8, 0xc0)
	bw.u(8, 30)
	bw.ue(0)
	if profile == 100 {
		bw.ue(1) // chroma_format_idc
		bw.ue(0) // bit depths
		bw.ue(0)
		bw.u(1, 0) // qpprime
		bw.u(1, 1) // scaling matrix present
		for i := range 8 {
			if i == 1 { // one explicit 4x4 list
				bw.u(1, 1)
				for range 16 {
					bw.ue(0) // delta_scale 0
				}
				continue
			}
			bw.u(1, 0)
		}
	}
	bw.ue(0) // log2_max_frame_num_minus4
	bw.ue(2) // poc type 2
	bw.ue(1) // max_num_ref_frames
	bw.u(1, 0)
	bw.ue(uint64((w+15)/16 - 1))
	bw.ue(uint64((h+15)/16 - 1))
	bw.u(1, 1) // frame_mbs_only
	bw.u(1, 1) // direct_8x8
	if cropBottom > 0 {
		bw.u(1, 1)
		bw.ue(0)
		bw.ue(0)
		bw.ue(0)
		bw.ue(uint64(cropBottom))
	} else {
		bw.u(1, 0)
	}
	bw.u(1, 0) // vui
	return append([]byte{0x67}, bw.trailing()...)
}

var startCode = []byte{0, 0, 0, 1}

func h264Frame(r *rand.Rand, key bool, w, h, size int) []byte {
	var b []byte
	if key {
		b = append(b, startCode...)
		b = append(b, spsNAL(66, w, h, 0)...)
		b = append(b, startCode...)
		b = append(b, 0x68, 0xce, 0x3c, 0x80)
		b = append(b, startCode...)
		b = append(b, 0x65)
	} else {
		b = append(b, startCode...)
		b = append(b, 0x41)
	}
	return append(b, noise(r, size)...)
}

// av1OBU returns an OBU of type typ with a size field.
func av1OBU(typ byte, payload []byte) []byte {
	b := []byte{typ<<3 | 0x02}
	n := len(payload)
	for n >= 0x80 {
		b = append(b, byte(n)|0x80)
		n >>= 7
	}
	b = append(b, byte(n))
	return append(b, payload...)
}

func av1Frame(r *rand.Rand, key bool, w, h, size int) []byte {
	var b []byte
	if key {
		var bw bitWriter
		bw.u(7, 0) // profile, still_picture, reduced header, timing info, display delay
		bw.u(5, 0) // one operating point
		bw.u(12, 0)
		bw.u(5, 8) // level with a tier bit
		bw.u(1, 0)
		bw.u(4, 15)
		bw.u(4, 15)
		bw.u(16, uint64(w-1))
		bw.u(16, uint64(h-1))
		b = av1OBU(1, bw.trailing())
	}
	return append(b, av1OBU(6, noise(r, size))...)
}

func fakeFrame(r *rand.Rand, _ bool, _, _, size int) []byte { return noise(r, size) }

var codecCases = []struct {
	codec mrtp.Codec
	frame func(r *rand.Rand, key bool, w, h, size int) []byte
	// config is whether keyframes carry the picture size
	config bool
}{
	{mrtp.VP8, vp8Frame, true},
	{mrtp.VP9, vp9Frame, true},
	{mrtp.H264, h264Frame, true},
	{mrtp.Fake, fakeFrame, false},
	{mrtp.AV1, av1Frame, true},
}

var framePool = pipeline.NewPool(
	func() *mrtp.EncodedFrame { return &mrtp.EncodedFrame{} },
	func(f *mrtp.EncodedFrame) { *f = mrtp.EncodedFrame{} },
)

var rtpPool = pipeline.NewPool(
	func() *mrtp.RTPPacket { return &mrtp.RTPPacket{} },
	func(p *mrtp.RTPPacket) { p.Data = p.Data[:0] },
)

// sink collects what it is written, copying out of pooled values.
type sink[T any] struct {
	got  []T
	copy func(*T) T
	eos  bool
}

func (s *sink[T]) Negotiate(mrtp.Format) error { return nil }
func (s *sink[T]) Write(p mrtp.Packet[T]) error {
	defer p.Release()
	s.got = append(s.got, s.copy(p.Value()))
	return nil
}
func (s *sink[T]) EndOfStream() error { s.eos = true; return nil }
func (s *sink[T]) Close() error       { return nil }

func rtpSink() *sink[mrtp.RTPPacket] {
	return &sink[mrtp.RTPPacket]{copy: func(p *mrtp.RTPPacket) mrtp.RTPPacket {
		return mrtp.RTPPacket{Data: bytes.Clone(p.Data)}
	}}
}

func frameSink() *sink[mrtp.EncodedFrame] {
	return &sink[mrtp.EncodedFrame]{copy: func(f *mrtp.EncodedFrame) mrtp.EncodedFrame {
		c := *f
		c.Data = bytes.Clone(f.Data)
		return c
	}}
}

// packetize returns the packets of each frame.
func packetize(t *testing.T, cfg PacketizerConfig, frames []mrtp.EncodedFrame) [][]mrtp.RTPPacket {
	t.Helper()
	p := NewPacketizer(cfg)
	out := rtpSink()
	if err := p.Connect(out); err != nil {
		t.Fatal(err)
	}
	if err := p.Negotiate(mrtp.EncodedVideo{Codec: cfg.Codec}); err != nil {
		t.Fatal(err)
	}
	var groups [][]mrtp.RTPPacket
	for _, f := range frames {
		in := framePool.Get()
		*in.Value() = f
		before := len(out.got)
		if err := p.Write(in); err != nil {
			t.Fatal(err)
		}
		groups = append(groups, slicesClone(out.got[before:]))
	}
	return groups
}

func slicesClone(s []mrtp.RTPPacket) []mrtp.RTPPacket { return append([]mrtp.RTPPacket(nil), s...) }

// testStream builds testFrames frames of codec, three or four packets each.
func testStream(c int) []mrtp.EncodedFrame {
	tc := codecCases[c]
	r := rand.New(rand.NewPCG(1, uint64(c)))
	frames := make([]mrtp.EncodedFrame, testFrames)
	for i := range frames {
		size := 2500 + r.IntN(1500)
		if !isKeyIndex(i) {
			size = 2500 + r.IntN(1000)
		}
		frames[i] = mrtp.EncodedFrame{
			Data:     tc.frame(r, isKeyIndex(i), testWidth, testHeight, size),
			PTS:      time.Duration(i) * testInterval,
			Duration: testInterval,
			Keyframe: isKeyIndex(i),
		}
	}
	return frames
}

func packetizerConfig(c mrtp.Codec) PacketizerConfig {
	return PacketizerConfig{Codec: c, PayloadType: testPT, SSRC: testSSRC, MTU: testMTU}
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

// depacketize writes packets in order and returns the frames.
func depacketize(t *testing.T, c mrtp.Codec, wait time.Duration, step time.Duration, packets []mrtp.RTPPacket) (frames []mrtp.EncodedFrame, lost int) {
	t.Helper()
	d := NewDepacketizer(wait)
	clk := &clock{t: time.Unix(1000, 0)}
	d.now = clk.now
	d.OnLoss = func() { lost++ }
	out := frameSink()
	if err := d.Connect(out); err != nil {
		t.Fatal(err)
	}
	if err := d.Negotiate(mrtp.RTP{Codec: c, PayloadType: testPT, ClockRate: 90000}); err != nil {
		t.Fatal(err)
	}
	for _, p := range packets {
		clk.t = clk.t.Add(step)
		in := rtpPool.Get()
		in.Value().Data = bytes.Clone(p.Data)
		if err := d.Write(in); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.EndOfStream(); err != nil {
		t.Fatal(err)
	}
	if !out.eos {
		t.Fatal("end of stream not forwarded")
	}
	return out.got, lost
}

func flatten(groups [][]mrtp.RTPPacket) []mrtp.RTPPacket {
	var all []mrtp.RTPPacket
	for _, g := range groups {
		all = append(all, g...)
	}
	return all
}

// nals splits an Annex-B stream, which pion rewrites with its own start codes.
func nals(b []byte) [][]byte {
	var out [][]byte
	for len(b) > 0 {
		i := bytes.Index(b, []byte{0, 0, 1})
		if i < 0 {
			break
		}
		b = b[i+3:]
		j := bytes.Index(b, []byte{0, 0, 1})
		n := b
		if j >= 0 {
			n, b = b[:j], b[j:]
		} else {
			b = nil
		}
		out = append(out, bytes.TrimRight(n, "\x00"))
	}
	return out
}

func sameFrame(c mrtp.Codec, a, b []byte) bool {
	if c != mrtp.H264 {
		return bytes.Equal(a, b)
	}
	na, nb := nals(a), nals(b)
	if len(na) != len(nb) {
		return false
	}
	for i := range na {
		if !bytes.Equal(na[i], nb[i]) {
			return false
		}
	}
	return true
}

// checkFrames compares got with the sent frames at indexes want.
func checkFrames(t *testing.T, tc int, sent []mrtp.EncodedFrame, got []mrtp.EncodedFrame, want []int) {
	t.Helper()
	cc := codecCases[tc]
	if len(got) != len(want) {
		t.Fatalf("got %d frames, want %d", len(got), len(want))
	}
	for k, idx := range want {
		g, s := got[k], sent[idx]
		if !sameFrame(cc.codec, g.Data, s.Data) {
			t.Errorf("frame %d: data differs", idx)
		}
		if g.PTS-got[0].PTS != s.PTS-sent[want[0]].PTS {
			t.Errorf("frame %d: PTS offset %v, want %v", idx, g.PTS-got[0].PTS, s.PTS-sent[want[0]].PTS)
		}
		if cc.codec != mrtp.Fake && g.Keyframe != isKeyIndex(idx) {
			t.Errorf("frame %d: keyframe = %v", idx, g.Keyframe)
		}
		if g.Ingress.IsZero() {
			t.Errorf("frame %d: no ingress time", idx)
		}
		switch {
		case g.Keyframe && cc.config:
			if g.Config == nil || g.Config.Width != testWidth || g.Config.Height != testHeight {
				t.Errorf("frame %d: config = %+v, want %dx%d", idx, g.Config, testWidth, testHeight)
			}
		case !g.Keyframe && g.Config != nil:
			t.Errorf("frame %d: inter frame has config", idx)
		}
	}
}

func all(n int) []int {
	s := make([]int, n)
	for i := range s {
		s[i] = i
	}
	return s
}

func TestRoundTrip(t *testing.T) {
	for i, tc := range codecCases {
		t.Run(tc.codec.String(), func(t *testing.T) {
			sent := testStream(i)
			groups := packetize(t, packetizerConfig(tc.codec), sent)
			got, lost := depacketize(t, tc.codec, 50*time.Millisecond, 0, flatten(groups))
			checkFrames(t, i, sent, got, all(testFrames))
			if lost != 0 {
				t.Errorf("OnLoss called %d times", lost)
			}
			if got[0].Duration != 0 || got[1].Duration != testInterval {
				t.Errorf("durations %v, %v", got[0].Duration, got[1].Duration)
			}
		})
	}
}

func TestPacketizerHeaders(t *testing.T) {
	for i, tc := range codecCases {
		t.Run(tc.codec.String(), func(t *testing.T) {
			cfg := packetizerConfig(tc.codec)
			cfg.TimestampOffset = 1000
			groups := packetize(t, cfg, testStream(i))
			var prev *rtp.Header
			for fi, g := range groups {
				if len(g) < 2 && isKeyIndex(fi) {
					t.Errorf("keyframe %d fits one packet", fi)
				}
				for pi, raw := range g {
					if len(raw.Data) > testMTU {
						t.Errorf("packet of %d bytes exceeds MTU", len(raw.Data))
					}
					var h rtp.Header
					if _, err := h.Unmarshal(raw.Data); err != nil {
						t.Fatal(err)
					}
					if h.PayloadType != testPT || h.SSRC != testSSRC {
						t.Errorf("PT %d SSRC %x", h.PayloadType, h.SSRC)
					}
					if h.Marker != (pi == len(g)-1) {
						t.Errorf("frame %d packet %d: marker %v", fi, pi, h.Marker)
					}
					if want := uint32(1000 + fi*3600); h.Timestamp != want {
						t.Errorf("timestamp %d, want %d", h.Timestamp, want)
					}
					if prev != nil && h.SequenceNumber != prev.SequenceNumber+1 {
						t.Errorf("sequence %d after %d", h.SequenceNumber, prev.SequenceNumber)
					}
					prev = &h
				}
			}
		})
	}
}

func TestReorder(t *testing.T) {
	for i, tc := range codecCases {
		t.Run(tc.codec.String(), func(t *testing.T) {
			sent := testStream(i)
			packets := flatten(packetize(t, packetizerConfig(tc.codec), sent))
			for _, k := range []int{2, 5, 8, 11, 13} {
				packets[k], packets[k+1] = packets[k+1], packets[k]
			}
			packets[15], packets[17] = packets[17], packets[15]
			got, lost := depacketize(t, tc.codec, 50*time.Millisecond, 0, packets)
			checkFrames(t, i, sent, got, all(testFrames))
			if lost != 0 {
				t.Errorf("OnLoss called %d times", lost)
			}
		})
	}
}

func TestDuplicatesAreIgnored(t *testing.T) {
	sent := testStream(0)
	packets := flatten(packetize(t, packetizerConfig(mrtp.VP8), sent))
	packets = append(packets[:4:4], append([]mrtp.RTPPacket{packets[3]}, packets[4:]...)...)
	got, _ := depacketize(t, mrtp.VP8, 50*time.Millisecond, 0, packets)
	checkFrames(t, 0, sent, got, all(testFrames))
}

// loseInFrame removes packet n of frame f from the stream.
func loseInFrame(groups [][]mrtp.RTPPacket, f, n int) []mrtp.RTPPacket {
	var out []mrtp.RTPPacket
	for fi, g := range groups {
		for pi, p := range g {
			if fi == f && pi == n {
				continue
			}
			out = append(out, p)
		}
	}
	return out
}

func TestLossDropsUntilKeyframe(t *testing.T) {
	for i, tc := range codecCases {
		t.Run(tc.codec.String(), func(t *testing.T) {
			sent := testStream(i)
			groups := packetize(t, packetizerConfig(tc.codec), sent)
			// the clock advances past the wait with every packet
			got, lost := depacketize(t, tc.codec, 10*time.Millisecond, 20*time.Millisecond, loseInFrame(groups, 2, 1))
			if tc.codec == mrtp.Fake {
				checkFrames(t, i, sent, got, append([]int{0, 1}, []int{3, 4, 5, 6, 7, 8, 9}...))
				if lost != 0 {
					t.Errorf("OnLoss called %d times", lost)
				}
				return
			}
			checkFrames(t, i, sent, got, []int{0, 1, 5, 6, 7, 8, 9})
			if lost != 1 {
				t.Errorf("OnLoss called %d times, want 1", lost)
			}
		})
	}
}

func TestLostMarkerDropsFollowingFrame(t *testing.T) {
	sent := testStream(3)
	groups := packetize(t, packetizerConfig(mrtp.Fake), sent)
	got, _ := depacketize(t, mrtp.Fake, 10*time.Millisecond, 20*time.Millisecond, loseInFrame(groups, 2, len(groups[2])-1))
	checkFrames(t, 3, sent, got, []int{0, 1, 4, 5, 6, 7, 8, 9})
}

func TestStartMidStreamWaitsForKeyframe(t *testing.T) {
	for i, tc := range codecCases {
		if tc.codec == mrtp.Fake {
			continue
		}
		t.Run(tc.codec.String(), func(t *testing.T) {
			sent := testStream(i)
			groups := packetize(t, packetizerConfig(tc.codec), sent)
			got, lost := depacketize(t, tc.codec, 50*time.Millisecond, 0, flatten(groups[2:]))
			checkFrames(t, i, sent, got, []int{5, 6, 7, 8, 9})
			if lost != 0 {
				t.Errorf("OnLoss called %d times", lost)
			}
		})
	}
}

func TestTimestampWrap(t *testing.T) {
	cfg := packetizerConfig(mrtp.Fake)
	cfg.TimestampOffset = 0xffffffff - 2*3600
	sent := testStream(3)
	packets := flatten(packetize(t, cfg, sent))
	got, _ := depacketize(t, mrtp.Fake, 50*time.Millisecond, 0, packets)
	if len(got) != testFrames {
		t.Fatalf("got %d frames", len(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i].PTS-got[i-1].PTS != testInterval {
			t.Errorf("frame %d: PTS step %v", i, got[i].PTS-got[i-1].PTS)
		}
	}
}

func TestNegotiate(t *testing.T) {
	if err := NewDepacketizer(0).Negotiate(mrtp.EncodedVideo{Codec: mrtp.VP8}); err == nil {
		t.Error("depacketizer accepted encoded video")
	}
	p := NewPacketizer(packetizerConfig(mrtp.VP8))
	if err := p.Negotiate(mrtp.RTP{Codec: mrtp.VP8}); err == nil {
		t.Error("packetizer accepted RTP")
	}
	if err := p.Negotiate(mrtp.EncodedVideo{Codec: mrtp.VP9}); err == nil {
		t.Error("packetizer accepted another codec")
	}
	if f := p.Format(); f != (mrtp.RTP{Codec: mrtp.VP8, PayloadType: testPT, ClockRate: 90000}) {
		t.Errorf("format = %v", f)
	}
}

func TestParseConfig(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 7))
	check := func(name string, cfg *mrtp.VideoConfig, w, h uint) {
		t.Helper()
		if cfg == nil || cfg.Width != w || cfg.Height != h {
			t.Errorf("%s: config = %+v, want %dx%d", name, cfg, w, h)
		}
	}
	key, cfg := vp8Config(vp8Frame(r, true, 1280, 720, 50))
	if !key {
		t.Error("vp8 keyframe not detected")
	}
	check("vp8", cfg, 1280, 720)
	key, cfg = vp9Config(vp9Frame(r, true, 1920, 1080, 50))
	if !key {
		t.Error("vp9 keyframe not detected")
	}
	check("vp9", cfg, 1920, 1080)
	if key, _ := vp9Config(vp9Frame(r, false, 0, 0, 50)); key {
		t.Error("vp9 inter frame detected as keyframe")
	}
	check("h264 baseline", h264Config(append(startCode, spsNAL(66, 640, 480, 0)...)), 640, 480)
	check("h264 cropped", h264Config(append(startCode, spsNAL(66, 1920, 1080, 4)...)), 1920, 1080)
	check("h264 high", h264Config(append(startCode, spsNAL(100, 1280, 720, 0)...)), 1280, 720)
	check("av1", av1Config(av1Frame(r, true, 1920, 1080, 10)), 1920, 1080)
	if av1Config(av1Frame(r, false, 0, 0, 10)) != nil {
		t.Error("config from a frame without sequence header")
	}
	if h264Config(append(startCode, 0x65, 1, 2, 3)) != nil {
		t.Error("config from a frame without SPS")
	}
}
