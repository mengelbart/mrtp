package pioncheck_test

import (
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mengelbart/cca"
	"github.com/mengelbart/cca/registry"
	"github.com/mengelbart/mrtp/relay"
	mwebrtc "github.com/mengelbart/mrtp/webrtc"
	"github.com/mengelbart/rtc/transport"
	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	pion "github.com/pion/webrtc/v4"
	"golang.org/x/net/websocket"
)

// testRelay is a relay with a WebRTC server.
type testRelay struct {
	relay *relay.Relay
	// url is the signaling WebSocket, origin the server's own web origin.
	url, origin string
}

// newTestRelay starts a relay whose subscribers are paced by GCC, or unpaced
// if gcc is false.
func newTestRelay(t *testing.T, gcc bool) *testRelay {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return newTestRelayOn(t, conn, gcc)
}

// newTestRelayOn is newTestRelay with the media transport on conn. mods change
// the server's configuration.
func newTestRelayOn(t *testing.T, conn net.PacketConn, gcc bool, mods ...func(*mwebrtc.Config)) *testRelay {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		log = slog.Default()
	}
	mux, err := transport.NewMux(conn, transport.MuxConfig{Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mux.Close() })
	r := relay.New(relay.Config{})
	t.Cleanup(func() { _ = r.Close() })
	cfg := mwebrtc.Config{
		Relay:     r,
		Transport: transport.Config{Mux: mux, IncludeLoopback: true},
		Logger:    log,
	}
	if gcc {
		cfg.Controller = func(cfg cca.Config) cca.Controller {
			c, _ := registry.New("gcc", cfg)
			return c
		}
	}
	for _, mod := range mods {
		mod(&cfg)
	}
	srv, err := mwebrtc.NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)
	return &testRelay{relay: r, url: "ws" + strings.TrimPrefix(hs.URL, "http"), origin: hs.URL}
}

// testClient is a pion/webrtc client of the signaling protocol.
type testClient struct {
	t    *testing.T
	ws   *websocket.Conn
	api  *pion.API
	name string

	answers chan string
	errs    chan string
	tracks  chan *pion.TrackRemote
	offers  atomic.Int64
	plis    atomic.Int64
	// ccfbs counts the received packets the relay reported to the publisher
	// with CCFB, ects those of them that arrived with ECT(0).
	ccfbs, ects atomic.Int64
	// badAnswer is the number of the subscribe offer to answer with invalid
	// SDP, 0 for none.
	badAnswer atomic.Int64
	// answered counts the subscribe answers sent.
	answered atomic.Int64
	// vp8Fmtp are the format parameters publishVP8 offers, empty for none.
	vp8Fmtp string

	mu  sync.Mutex
	pub *pion.PeerConnection
	sub *pion.PeerConnection
}

// pionConfig changes the media configuration of a client.
type pionConfig func(*pion.MediaEngine, *interceptor.Registry) error

func newTestClient(t *testing.T, r *testRelay, room, name string, cfgs ...pionConfig) *testClient {
	t.Helper()
	var se pion.SettingEngine
	se.SetIncludeLoopbackCandidate(true)
	se.SetInterfaceFilter(func(name string) bool {
		ifc, err := net.InterfaceByName(name)
		return err == nil && ifc.Flags&net.FlagLoopback != 0
	})
	return newTestClientWith(t, r, room, name, se, cfgs...)
}

// newTestClientWith is newTestClient with the network settings of se.
func newTestClientWith(t *testing.T, r *testRelay, room, name string, se pion.SettingEngine, cfgs ...pionConfig) *testClient {
	t.Helper()
	ws, err := websocket.Dial(r.url, "", r.origin)
	if err != nil {
		t.Fatal(err)
	}
	se.SetNetworkTypes([]pion.NetworkType{pion.NetworkTypeUDP4})
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	m := &pion.MediaEngine{}
	if err := m.RegisterDefaultCodecs(); err != nil {
		t.Fatal(err)
	}
	ir := &interceptor.Registry{}
	for _, cfg := range cfgs {
		if err := cfg(m, ir); err != nil {
			t.Fatal(err)
		}
	}
	if err := pion.RegisterDefaultInterceptors(m, ir); err != nil {
		t.Fatal(err)
	}
	c := &testClient{
		t:       t,
		ws:      ws,
		api:     pion.NewAPI(pion.WithSettingEngine(se), pion.WithMediaEngine(m), pion.WithInterceptorRegistry(ir)),
		name:    name,
		answers: make(chan string, 1),
		errs:    make(chan string, 16),
		tracks:  make(chan *pion.TrackRemote, 16),
	}
	t.Cleanup(c.close)
	c.send(mwebrtc.Message{Type: mwebrtc.TypeJoin, Room: room, Participant: name})
	var joined mwebrtc.Message
	if err := websocket.JSON.Receive(ws, &joined); err != nil {
		t.Fatal(err)
	}
	if joined.Type != mwebrtc.TypeJoined || joined.Participant != name {
		t.Fatalf("join answered with %+v", joined)
	}
	go c.read()
	return c
}

