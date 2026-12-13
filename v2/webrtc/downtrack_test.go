package webrtc

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/mrtp/v2/relay"
	"github.com/mengelbart/webrtc-go/jsep"
	"github.com/mengelbart/webrtc-go/media/pacer"
	"github.com/mengelbart/webrtc-go/transport"
	"github.com/pion/rtp"
)

var vp8Info = trackInfo{
	kind:  jsep.KindVideo,
	codec: jsep.Codec{PayloadType: 96, Name: "VP8", ClockRate: 90000},
	kf:    keyframeCodec(jsep.Codec{Name: "VP8"}),
	rids:  []string{"q", "h"},
}

func testSubscriber() *subscriber {
	conn := &connection{ready: make(chan struct{}), closed: make(chan struct{})}
	close(conn.ready)
	return &subscriber{client: &client{log: slog.New(slog.NewTextHandler(io.Discard, nil))}, conn: conn}
}

// sentPackets collects what a pacer writes.
type sentPackets struct {
	mu   sync.Mutex
	pkts []rtp.Packet
}

func (s *sentPackets) write(b []byte, _ transport.ECN) (time.Time, error) {
	var p rtp.Packet
	if err := p.Unmarshal(b); err == nil {
		p.Payload = append([]byte(nil), p.Payload...)
		s.mu.Lock()
		s.pkts = append(s.pkts, p)
		s.mu.Unlock()
	}
	return time.Now(), nil
}

func (s *sentPackets) wait(t *testing.T, n int) []rtp.Packet {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		got := append([]rtp.Packet(nil), s.pkts...)
		s.mu.Unlock()
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("got %d packets, want %d", len(got), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func startPacer(t *testing.T, opts pacer.Options, sent *sentPackets) *pacer.Pacer {
	t.Helper()
	p := pacer.New(nil, sent.write, opts)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = p.Run(ctx) }()
	return p
}

func rtpPacket(t *testing.T, ssrc uint32, seq uint16, ts uint32, payload []byte) mrtp.Packet[mrtp.RTPPacket] {
	t.Helper()
	p := rtpPool.Get()
	p.Value().Data = rtpData(t, 96, ssrc, seq, ts, payload)
	return p
}

func TestDownTrackWriteDropsWhenQueueFull(t *testing.T) {
	d := newDownTrack(testSubscriber(), nil, vp8Info, outCodec{pt: 100, rtxPT: 101})
	sent := &sentPackets{}
	p := pacer.New(nil, sent.write, pacer.Options{MaxQueue: 2})
	d.activate0(p)
	before := rtpPool.Outstanding()
	for i := range 4 {
		if err := d.Write(rtpPacket(t, 7, uint16(i), 1000, vp8Key)); err != nil {
			t.Fatalf("Write %d = %v, want a drop to be no error", i, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = p.Run(ctx) }()
	defer cancel()
	got := sent.wait(t, 2)
	time.Sleep(20 * time.Millisecond)
	if got = sent.wait(t, 2); len(got) != 2 {
		t.Fatalf("sent %d packets, want the 2 that fit the queue", len(got))
	}
	if got[0].SSRC != d.ssrc || got[0].PayloadType != 100 || got[1].SequenceNumber != got[0].SequenceNumber+1 {
		t.Fatalf("packets not rewritten: %+v %+v", got[0].Header, got[1].Header)
	}
	if got := rtpPool.Outstanding(); got != before {
		t.Fatalf("%d packets not released", got-before)
	}
}

func TestDownTrackWaitsForKeyframe(t *testing.T) {
	d := newDownTrack(testSubscriber(), nil, vp8Info, outCodec{pt: 100, rtxPT: 101})
	sent := &sentPackets{}
	d.activate0(startPacer(t, pacer.Options{}, sent))
	_ = d.Write(rtpPacket(t, 7, 1, 1000, vp8Delta))
	_ = d.Write(rtpPacket(t, 7, 2, 1000, vp8Key))
	_ = d.Write(rtpPacket(t, 7, 3, 2000, vp8Delta))
	// Another source is not forwarded before its keyframe.
	_ = d.Write(rtpPacket(t, 8, 10, 3000, vp8Delta))
	_ = d.Write(rtpPacket(t, 8, 11, 3000, vp8Key))
	_ = d.Write(rtpPacket(t, 8, 12, 4000, vp8Delta))
	got := sent.wait(t, 4)
	time.Sleep(20 * time.Millisecond)
	got = sent.wait(t, 4)
	if len(got) != 4 {
		t.Fatalf("sent %d packets, want 4", len(got))
	}
	for i, p := range got {
		if p.SSRC != d.ssrc || p.SequenceNumber != got[0].SequenceNumber+uint16(i) {
			t.Fatalf("packet %d: %+v", i, p.Header)
		}
	}
}

func TestDownTrackNegotiate(t *testing.T) {
	d := newDownTrack(testSubscriber(), nil, vp8Info, outCodec{pt: 100, rtxPT: 101})
	vp8 := rtpFormat(vp8Info.codec)
	if err := d.Negotiate(vp8); err != nil {
		t.Fatalf("Negotiate of the offered codec = %v", err)
	}
	if err := d.Negotiate(rtpFormat(jsep.Codec{PayloadType: 102, Name: "H264"})); err == nil {
		t.Fatal("Negotiate of another codec succeeded")
	}
	if err := d.Negotiate(mrtp.RTCP{}); err == nil {
		t.Fatal("Negotiate of another format succeeded")
	}
}

// activate0 makes the downTrack forward through p without a subscriber graph.
func (d *downTrack) activate0(p *pacer.Pacer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pacer = p
}

func TestDownTrackSwitchesLayers(t *testing.T) {
	vp8 := jsep.Codec{PayloadType: 96, Name: "VP8", ClockRate: 90000}
	p, tr := testPublisher(t, vp8)
	tr.rates = newTestRates()
	sub := testSubscriber()
	d := newDownTrack(sub, tr, vp8Info, outCodec{pt: 100, rtxPT: 101})
	sent := &sentPackets{}
	d.activate(startPacer(t, pacer.Options{}, sent), false)
	defer d.stop()

	p.feed(t, rtpData(t, 96, 100, 1, 1000, vp8Key))
	p.feed(t, rtpData(t, 96, 200, 1, 1000, vp8Key))
	p.feed(t, rtpData(t, 96, 100, 2, 1000, vp8Delta))
	got := sent.wait(t, 2)
	if got[0].SSRC != d.ssrc {
		t.Fatalf("SSRC %d, want %d", got[0].SSRC, d.ssrc)
	}

	// Both layers have a rate, so a budget for both selects the upper one
	// after the hold time.
	now := time.Now()
	for i := range 50 {
		tr.rates.Add(0, 1000, now.Add(-time.Duration(i)*10*time.Millisecond))
		tr.rates.Add(1, 2000, now.Add(-time.Duration(i)*10*time.Millisecond))
	}
	d.allocate(math.MaxUint64, now)
	d.mu.Lock()
	d.upSince = now.Add(-2 * upswitchHold)
	d.mu.Unlock()
	d.allocate(math.MaxUint64, now)
	if tg := d.cur.Target(); tg != 1 {
		t.Fatalf("target %d, want 1", tg)
	}
	p.feed(t, rtpData(t, 96, 100, 3, 4000, vp8Delta))
	p.feed(t, rtpData(t, 96, 200, 2, 4000, vp8Delta))
	p.feed(t, rtpData(t, 96, 200, 3, 7000, vp8Key))
	p.feed(t, rtpData(t, 96, 200, 4, 7000, vp8Delta))
	p.feed(t, rtpData(t, 96, 100, 4, 7000, vp8Delta))
	got = sent.wait(t, 5)
	time.Sleep(20 * time.Millisecond)
	got = sent.wait(t, 5)
	if len(got) != 5 {
		t.Fatalf("sent %d packets, want 5", len(got))
	}
	if l, _ := d.cur.Current(); l != 1 {
		t.Fatalf("Current = %d, want 1", l)
	}
	for i := 1; i < len(got); i++ {
		if got[i].SSRC != d.ssrc || got[i].SequenceNumber != got[i-1].SequenceNumber+1 {
			t.Fatalf("sequence broken at %d: %+v after %+v", i, got[i].Header, got[i-1].Header)
		}
	}
}

// keyRecorder records the keyframe requests a track's subscribers send.
type keyRecorder struct {
	mu   sync.Mutex
	reqs []mrtp.KeyFrameRequest
}

func (r *keyRecorder) Control(e mrtp.ControlEvent) error {
	if req, ok := e.(mrtp.KeyFrameRequest); ok {
		r.mu.Lock()
		r.reqs = append(r.reqs, req)
		r.mu.Unlock()
	}
	return nil
}

func (r *keyRecorder) requests() []mrtp.KeyFrameRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]mrtp.KeyFrameRequest(nil), r.reqs...)
}

