package forward

import (
	"testing"
	"time"

	"github.com/mengelbart/webrtc-go/media/keyframe"
	"github.com/pion/rtp"
)

func hdr(ssrc uint32, seq uint16, ts uint32) rtp.Header {
	return rtp.Header{SSRC: ssrc, SequenceNumber: seq, Timestamp: ts}
}

func TestRewriterSwitch(t *testing.T) {
	r := NewRewriter(99, 90000)
	t0 := time.Unix(1000, 0)
	h := hdr(1, 100, 5000)
	if r.Rewrite(&h, t0) {
		t.Fatal("forwarded before Switch")
	}
	r.Switch(1)
	for i := range uint16(3) {
		h := hdr(1, 100+i, 5000+uint32(i)*3000)
		if !r.Rewrite(&h, t0.Add(time.Duration(i)*33*time.Millisecond)) {
			t.Fatalf("packet %d dropped", i)
		}
		if h.SSRC != 99 || h.SequenceNumber != 100+i || h.Timestamp != 5000+uint32(i)*3000 {
			t.Fatalf("packet %d: got %+v", i, h)
		}
	}

	r.Switch(2)
	old := hdr(1, 103, 14000)
	if r.Rewrite(&old, t0) {
		t.Fatal("old source forwarded after Switch")
	}
	at := t0.Add(66*time.Millisecond + 100*time.Millisecond)
	h = hdr(2, 40000, 77)
	if !r.Rewrite(&h, at) {
		t.Fatal("new source dropped")
	}
	if h.SequenceNumber != 103 {
		t.Errorf("seq after switch = %d, want 103", h.SequenceNumber)
	}
	if want := uint32(11000 + 9000); h.Timestamp != want {
		t.Errorf("ts after switch = %d, want %d", h.Timestamp, want)
	}
	before := hdr(2, 39999, 0)
	if r.Rewrite(&before, at) {
		t.Error("packet from before the switch point forwarded")
	}
	lost := hdr(2, 40002, 77)
	if !r.Rewrite(&lost, at) || lost.SequenceNumber != 105 {
		t.Errorf("gap not kept: seq %d", lost.SequenceNumber)
	}
}

func TestRewriterLongStream(t *testing.T) {
	r := NewRewriter(99, 90000)
	r.Switch(1)
	now := time.Unix(1000, 0)
	seq := uint16(65000)
	for i := range 3 * 65536 {
		h := hdr(1, seq, uint32(i))
		if !r.Rewrite(&h, now) {
			t.Fatalf("packet %d dropped", i)
		}
		seq++
	}
	// A reordered packet late in the stream is still forwarded.
	h := hdr(1, seq-5, 0)
	if !r.Rewrite(&h, now) {
		t.Fatal("reordered packet dropped")
	}
}

// vp8 returns a VP8 payload, a keyframe start if key is set.
func vp8(key bool) []byte {
	if key {
		return []byte{0x10, 0x00, 0x9d, 0x01, 0x2a}
	}
	return []byte{0x10, 0x01, 0x00, 0x00}
}

func TestSelector(t *testing.T) {
	s := NewSelector(keyframe.VP8, 2)
	pkt := func(ssrc uint32, key bool) *rtp.Packet {
		return &rtp.Packet{Header: rtp.Header{SSRC: ssrc}, Payload: vp8(key)}
	}
	if fwd, _ := s.Process(0, pkt(10, false)); fwd {
		t.Fatal("forwarded before keyframe")
	}
	if layer, ok := s.Pending(); !ok || layer != 0 {
		t.Fatalf("Pending = %d, %v", layer, ok)
	}
	if fwd, sw := s.Process(0, pkt(10, true)); !fwd || !sw {
		t.Fatal("keyframe of target not forwarded as switch")
	}
	if fwd, _ := s.Process(1, pkt(20, true)); fwd {
		t.Fatal("other layer forwarded")
	}
	s.SetTarget(1)
	if fwd, _ := s.Process(1, pkt(20, false)); fwd {
		t.Fatal("switched without keyframe")
	}
	if fwd, _ := s.Process(0, pkt(10, false)); !fwd {
		t.Fatal("current layer not forwarded while switch waits")
	}
	if layer, ok := s.Pending(); !ok || layer != 1 {
		t.Fatalf("Pending = %d, %v", layer, ok)
	}
	if fwd, sw := s.Process(1, pkt(20, true)); !fwd || !sw {
		t.Fatal("switch not done at keyframe")
	}
	if fwd, _ := s.Process(0, pkt(10, true)); fwd {
		t.Fatal("old layer forwarded after switch")
	}
	if _, ok := s.Pending(); ok {
		t.Fatal("pending after switch")
	}

	// The current layer moves to a new SSRC.
	if fwd, _ := s.Process(1, pkt(30, false)); fwd {
		t.Fatal("new source forwarded before keyframe")
	}
	if layer, ok := s.Pending(); !ok || layer != 1 {
		t.Fatalf("Pending = %d, %v", layer, ok)
	}
	if fwd, sw := s.Process(1, pkt(30, true)); !fwd || !sw {
		t.Fatal("new source not forwarded as switch at keyframe")
	}
	if fwd, _ := s.Process(1, pkt(20, false)); fwd {
		t.Fatal("old source forwarded after switch")
	}
	if fwd, _ := s.Process(1, pkt(30, false)); !fwd {
		t.Fatal("new source not forwarded")
	}
	if _, ok := s.Pending(); ok {
		t.Fatal("pending after source switch")
	}
}

func TestRates(t *testing.T) {
	r := NewRates(2)
	now := time.Unix(1000, 0)
	for i := range 100 {
		r.Add(0, 1250, now.Add(time.Duration(i)*10*time.Millisecond))
	}
	end := now.Add(990 * time.Millisecond)
	if got := r.Bitrate(0, end); got < 950_000 || got > 1_050_000 {
		t.Errorf("Bitrate = %d, want about 1000000", got)
	}
	if got := r.Bitrate(1, end); got != 0 {
		t.Errorf("idle layer Bitrate = %d", got)
	}
	if got := r.Bitrate(0, end.Add(2*time.Second)); got != 0 {
		t.Errorf("Bitrate after silence = %d", got)
	}
}