func (c *testClient) send(m mwebrtc.Message) {
	if err := websocket.JSON.Send(c.ws, m); err != nil {
		c.t.Logf("%s: send %s: %v", c.name, m.Type, err)
	}
}

func (c *testClient) close() {
	_ = c.ws.Close()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pub != nil {
		_ = c.pub.Close()
	}
	if c.sub != nil {
		_ = c.sub.Close()
	}
}

func (c *testClient) read() {
	for {
		var m mwebrtc.Message
		if err := websocket.JSON.Receive(c.ws, &m); err != nil {
			return
		}
		switch m.Type {
		case mwebrtc.TypePublishAnswer:
			c.answers <- m.SDP
		case mwebrtc.TypeSubscribeOffer:
			c.offers.Add(1)
			if err := c.answerSubscribe(m.SDP); err != nil {
				c.errs <- err.Error()
			}
		case mwebrtc.TypeError:
			c.errs <- m.Error
		}
	}
}

func (c *testClient) answerSubscribe(sdp string) error {
	c.mu.Lock()
	pc := c.sub
	c.mu.Unlock()
	if pc == nil {
		var err error
		if pc, err = c.api.NewPeerConnection(pion.Configuration{}); err != nil {
			return err
		}
		pc.OnTrack(func(tr *pion.TrackRemote, _ *pion.RTPReceiver) { c.tracks <- tr })
		c.mu.Lock()
		c.sub = pc
		c.mu.Unlock()
	}
	if err := pc.SetRemoteDescription(pion.SessionDescription{Type: pion.SDPTypeOffer, SDP: sdp}); err != nil {
		return err
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return err
	}
	gathered := pion.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		return err
	}
	<-gathered
	answerSDP := pc.LocalDescription().SDP
	if c.offers.Load() == c.badAnswer.Load() {
		answerSDP = "invalid"
	}
	c.send(mwebrtc.Message{Type: mwebrtc.TypeSubscribeAnswer, SDP: answerSDP})
	c.answered.Add(1)
	return nil
}

func (c *testClient) countCCFB(p *rtcp.CCFeedbackReport) {
	for _, b := range p.ReportBlocks {
		for _, m := range b.MetricBlocks {
			if m.Received {
				c.ccfbs.Add(1)
				if m.ECN == rtcp.ECNECT0 {
					c.ects.Add(1)
				}
			}
		}
	}
}

// layerPackets is the number of 1000 byte packets per frame of each
// simulcast layer, about 240 kbit/s, 720 kbit/s and 1.9 Mbit/s at 30 fps.
var layerPackets = []int{1, 3, 8}

