package webrtc

import (
	"slices"
	"strings"
	"testing"

	"github.com/mengelbart/rtc/jsep"
	"github.com/mengelbart/rtc/transport"
)

func TestPickCodecFollowsOfferOrder(t *testing.T) {
	s := &jsep.Section{Kind: jsep.KindVideo, Codecs: []jsep.Codec{
		{PayloadType: 35, Name: "AV1"},
		{PayloadType: 36, Name: "rtx", Fmtp: "apt=35"},
		{PayloadType: 96, Name: "VP8"},
		{PayloadType: 98, Name: "VP9"},
	}}
	if c := pickCodec(s); c == nil || c.Name != "AV1" {
		t.Fatalf("pickCodec = %v, want AV1", c)
	}
	s.Codecs = []jsep.Codec{{PayloadType: 100, Name: "red"}, {PayloadType: 98, Name: "VP9"}, {PayloadType: 96, Name: "VP8"}}
	if c := pickCodec(s); c == nil || c.Name != "VP9" {
		t.Fatalf("pickCodec = %v, want VP9", c)
	}
	s.Codecs = []jsep.Codec{{PayloadType: 100, Name: "red"}}
	if c := pickCodec(s); c != nil {
		t.Fatalf("pickCodec = %v, want nil", c)
	}
}

func TestForwardableCodecs(t *testing.T) {
	s := &jsep.Section{Kind: jsep.KindVideo, Codecs: []jsep.Codec{
		{PayloadType: 96, Name: "VP8"},
		{PayloadType: 97, Name: "rtx", Fmtp: "apt=96"},
		{PayloadType: 100, Name: "red"},
		{PayloadType: 102, Name: "H264"},
	}}
	got := forwardableCodecs(s)
	if len(got) != 2 || got[0].codec.Name != "VP8" || got[1].codec.Name != "H264" {
		t.Fatalf("forwardableCodecs = %v", got)
	}
	if got[0].rtx == nil || got[0].rtx.PayloadType != 97 || got[1].rtx != nil {
		t.Fatalf("retransmission codecs = %v, %v", got[0].rtx, got[1].rtx)
	}
}

func TestOfferFmtp(t *testing.T) {
	const h264 = "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"
	for _, tc := range []struct{ name, fmtp, want string }{
		{"VP8", "", ""},
		{"VP8", "max-fs=12288;max-fr=60", ""},
		{"VP9", "", "profile-id=0"},
		{"VP9", "max-fs=12288;max-fr=60", "profile-id=0"},
		{"VP9", "profile-id=2", "profile-id=2"},
		{"AV1", "", "profile=0"},
		{"AV1", "level-idx=5;profile=1;tier=0", "profile=1"},
		{"H264", h264, h264},
		{"h264", "profile-level-id=42E034; level-asymmetry-allowed=1; packetization-mode=1", h264},
		{"H264", "profile-level-id=640c1f", "level-asymmetry-allowed=1;packetization-mode=0;profile-level-id=640c1f"},
		{"H264", "", "level-asymmetry-allowed=1;packetization-mode=0;profile-level-id=42001f"},
		{"opus", "maxplaybackrate=48000;stereo=1;useinbandfec=1", "minptime=10;useinbandfec=1"},
	} {
		if got := offerFmtp(jsep.Codec{Name: tc.name, Fmtp: tc.fmtp}); got != tc.want {
			t.Errorf("offerFmtp(%s %q) = %q, want %q", tc.name, tc.fmtp, got, tc.want)
		}
	}
}

