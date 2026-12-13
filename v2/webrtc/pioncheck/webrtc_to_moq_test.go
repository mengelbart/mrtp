package pioncheck_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/mrtp/v2/moq"
	"github.com/mengelbart/mrtp/v2/relay"
	"github.com/quic-go/quic-go"
)

// startMoQ serves MoQ on a loopback UDP port over the relay of r and returns
// the TLS config and address a client dials.
func startMoQ(t *testing.T, r *testRelay) (*tls.Config, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"relay"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	serverTLS := &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		NextProtos:   []string{moq.ALPN},
	}
	srv, err := moq.NewServer(moq.ServerConfig{Relay: r.relay})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := quic.ListenAddr("127.0.0.1:0", serverTLS, &quic.Config{MaxIdleTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() { _ = srv.Serve(ctx, ln) })
	t.Cleanup(func() { cancel(); _ = ln.Close(); wg.Wait() })
	return &tls.Config{InsecureSkipVerify: true, NextProtos: []string{moq.ALPN}}, ln.Addr().String()
}

func dialMoQ(t *testing.T, clientTLS *tls.Config, addr string) *moq.Subscriber {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	qc, err := quic.DialAddr(ctx, addr, clientTLS, &quic.Config{MaxIdleTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = qc.CloseWithError(0, "") })
	sub, err := moq.NewSubscriber(qc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Close() })
	return sub
}

// frameLog is a sink that records the frames of a MoQ track.
type frameLog struct {
	mu     sync.Mutex
	frames []moq.FrameInfo
}

func (l *frameLog) onFrame(f moq.FrameInfo) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.frames = append(l.frames, f)
}

func (l *frameLog) snapshot() []moq.FrameInfo {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]moq.FrameInfo(nil), l.frames...)
}

func (l *frameLog) Negotiate(mrtp.Format) error { return nil }
func (l *frameLog) Close() error                { return nil }
func (l *frameLog) EndOfStream() error          { return nil }
func (l *frameLog) Write(p mrtp.Packet[mrtp.EncodedFrame]) error {
	p.Release()
	return nil
}

// TestWebRTCToMoQ publishes VP8 over WebRTC and reads it with a MoQ client.
// The namespace of the participant is announced to the client's announcement
// subscription, the frames arrive with the codec and keyframes of the
// publisher, and a keyframe request on the MoQ side reaches the publisher as
// a PLI.
func TestWebRTCToMoQ(t *testing.T) {
	r := newTestRelay(t, false)
	clientTLS, addr := startMoQ(t, r)
	watcher := dialMoQ(t, clientTLS, addr)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if err := watcher.SubscribeAnnouncements(ctx, []string{"room"}); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	defer close(done)
	alice := newTestClient(t, r, "room", "alice")
	alice.publishVP8("cam", nil, done)

	ns := []string{"room", "alice"}
	if err := watcher.WaitAnnounced(ctx, ns); err != nil {
		t.Fatalf("namespace not announced: %v", err)
	}

	// The publisher's stream is known to the relay once packets are cached.
	name := relay.TrackName{Namespace: "room/alice", Name: "cam"}
	waitFor(t, "RTP at the relay", 10*time.Second, func() bool {
		tr := r.relay.Track(name)
		if tr == nil {
			return false
		}
		c := relay.CacheOf[mrtp.RTPPacket](tr, 0)
		_, ok := c.Latest()
		return c != nil && ok
	})

	viewer := dialMoQ(t, clientTLS, addr)
	var src *moq.TrackSource
	for src == nil {
		var err error
		if src, err = viewer.Subscribe(ctx, ns, "cam"); err != nil {
			if ctx.Err() != nil {
				t.Fatalf("subscribe: %v", err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	t.Cleanup(func() { _ = src.Close() })
	format, err := src.WaitFormat(ctx)
	if err != nil || format.Codec != mrtp.VP8 {
		t.Fatalf("WaitFormat = %v, %v, want VP8", format, err)
	}
	log := &frameLog{}
	src.OnFrame = log.onFrame
	if err := src.Connect(log); err != nil {
		t.Fatal(err)
	}
	go func() { _ = src.Run(t.Context()) }()
	waitFor(t, "frames over MoQ", 10*time.Second, func() bool { return len(log.snapshot()) >= 10 })

	frames := log.snapshot()
	if !frames[0].Keyframe {
		t.Errorf("first frame is not a keyframe: %+v", frames[0])
	}
	for i := 1; i < len(frames); i++ {
		if frames[i].PTS < frames[i-1].PTS {
			t.Fatalf("PTS decreases: %v after %v", frames[i].PTS, frames[i-1].PTS)
		}
	}
	if last := frames[len(frames)-1]; last.PTS <= frames[0].PTS {
		t.Errorf("PTS does not advance: %v to %v", frames[0].PTS, last.PTS)
	}
	for _, f := range frames[1:] {
		if f.Keyframe && f.Object != 0 {
			t.Errorf("keyframe %+v is not the start of its group", f)
		}
	}

	// A keyframe request on the object cache the MoQ subscriber reads crosses
	// the converters to the publisher.
	track := r.relay.Track(name)
	if track == nil {
		t.Fatal("track not in the relay")
	}
	cache := relay.CacheOf[moq.Object](track, 0)
	if cache == nil {
		t.Fatal("no object cache while a MoQ subscriber reads")
	}
	// The relay coalesces requests for its keyframe interval.
	time.Sleep(600 * time.Millisecond)
	before, n := alice.plis.Load(), len(log.snapshot())
	if err := cache.Cursor().Control(mrtp.KeyFrameRequest{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "PLI at the publisher", 5*time.Second, func() bool { return alice.plis.Load() > before })
	waitFor(t, "keyframe after the PLI", 5*time.Second, func() bool {
		fs := log.snapshot()
		for _, f := range fs[n:] {
			if f.Keyframe {
				return true
			}
		}
		return false
	})
}