// publishVP8 publishes one VP8 track with id trackID, with a layer per rid or
// a single stream without rids. Each frame's packets end with the layer
// index. It sends keyframes first and then only on PLI.
func (c *testClient) publishVP8(trackID string, rids []string, done <-chan struct{}) {
	c.t.Helper()
	pc, err := c.api.NewPeerConnection(pion.Configuration{})
	if err != nil {
		c.t.Fatal(err)
	}
	c.mu.Lock()
	c.pub = pc
	c.mu.Unlock()
	codec := pion.RTPCodecCapability{MimeType: pion.MimeTypeVP8, ClockRate: 90000}
	var tracks []*pion.TrackLocalStaticRTP
	var tr *pion.RTPTransceiver
	for i, rid := range append([]string{}, rids...) {
		track, err := pion.NewTrackLocalStaticRTP(codec, trackID, c.name, pion.WithRTPStreamID(rid))
		if err != nil {
			c.t.Fatal(err)
		}
		tracks = append(tracks, track)
		if i == 0 {
			tr, err = pc.AddTransceiverFromTrack(track, pion.RTPTransceiverInit{Direction: pion.RTPTransceiverDirectionSendonly})
		} else {
			err = tr.Sender().AddEncoding(track)
		}
		if err != nil {
			c.t.Fatal(err)
		}
	}
	if len(rids) == 0 {
		track, err := pion.NewTrackLocalStaticRTP(codec, trackID, c.name)
		if err != nil {
			c.t.Fatal(err)
		}
		tracks = append(tracks, track)
		if tr, err = pc.AddTransceiverFromTrack(track, pion.RTPTransceiverInit{Direction: pion.RTPTransceiverDirectionSendonly}); err != nil {
			c.t.Fatal(err)
		}
	}
	keyframe := make([]atomic.Bool, len(tracks))
	for i := range keyframe {
		keyframe[i].Store(true)
	}
	read := func(i int, f func() ([]rtcp.Packet, error)) {
		for {
			pkts, err := f()
			if err != nil {
				return
			}
			for _, p := range pkts {
				switch p := p.(type) {
				case *rtcp.PictureLossIndication:
					c.plis.Add(1)
					keyframe[i].Store(true)
				case *rtcp.CCFeedbackReport:
					c.countCCFB(p)
				}
			}
		}
	}
	if len(rids) == 0 {
		go read(0, func() ([]rtcp.Packet, error) { p, _, err := tr.Sender().ReadRTCP(); return p, err })
	}
	for i, rid := range rids {
		go read(i, func() ([]rtcp.Packet, error) { p, _, err := tr.Sender().ReadSimulcastRTCP(rid); return p, err })
	}

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		c.t.Fatal(err)
	}
	gathered := pion.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		c.t.Fatal(err)
	}
	<-gathered
	offerSDP := pc.LocalDescription().SDP
	if c.vp8Fmtp != "" {
		const rtpmap = "a=rtpmap:96 VP8/90000\r\n"
		if !strings.Contains(offerSDP, rtpmap) {
			c.t.Fatalf("no VP8 with payload type 96 in offer:\n%s", offerSDP)
		}
		offerSDP = strings.ReplaceAll(offerSDP, rtpmap, rtpmap+"a=fmtp:96 "+c.vp8Fmtp+"\r\n")
	}
	c.send(mwebrtc.Message{Type: mwebrtc.TypePublishOffer, SDP: offerSDP})
	select {
	case sdp := <-c.answers:
		if err := pc.SetRemoteDescription(pion.SessionDescription{Type: pion.SDPTypeAnswer, SDP: sdp}); err != nil {
			c.t.Fatal(err)
		}
	case e := <-c.errs:
		c.t.Fatalf("publish: %s", e)
	case <-time.After(5 * time.Second):
		c.t.Fatal("no publish answer")
	}

	// pion leaves the mid and rid header extensions to the application.
	var midID, ridID uint8
	for _, e := range tr.Sender().GetParameters().HeaderExtensions {
		switch e.URI {
		case sdp.SDESMidURI:
			midID = uint8(e.ID)
		case sdp.SDESRTPStreamIDURI:
			ridID = uint8(e.ID)
		}
	}
	for layer, track := range tracks {
		n := layerPackets[layer]
		if len(rids) == 0 {
			n = 3
		}
		go func() {
			tick := time.NewTicker(33 * time.Millisecond)
			defer tick.Stop()
			var seq uint16
			var ts uint32
			for {
				select {
				case <-done:
					return
				case <-tick.C:
				}
				key := keyframe[layer].Swap(false)
				for i := range n {
					payload := make([]byte, 1000)
					payload[0] = 0x01 // VP8 descriptor without start bit
					if i == 0 {
						payload[0] = 0x10
						payload[1] = 0x01 // interframe
						if key {
							payload[1] = 0x00
						}
					}
					payload[len(payload)-1] = byte(layer)
					pkt := &rtp.Packet{
						Header:  rtp.Header{Version: 2, Marker: i == n-1, SequenceNumber: seq, Timestamp: ts},
						Payload: payload,
					}
					if midID != 0 {
						_ = pkt.SetExtension(midID, []byte(tr.Mid()))
					}
					if ridID != 0 && track.RID() != "" {
						_ = pkt.SetExtension(ridID, []byte(track.RID()))
					}
					seq++
					if err := track.WriteRTP(pkt); err != nil && !errors.Is(err, io.ErrClosedPipe) {
						return
					}
				}
				ts += 3000
			}
		}()
	}
}

