package pioncheck_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"math/big"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/mrtp/v2/moq"
	"github.com/mengelbart/mrtp/v2/pipeline"
	"github.com/mengelbart/mrtp/v2/relay"
	mwebrtc "github.com/mengelbart/mrtp/v2/webrtc"
	"github.com/mengelbart/webrtc-go/transport"
	"github.com/quic-go/quic-go"
)

// m2wRelay is a relay with a MoQ server and a WebRTC server, as cmd relay
// wires them.
type m2wRelay struct {
	*testRelay
	moq  *moq.Server
	addr string
}

func newM2WRelay(t *testing.T) *m2wRelay {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		log = slog.Default()
	}
	r := relay.New(relay.Config{})
	t.Cleanup(func() { _ = r.Close() })
	cache := pipeline.CacheConfig{MaxGroups: 2}
	ms, err := moq.NewServer(moq.ServerConfig{Relay: r, Cache: cache, AutoSubscribe: []string{"video"}})
	if err != nil {
		t.Fatal(err)
	}
	mux, err := transport.ListenMux("127.0.0.1:0", transport.MuxConfig{Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mux.Close() })
	ws, err := mwebrtc.NewServer(mwebrtc.Config{
		Relay:       r,
		Transport:   transport.Config{Mux: mux, IncludeLoopback: true},
		Cache:       cache,
		FrameFormat: ms.WaitFormat,
		Logger:      log,
	})
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(ws)
	t.Cleanup(hs.Close)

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
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	l, err := quic.ListenAddr("127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{moq.ALPN}}, &quic.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() { _ = ms.Serve(t.Context(), l) }()
	return &m2wRelay{
		testRelay: &testRelay{relay: r, url: "ws" + strings.TrimPrefix(hs.URL, "http"), origin: hs.URL},
		moq:       ms,
		addr:      l.Addr().String(),
	}
}

// m2wFrames writes a VP8 frame every 33ms into sink, a keyframe every 30
// frames, until done is closed.
func m2wFrames(t *testing.T, sink mrtp.Sink[mrtp.EncodedFrame], done <-chan struct{}) {
	t.Helper()
	pool := pipeline.NewPool(func() *mrtp.EncodedFrame { return &mrtp.EncodedFrame{} }, func(*mrtp.EncodedFrame) {})
	go func() {
		tick := time.NewTicker(33 * time.Millisecond)
		defer tick.Stop()
		for i := 0; ; i++ {
			select {
			case <-done:
				return
			case <-tick.C:
			}
			data := make([]byte, 2500)
			if i%30 != 0 {
				data[0] = 0x01 // VP8 interframe
			}
			p := pool.Get()
			*p.Value() = mrtp.EncodedFrame{Data: data, PTS: time.Duration(i) * 33 * time.Millisecond, Keyframe: i%30 == 0}
			if err := sink.Write(p); err != nil {
				return
			}
		}
	}()
}

func checkBridged(t *testing.T, c *testClient, what string) {
	t.Helper()
	tr := awaitTrack(t, c)
	if tr.Codec().MimeType != "video/VP8" {
		t.Errorf("%s: codec %s", what, tr.Codec().MimeType)
	}
	if tr.StreamID() != "alice" || tr.ID() != "video" {
		t.Errorf("%s: msid %s %s", what, tr.StreamID(), tr.ID())
	}
	var rcv received
	go rcv.read(tr)
	waitFor(t, what+" media", 10*time.Second, func() bool { return rcv.count.Load() >= 60 })
	if !rcv.firstKey.Load() {
		t.Errorf("%s: first forwarded packet is no keyframe start", what)
	}
}

// TestFramesToWebRTC forwards frames a pipeline publishes in the relay to a
// room, to clients present at the publication and to a late one, and ends the
// track at its unpublication.
func TestFramesToWebRTC(t *testing.T) {
	r := newTestRelay(t, false)
	early := newTestClient(t, r, "room", "bob")
	other := newTestClient(t, r, "other", "carol")

	rs, err := r.relay.NewSession("pipeline")
	if err != nil {
		t.Fatal(err)
	}
	track, caches, err := relay.PublishFrames(rs, relay.TrackInfo{
		Name:   relay.TrackName{Namespace: "room/alice", Name: "video"},
		Format: mrtp.EncodedVideo{Codec: mrtp.VP8},
	}, pipeline.CacheConfig{MaxGroups: 2})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	defer close(done)
	m2wFrames(t, caches[0], done)

	checkBridged(t, early, "early client")
	late := newTestClient(t, r, "room", "dave")
	checkBridged(t, late, "late client")
	select {
	case tr := <-other.tracks:
		t.Errorf("client of another room got track %s", tr.ID())
	default:
	}

	before := early.offers.Load()
	track.Unpublish()
	waitFor(t, "renegotiation", 5*time.Second, func() bool { return early.offers.Load() > before })
	select {
	case e := <-early.errs:
		t.Fatalf("bob: %s", e)
	default:
	}
}

// TestMoQToWebRTC forwards a track a MoQ client publishes in a namespace
// [room, participant], read from the object cache of the relay.
func TestMoQToWebRTC(t *testing.T) {
	r := newM2WRelay(t)
	bob := newTestClient(t, r.testRelay, "room", "bob")

	qc, err := quic.DialAddr(t.Context(), r.addr, &tls.Config{InsecureSkipVerify: true, NextProtos: []string{moq.ALPN}}, &quic.Config{})
	if err != nil {
		t.Fatal(err)
	}
	pub, err := moq.NewPublisher(t.Context(), qc, []string{"room", "alice"}, moq.PublisherConfig{})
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
	done := make(chan struct{})
	defer close(done)
	m2wFrames(t, sink, done)

	checkBridged(t, bob, "early client")
	late := newTestClient(t, r.testRelay, "room", "dave")
	checkBridged(t, late, "late client")

	before := bob.offers.Load()
	_ = pub.Close()
	waitFor(t, "renegotiation", 10*time.Second, func() bool { return bob.offers.Load() > before })
}