// ccfbOffer returns a publish offer with an audio and a video section, whose
// codecs have the given feedback besides transport-cc. The video codecs have
// RTX if rtx is set.
func ccfbOffer(t *testing.T, audio, vp8, h264 []string, rtx bool) *publishOffer {
	t.Helper()
	ext := []jsep.HeaderExtension{{ID: 3, URI: jsep.ExtTransportCC}, {ID: 4, URI: jsep.ExtMid}}
	fb := func(extra []string) []string { return append([]string{jsep.FeedbackTransportCC}, extra...) }
	video := []jsep.Codec{
		{PayloadType: 96, Name: "VP8", ClockRate: 90000, Feedback: fb(vp8)},
		{PayloadType: 102, Name: "H264", ClockRate: 90000, Feedback: fb(h264)},
	}
	if rtx {
		video = append(video,
			jsep.Codec{PayloadType: 97, Name: "rtx", ClockRate: 90000, Fmtp: "apt=96"},
			jsep.Codec{PayloadType: 103, Name: "rtx", ClockRate: 90000, Fmtp: "apt=102"})
	}
	sdp, err := jsep.Offer(jsep.Local{Transport: testParameters, Media: []jsep.Media{
		{Mid: "0", Kind: jsep.KindAudio, Direction: jsep.DirectionSendOnly, HeaderExtensions: ext, Codecs: []jsep.Codec{
			{PayloadType: 111, Name: "opus", ClockRate: 48000, Channels: 2, Feedback: fb(audio)},
		}},
		{Mid: "1", Kind: jsep.KindVideo, Direction: jsep.DirectionSendOnly, HeaderExtensions: ext, Codecs: video},
	}})
	if err != nil {
		t.Fatal(err)
	}
	o, err := parsePublishOffer(sdp)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

var testParameters = transport.Parameters{
	ICEUfrag:     "ufrag",
	ICEPassword:  "passwordpasswordpassword",
	Fingerprints: []transport.Fingerprint{{Algorithm: "sha-256", Value: strings.TrimSuffix(strings.Repeat("AB:", 32), ":")}},
}

func TestPublishAnswerFeedback(t *testing.T) {
	ccfb := []string{jsep.FeedbackCCFB}
	for _, tc := range []struct {
		name             string
		audio, vp8, h264 []string
		rtx, want        bool
	}{
		{"all codecs", ccfb, ccfb, ccfb, true, true},
		{"none", nil, nil, nil, true, false},
		{"not all sections", nil, ccfb, ccfb, true, false},
		{"not all codecs", ccfb, ccfb, nil, true, false},
		{"without RTX", ccfb, ccfb, ccfb, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answer, err := publishAnswer(ccfbOffer(t, tc.audio, tc.vp8, tc.h264, tc.rtx), testParameters)
			if err != nil {
				t.Fatal(err)
			}
			d, err := jsep.Parse(answer)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range d.Sections {
				if _, ok := s.HeaderExtensionID(jsep.ExtTransportCC); ok == tc.want {
					t.Errorf("section %s: transport-cc extension %v", s.Mid, ok)
				}
				for _, c := range s.Codecs {
					if c.Name == "rtx" {
						continue
					}
					if got := slices.Contains(c.Feedback, jsep.FeedbackCCFB); got != tc.want {
						t.Errorf("%s: CCFB %v, want %v", c.Name, got, tc.want)
					}
					if got := slices.Contains(c.Feedback, jsep.FeedbackTransportCC); got == tc.want {
						t.Errorf("%s: transport-cc %v, want %v", c.Name, got, !tc.want)
					}
				}
			}
		})
	}
}

func TestSubscribeAnswerFeedback(t *testing.T) {
	d := newDownTrack(testSubscriber(), nil, vp8Info, outCodec{pt: 96, rtxPT: 97})
	offer := jsep.Local{Transport: testParameters, Media: []jsep.Media{subscribeMedia("0", d), subscribeMedia("1", d)}}
	raw, err := jsep.Offer(offer)
	if err != nil {
		t.Fatal(err)
	}
	desc, err := jsep.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		// ccfb and inactive are per section.
		ccfb, inactive   [2]bool
		tcc, rtx         bool
		wantCCFB, wantCC bool
	}{
		{"both formats", [2]bool{true, true}, [2]bool{}, true, true, true, true},
		{"only CCFB", [2]bool{true, true}, [2]bool{}, false, true, true, false},
		{"only transport-cc", [2]bool{}, [2]bool{}, true, true, false, true},
		{"one section without CCFB", [2]bool{true, false}, [2]bool{}, true, true, false, true},
		{"inactive section without CCFB", [2]bool{true, false}, [2]bool{false, true}, true, true, true, true},
		{"all inactive", [2]bool{true, true}, [2]bool{true, true}, true, true, false, false},
		{"both formats without RTX", [2]bool{true, true}, [2]bool{}, true, false, false, true},
		{"only CCFB without RTX", [2]bool{true, true}, [2]bool{}, false, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := jsep.Local{Transport: testParameters}
			for i, m := range offer.Media {
				a := jsep.Media{Mid: m.Mid, Kind: m.Kind, Direction: jsep.DirectionRecvOnly, Codecs: slices.Clone(m.Codecs)}
				a.Codecs[0].Feedback = nil
				if tc.ccfb[i] {
					a.Feedback = []string{jsep.FeedbackCCFB}
				}
				if tc.inactive[i] {
					a.Direction = jsep.DirectionInactive
				}
				if tc.tcc {
					a.HeaderExtensions = m.HeaderExtensions
				}
				if !tc.rtx {
					a.Codecs = a.Codecs[:1]
				}
				l.Media = append(l.Media, a)
			}
			answer, err := jsep.Answer(desc, l)
			if err != nil {
				t.Fatal(err)
			}
			got, err := parseSubscribeAnswer(answer, offer)
			if err != nil {
				t.Fatal(err)
			}
			if got.useCCFB() != tc.wantCCFB || got.transportCC != tc.wantCC {
				t.Errorf("CCFB %v, transport-cc %v, want %v, %v", got.useCCFB(), got.transportCC, tc.wantCCFB, tc.wantCC)
			}
		})
	}
}

func TestUseCCFB(t *testing.T) {
	yes, no := []bool{true}, []bool{false}
	for _, tc := range []struct {
		name string
		a    subscribeAnswer
		want bool
	}{
		{"audio with both formats", subscribeAnswer{transportCC: true, receiving: yes, ccfb: yes}, false},
		{"audio with only CCFB", subscribeAnswer{receiving: yes, ccfb: yes}, true},
		{"video with both formats", subscribeAnswer{transportCC: true, video: true, receiving: yes, ccfb: yes}, true},
		{"nothing received", subscribeAnswer{receiving: no, ccfb: no}, false},
	} {
		if got := tc.a.useCCFB(); got != tc.want {
			t.Errorf("%s: useCCFB = %v, want %v", tc.name, got, tc.want)
		}
	}
}