// received counts the packets of a remote track.
type received struct {
	count atomic.Int64
	// firstKey is set if the first packet starts a VP8 keyframe.
	firstKey atomic.Bool
	// layer is the layer of the latest packet.
	layer atomic.Int64
}

func (r *received) read(tr *pion.TrackRemote) {
	for i := 0; ; i++ {
		pkt, _, err := tr.ReadRTP()
		if err != nil {
			return
		}
		if i == 0 {
			r.firstKey.Store(len(pkt.Payload) > 1 && pkt.Payload[0]&0x10 != 0 && pkt.Payload[1]&0x01 == 0)
		}
		if len(pkt.Payload) > 0 {
			r.layer.Store(int64(pkt.Payload[len(pkt.Payload)-1]))
		}
		r.count.Add(1)
	}
}

// awaitTrack returns the next remote track of c.
func awaitTrack(t *testing.T, c *testClient) *pion.TrackRemote {
	t.Helper()
	select {
	case tr := <-c.tracks:
		return tr
	case e := <-c.errs:
		t.Fatalf("%s: %s", c.name, e)
	case <-time.After(10 * time.Second):
		t.Fatalf("%s got no track", c.name)
	}
	return nil
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestForwardVideo(t *testing.T) {
	r := newTestRelay(t, true)
	alice := newTestClient(t, r, "room", "alice")
	done := make(chan struct{})
	defer close(done)
	alice.publishVP8("cam", nil, done)

	name := relay.TrackName{Namespace: "room/alice", Name: "cam"}
	waitFor(t, "relay track", 5*time.Second, func() bool { return r.relay.Track(name) != nil })

	// bob joins after alice publishes, so the relay asks alice for a keyframe.
	time.Sleep(500 * time.Millisecond)
	bob := newTestClient(t, r, "room", "bob")
	tr := awaitTrack(t, bob)
	if tr.Codec().MimeType != pion.MimeTypeVP8 {
		t.Errorf("codec %s", tr.Codec().MimeType)
	}
	if tr.StreamID() != "alice" || tr.ID() != "cam" {
		t.Errorf("msid %s %s", tr.StreamID(), tr.ID())
	}
	var rcv received
	go rcv.read(tr)
	waitFor(t, "media at bob", 10*time.Second, func() bool { return rcv.count.Load() >= 60 })
	if !rcv.firstKey.Load() {
		t.Error("first forwarded packet is no keyframe start")
	}
	if alice.plis.Load() == 0 {
		t.Error("no PLI reached alice")
	}
	if alice.offers.Load() != 0 {
		t.Error("alice got a subscribe offer with no other publisher")
	}

	// alice leaves: her track is unpublished and bob's section goes inactive.
	before := bob.offers.Load()
	alice.close()
	waitFor(t, "unpublish", 5*time.Second, func() bool { return r.relay.Track(name) == nil })
	waitFor(t, "renegotiation", 5*time.Second, func() bool { return bob.offers.Load() > before })
	select {
	case e := <-bob.errs:
		t.Fatalf("bob: %s", e)
	default:
	}
}

func TestUnpublish(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(c *testClient)
	}{
		{"message", func(c *testClient) { c.send(mwebrtc.Message{Type: mwebrtc.TypeUnpublish}) }},
		{"transport", func(c *testClient) {
			c.mu.Lock()
			defer c.mu.Unlock()
			_ = c.pub.Close()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newTestRelay(t, false)
			alice := newTestClient(t, r, "room", "alice")
			bob := newTestClient(t, r, "room", "bob")
			done := make(chan struct{})
			defer close(done)
			alice.publishVP8("cam", nil, done)
			awaitTrack(t, bob)

			// alice stops publishing but stays in the room.
			name := relay.TrackName{Namespace: "room/alice", Name: "cam"}
			before := bob.offers.Load()
			tc.stop(alice)
			waitFor(t, "unpublish", 5*time.Second, func() bool { return r.relay.Track(name) == nil })
			waitFor(t, "renegotiation", 5*time.Second, func() bool { return bob.offers.Load() > before })

			// alice publishes again in the same session.
			alice.publishVP8("cam2", nil, done)
			tr := awaitTrack(t, bob)
			if tr.ID() != "cam2" {
				t.Errorf("bob got track %s", tr.ID())
			}
			select {
			case e := <-bob.errs:
				t.Fatalf("bob: %s", e)
			case e := <-alice.errs:
				t.Fatalf("alice: %s", e)
			default:
			}
		})
	}
}

