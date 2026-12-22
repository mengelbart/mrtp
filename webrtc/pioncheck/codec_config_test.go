package pioncheck_test

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/mengelbart/mrtp"
	"github.com/mengelbart/mrtp/pipeline"
	"github.com/mengelbart/mrtp/relay"
	mwebrtc "github.com/mengelbart/mrtp/webrtc"
	pion "github.com/pion/webrtc/v4"
)

// firefoxVP8 are the format parameters of VP8 in Firefox offers.
const firefoxVP8 = "max-fs=12288;max-fr=60"

// offerCodec publishes a track of one codec with the given format parameters.
// It never connects.
func offerCodec(t *testing.T, r *testRelay, name, mime, fmtp string) {
	t.Helper()
	kind := pion.RTPCodecTypeVideo
	codec := pion.RTPCodecCapability{MimeType: mime, ClockRate: 90000}
	if strings.HasPrefix(mime, "audio/") {
		kind = pion.RTPCodecTypeAudio
		codec.ClockRate, codec.Channels = 48000, 2
	}
	m := &pion.MediaEngine{}
	if err := m.RegisterCodec(pion.RTPCodecParameters{RTPCodecCapability: codec, PayloadType: 120}, kind); err != nil {
		t.Fatal(err)
	}
	pc, err := pion.NewAPI(pion.WithMediaEngine(m)).NewPeerConnection(pion.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pc.Close() }()
	track, err := pion.NewTrackLocalStaticRTP(codec, "track", name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pc.AddTransceiverFromTrack(track, pion.RTPTransceiverInit{Direction: pion.RTPTransceiverDirectionSendonly}); err != nil {
		t.Fatal(err)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	sdp := offer.SDP
	if fmtp != "" {
		sdp = regexp.MustCompile(`a=rtpmap:120 [^\r]*\r\n`).ReplaceAllString(sdp, "${0}a=fmtp:120 "+fmtp+"\r\n")
	}
	c := newTestClient(t, r, "room", name)
	c.send(mwebrtc.Message{Type: mwebrtc.TypePublishOffer, SDP: sdp})
	select {
	case <-c.answers:
	case e := <-c.errs:
		t.Fatalf("publish: %s", e)
	case <-time.After(5 * time.Second):
		t.Fatal("no publish answer")
	}
}

// TestCodecConfigurations checks that a Pion subscriber gives a valid answer
// if two clients publish the same codec with different format parameters.
func TestCodecConfigurations(t *testing.T) {
	const h264 = "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id="
	for _, tc := range []struct {
		name, mime, a, b string
		// same is set if both tracks are offered with one payload type.
		same bool
	}{
		{"VP8 limits", "video/VP8", "", firefoxVP8, true},
		{"VP8 limits first", "video/VP8", firefoxVP8, "", true},
		{"VP9 limits", "video/VP9", "profile-id=0", firefoxVP8, true},
		{"VP9 profiles", "video/VP9", "profile-id=0", "profile-id=2", false},
		{"AV1 defaults", "video/AV1", "level-idx=5;profile=0;tier=0", "", true},
		{"H264 order", "video/H264", h264 + "42e01f", "profile-level-id=42e01f;level-asymmetry-allowed=1;packetization-mode=1", true},
		{"H264 levels", "video/H264", h264 + "42e01f", h264 + "42e034", true},
		{"H264 profiles", "video/H264", h264 + "42e01f", h264 + "640c1f", false},
		{"H264 packetization modes", "video/H264", h264 + "42e01f", "profile-level-id=42e01f;level-asymmetry-allowed=1", false},
		{"Opus preferences", "audio/opus", "minptime=10;useinbandfec=1", "maxplaybackrate=48000;stereo=1;useinbandfec=1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRelay(t, false)
			offerCodec(t, r, "alice", tc.mime, tc.a)
			offerCodec(t, r, "bob", tc.mime, tc.b)
			sub := newTestClient(t, r, "room", "sub")
			waitFor(t, "subscribe answer", 5*time.Second, func() bool { return sub.answered.Load() > 0 })

			// The error of a rejected answer would arrive first.
			sub.send(mwebrtc.Message{Type: "unknown"})
			select {
			case e := <-sub.errs:
				if !strings.Contains(e, "unexpected message type") {
					t.Fatal(e)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no response")
			}

			sub.mu.Lock()
			offer := sub.sub.RemoteDescription().SDP
			sub.mu.Unlock()
			pts := regexp.MustCompile(`m=\w+ \d+ \S+ (\d+)`).FindAllStringSubmatch(offer, -1)
			if len(pts) != 2 || (pts[0][1] == pts[1][1]) != tc.same {
				t.Errorf("m-sections %q, want one payload type: %t", pts, tc.same)
			}
		})
	}
}

// TestFirefoxAndFramesToWebRTC checks that a Pion subscriber receives a VP8
// track offered like Firefox does and a track bridged from frames.
func TestFirefoxAndFramesToWebRTC(t *testing.T) {
	r := newTestRelay(t, false)
	done := make(chan struct{})
	defer close(done)
	rs, err := r.relay.NewSession("pipeline")
	if err != nil {
		t.Fatal(err)
	}
	_, caches, err := relay.PublishFrames(rs, relay.TrackInfo{
		Name:   relay.TrackName{Namespace: "room/alice", Name: "video"},
		Format: mrtp.EncodedVideo{Codec: mrtp.VP8},
	}, pipeline.CacheConfig{MaxGroups: 2})
	if err != nil {
		t.Fatal(err)
	}
	m2wFrames(t, caches[0], done)
	firefox := newTestClient(t, r, "room", "firefox")
	firefox.vp8Fmtp = firefoxVP8
	firefox.publishVP8("camera", nil, done)

	sub := newTestClient(t, r, "room", "sub")
	got := map[string]bool{}
	for range 2 {
		tr := awaitTrack(t, sub)
		var rcv received
		go rcv.read(tr)
		waitFor(t, tr.StreamID()+" media", 10*time.Second, func() bool { return rcv.count.Load() >= 60 })
		got[tr.StreamID()] = true
	}
	if !got["alice"] || !got["firefox"] {
		t.Errorf("tracks from %v, want alice and firefox", got)
	}
}
