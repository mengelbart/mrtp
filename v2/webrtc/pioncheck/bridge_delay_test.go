package pioncheck_test

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/mrtp/v2/moq"
	"github.com/mengelbart/mrtp/v2/pipeline"
	mwebrtc "github.com/mengelbart/mrtp/v2/webrtc"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	pion "github.com/pion/webrtc/v4"
	"github.com/quic-go/quic-go"
)

const (
	delayFPS      = 30
	delayDuration = 20 * time.Second
	delayWarmup   = time.Second
	delayKeyEvery = delayFPS
	delayKeySize  = 30000
	delayDeltaLen = 3000
	delayRTPChunk = 999
)

// stamps records one time per frame index.
type stamps struct {
	mu sync.Mutex
	m  map[int]time.Time
}

func newStamps() *stamps { return &stamps{m: map[int]time.Time{}} }

func (s *stamps) set(i int, t time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[i]; !ok {
		s.m[i] = t
	}
}

func (s *stamps) get(i int) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.m[i]
	return t, ok
}

// delayFrame returns the VP8 frame i, a keyframe every second.
func delayFrame(i int) []byte {
	key := i%delayKeyEvery == 0
	size := delayDeltaLen
	if key {
		size = delayKeySize
	}
	b := make([]byte, size)
	for j := range b {
		b[j] = byte(rand.IntN(256))
	}
	if !key {
		b[0] |= 1
		return b
	}
	b[0] &^= 1
	copy(b[3:], []byte{0x9d, 0x01, 0x2a, 0x80, 0x02, 0xe0, 0x01}) // 640x480
	return b
}

// publishTimedVP8 publishes one VP8 track over WebRTC and records the time
// each frame is handed to the sender.
func (c *testClient) publishTimedVP8(trackID string, sent *stamps, done <-chan struct{}) {
	c.t.Helper()
	pc, err := c.api.NewPeerConnection(pion.Configuration{})
	if err != nil {
		c.t.Fatal(err)
	}
	c.mu.Lock()
	c.pub = pc
	c.mu.Unlock()
	track, err := pion.NewTrackLocalStaticRTP(pion.RTPCodecCapability{MimeType: pion.MimeTypeVP8, ClockRate: 90000}, trackID, c.name)
	if err != nil {
		c.t.Fatal(err)
	}
	tr, err := pc.AddTransceiverFromTrack(track, pion.RTPTransceiverInit{Direction: pion.RTPTransceiverDirectionSendonly})
	if err != nil {
		c.t.Fatal(err)
	}
	go func() {
		for {
			if _, _, err := tr.Sender().ReadRTCP(); err != nil {
				return
			}
		}
	}()
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		c.t.Fatal(err)
	}
	gathered := pion.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		c.t.Fatal(err)
	}
	<-gathered
	c.send(mwebrtc.Message{Type: mwebrtc.TypePublishOffer, SDP: pc.LocalDescription().SDP})
	select {
	case s := <-c.answers:
		if err := pc.SetRemoteDescription(pion.SessionDescription{Type: pion.SDPTypeAnswer, SDP: s}); err != nil {
			c.t.Fatal(err)
		}
	case e := <-c.errs:
		c.t.Fatalf("publish: %s", e)
	case <-time.After(5 * time.Second):
		c.t.Fatal("no publish answer")
	}
	var midID uint8
	for _, e := range tr.Sender().GetParameters().HeaderExtensions {
		if e.URI == sdp.SDESMidURI {
			midID = uint8(e.ID)
		}
	}
	go func() {
		tick := time.NewTicker(time.Second / delayFPS)
		defer tick.Stop()
		var seq uint16
		for i := 0; ; i++ {
			select {
			case <-done:
				return
			case <-tick.C:
			}
			data := delayFrame(i)
			sent.set(i, time.Now())
			for off := 0; off < len(data); off += delayRTPChunk {
				end := min(off+delayRTPChunk, len(data))
				desc := byte(0)
				if off == 0 {
					desc = 0x10
				}
				pkt := &rtp.Packet{
					Header:  rtp.Header{Version: 2, Marker: end == len(data), SequenceNumber: seq, Timestamp: uint32(i * 90000 / delayFPS)},
					Payload: append([]byte{desc}, data[off:end]...),
				}
				if midID != 0 {
					_ = pkt.SetExtension(midID, []byte(tr.Mid()))
				}
				seq++
				if err := track.WriteRTP(pkt); err != nil && !errors.Is(err, io.ErrClosedPipe) {
					return
				}
			}
		}
	}()
}