func TestDownTrackLateJoinerWaitsForNextGroup(t *testing.T) {
	vp8 := jsep.Codec{PayloadType: 96, Name: "VP8", ClockRate: 90000}
	p, tr := testPublisher(t, vp8)
	rec := &keyRecorder{}
	relay.SetUpstream(tr.rt, rec)
	p.feed(t, rtpData(t, 96, 100, 1, 1000, vp8Key))
	p.feed(t, rtpData(t, 96, 100, 2, 4000, vp8Delta))
	time.Sleep(5 * time.Millisecond)

	sub := testSubscriber()
	sub.joinAge = time.Millisecond
	d := newDownTrack(sub, tr, vp8Info, outCodec{pt: 100, rtxPT: 101})
	sent := &sentPackets{}
	d.activate(startPacer(t, pacer.Options{}, sent), false)
	defer d.stop()

	d.allocate(math.MaxUint64, time.Now())
	if reqs := rec.requests(); len(reqs) != 1 || reqs[0].Layer != 0 {
		t.Fatalf("keyframe requests %v, want one of layer 0", reqs)
	}
	time.Sleep(20 * time.Millisecond)
	if got := sent.wait(t, 0); len(got) != 0 {
		t.Fatalf("sent %d packets of the stale group", len(got))
	}
	p.feed(t, rtpData(t, 96, 100, 3, 7000, vp8Key))
	got := sent.wait(t, 1)
	if len(got) != 1 || !bytes.Equal(got[0].Payload, vp8Key) {
		t.Fatalf("sent %d packets, want the new keyframe", len(got))
	}
}

func TestDemandBps(t *testing.T) {
	for _, tc := range []struct {
		budget uint64
		want   int
	}{
		{math.MaxUint64, 0},
		{0, 1},
		{500_000, 500_000},
		{math.MaxUint64 - 1, math.MaxInt},
	} {
		if got := demandBps(tc.budget); got != tc.want {
			t.Errorf("demandBps(%d) = %d, want %d", tc.budget, got, tc.want)
		}
	}
}