func TestJoinErrors(t *testing.T) {
	r := newTestRelay(t, true)
	newTestClient(t, r, "room", "alice")

	ws, err := websocket.Dial(r.url, "", r.origin)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.Close() }()
	for _, tc := range []struct {
		m    mwebrtc.Message
		want string
	}{
		{mwebrtc.Message{Type: mwebrtc.TypePublishOffer}, "join first"},
		{mwebrtc.Message{Type: mwebrtc.TypeJoin}, "join without room"},
		{mwebrtc.Message{Type: mwebrtc.TypeJoin, Room: "room", Participant: "alice"}, "already in the room"},
		{mwebrtc.Message{Type: mwebrtc.TypeJoin, Room: "room", Participant: "a\r\na=x"}, "participant name"},
		{mwebrtc.Message{Type: mwebrtc.TypeJoin, Room: "room", Participant: "a/b"}, "participant name"},
	} {
		if err := websocket.JSON.Send(ws, tc.m); err != nil {
			t.Fatal(err)
		}
		var m mwebrtc.Message
		if err := websocket.JSON.Receive(ws, &m); err != nil {
			t.Fatal(err)
		}
		if m.Type != mwebrtc.TypeError || !strings.Contains(m.Error, tc.want) {
			t.Errorf("%+v: got %+v, want error %q", tc.m, m, tc.want)
		}
	}

	if ws, err := websocket.Dial(r.url, "", "http://example.com/"); err == nil {
		_ = ws.Close()
		t.Error("foreign origin accepted")
	}
}

func TestSimulcastSwitchUp(t *testing.T) {
	for _, tc := range []struct {
		name string
		gcc  bool
		cfgs []pionConfig
	}{
		{"unpaced", false, nil},
		{"gcc", true, nil},
		{"gcc-ccfb", true, []pionConfig{pion.ConfigureCongestionControlFeedback}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newTestRelay(t, tc.gcc)
			alice := newTestClient(t, r, "room", "alice", tc.cfgs...)
			rcv := startSimulcast(t, r, alice, newTestClient(t, r, "room", "bob", tc.cfgs...))
			waitFor(t, "switch to the highest layer", 20*time.Second, func() bool { return rcv.layer.Load() == 2 })
			if got, want := alice.ccfbs.Load() > 0, tc.cfgs != nil; got != want {
				t.Errorf("CCFB at the publisher: %v, want %v", got, want)
			}
		})
	}
}

// startSimulcast publishes three simulcast layers from alice until the test
// ends. It checks that bob starts on the lowest layer and returns what bob
// receives.
func startSimulcast(t *testing.T, r *testRelay, alice, bob *testClient) *received {
	t.Helper()
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	alice.publishVP8("cam", []string{"q", "h", "f"}, done)

	name := relay.TrackName{Namespace: "room/alice", Name: "cam"}
	waitFor(t, "relay track", 5*time.Second, func() bool { return r.relay.Track(name) != nil })
	if got := r.relay.Track(name).Layers(); !slices.Equal(got, []string{"q", "h", "f"}) {
		t.Errorf("layers %v", got)
	}
	rcv := &received{}
	go rcv.read(awaitTrack(t, bob))
	waitFor(t, "media at bob", 10*time.Second, func() bool { return rcv.count.Load() >= 30 })
	if !rcv.firstKey.Load() {
		t.Error("first forwarded packet is no keyframe start")
	}
	if l := rcv.layer.Load(); l != 0 {
		t.Errorf("started on layer %d, want 0", l)
	}
	return rcv
}