// readFrames records the arrival of the marker packet of each frame.
func readFrames(tr *pion.TrackRemote, got *stamps) {
	for {
		pkt, _, err := tr.ReadRTP()
		if err != nil {
			return
		}
		if pkt.Marker {
			got.set(int(math.Round(float64(pkt.Timestamp)*delayFPS/90000)), time.Now())
		}
	}
}

// subscribeTimed reads the frames of a MoQ track into got.
func subscribeTimed(t *testing.T, sub *moq.Subscriber, ns []string, name string, got *stamps) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var src *moq.TrackSource
	for src == nil {
		var err error
		if src, err = sub.Subscribe(ctx, ns, name); err != nil {
			if ctx.Err() != nil {
				t.Fatalf("subscribe %v: %v", ns, err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	t.Cleanup(func() { _ = src.Close() })
	if _, err := src.WaitFormat(ctx); err != nil {
		t.Fatal(err)
	}
	step := time.Second / delayFPS
	src.OnFrame = func(f moq.FrameInfo) {
		if !f.Dropped {
			got.set(int((f.PTS+step/2)/step), f.Received)
		}
	}
	if err := src.Connect(&frameLog{}); err != nil {
		t.Fatal(err)
	}
	go func() { _ = src.Run(t.Context()) }()
}

// delayPath is one measured path from a publisher to a subscriber.
type delayPath struct {
	name      string
	sent, got *stamps
	// lat are the latencies of the frames sent in the measured window.
	lat    []time.Duration
	nsent  int
	nrecv  int
	offset []time.Duration
}

func (p *delayPath) evaluate(from, to time.Time) {
	for i := 0; ; i++ {
		s, ok := p.sent.get(i)
		if !ok {
			break
		}
		if s.Before(from) || !s.Before(to) {
			continue
		}
		p.nsent++
		if r, ok := p.got.get(i); ok {
			p.nrecv++
			p.lat = append(p.lat, r.Sub(s))
			p.offset = append(p.offset, s.Sub(from))
		}
	}
}

func (p *delayPath) pct(q float64) time.Duration {
	if len(p.lat) == 0 {
		return 0
	}
	s := slices.Clone(p.lat)
	slices.Sort(s)
	return s[min(len(s)-1, int(math.Ceil(q*float64(len(s))))-1)]
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func (p *delayPath) row() string {
	mx := time.Duration(0)
	if len(p.lat) > 0 {
		mx = slices.Max(p.lat)
	}
	return fmt.Sprintf("%-26s %4d/%-4d %8.2f %8.2f %8.2f %8.2f", p.name, p.nrecv, p.nsent, ms(p.pct(0.5)), ms(p.pct(0.9)), ms(p.pct(0.99)), ms(mx))
}

// TestBridgeDelay measures the frame latency of the native and bridged paths
// of one relay on loopback. It is a measurement, so it runs only with
// MRTP_MEASURE=1. MRTP_MEASURE_OUT=<dir> writes the per-frame latencies as CSV.
func TestBridgeDelay(t *testing.T) {
	if os.Getenv("MRTP_MEASURE") == "" {
		t.Skip("set MRTP_MEASURE=1 to run the measurement")
	}
	r := newM2WRelay(t)
	carol := newTestClient(t, r.testRelay, "room", "carol")
	moqTLS := &tls.Config{InsecureSkipVerify: true, NextProtos: []string{moq.ALPN}}
	done := make(chan struct{})

	// WebRTC publisher alice.
	alice := newTestClient(t, r.testRelay, "room", "alice")
	wSent := newStamps()
	alice.publishTimedVP8("cam", wSent, done)

	// MoQ publisher bob.
	qc, err := quic.DialAddr(t.Context(), r.addr, moqTLS, &quic.Config{})
	if err != nil {
		t.Fatal(err)
	}
	pub, err := moq.NewPublisher(t.Context(), qc, []string{"room", "bob"}, moq.PublisherConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pub.Close() })
	sink, err := pub.Track("video")
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.Negotiate(mrtp.EncodedVideo{Codec: mrtp.VP8}); err != nil {
		t.Fatal(err)
	}
	if err := pub.Announce(t.Context()); err != nil {
		t.Fatal(err)
	}
	mSent := newStamps()
	pool := pipeline.NewPool(func() *mrtp.EncodedFrame { return &mrtp.EncodedFrame{} }, func(*mrtp.EncodedFrame) {})
	go func() {
		tick := time.NewTicker(time.Second / delayFPS)
		defer tick.Stop()
		for i := 0; ; i++ {
			select {
			case <-done:
				return
			case <-tick.C:
			}
			p := pool.Get()
			pts := time.Duration(i) * (time.Second / delayFPS)
			*p.Value() = mrtp.EncodedFrame{Data: delayFrame(i), PTS: pts, Keyframe: i%delayKeyEvery == 0}
			mSent.set(i, time.Now())
			if err := sink.Write(p); err != nil {
				return
			}
		}
	}()

	// Receivers.
	w2w, w2m, m2m, m2w := newStamps(), newStamps(), newStamps(), newStamps()
	for range 2 {
		tr := awaitTrack(t, carol)
		switch tr.StreamID() {
		case "alice":
			go readFrames(tr, w2w)
		case "bob":
			go readFrames(tr, m2w)
		default:
			t.Fatalf("unexpected stream %s", tr.StreamID())
		}
	}
	viewer := dialMoQ(t, moqTLS, r.addr)
	subscribeTimed(t, viewer, []string{"room", "alice"}, "cam", w2m)
	subscribeTimed(t, viewer, []string{"room", "bob"}, "video", m2m)

	from := time.Now().Add(delayWarmup)
	to := from.Add(delayDuration)
	time.Sleep(time.Until(to) + time.Second)
	close(done)

	paths := []*delayPath{
		{name: "WebRTC -> WebRTC (native)", sent: wSent, got: w2w},
		{name: "WebRTC -> MoQ (bridged)", sent: wSent, got: w2m},
		{name: "MoQ -> MoQ (native)", sent: mSent, got: m2m},
		{name: "MoQ -> WebRTC (bridged)", sent: mSent, got: m2w},
	}
	for _, p := range paths {
		p.evaluate(from, to)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n%-26s %9s %8s %8s %8s %8s\n", "path", "recv/sent", "p50 ms", "p90 ms", "p99 ms", "max ms")
	for _, p := range paths {
		b.WriteString(p.row() + "\n")
	}
	fmt.Fprintf(&b, "added by bridge, WebRTC publisher: p50 %+.2f ms, p99 %+.2f ms\n", ms(paths[1].pct(0.5)-paths[0].pct(0.5)), ms(paths[1].pct(0.99)-paths[0].pct(0.99)))
	fmt.Fprintf(&b, "added by bridge, MoQ publisher:    p50 %+.2f ms, p99 %+.2f ms", ms(paths[3].pct(0.5)-paths[2].pct(0.5)), ms(paths[3].pct(0.99)-paths[2].pct(0.99)))
	t.Log(b.String())

	if dir := os.Getenv("MRTP_MEASURE_OUT"); dir != "" {
		for _, p := range paths {
			var csv strings.Builder
			csv.WriteString("sent_s,latency_ms\n")
			for i, l := range p.lat {
				fmt.Fprintf(&csv, "%.3f,%.3f\n", p.offset[i].Seconds(), ms(l))
			}
			name := strings.NewReplacer(" ", "_", "(", "", ")", "", ">", "", "-", "").Replace(p.name) + ".csv"
			if err := os.WriteFile(filepath.Join(dir, name), []byte(csv.String()), 0o644); err != nil {
				t.Error(err)
			}
		}
	}
}
