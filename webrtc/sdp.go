package webrtc

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/mengelbart/rtc/jsep"
	"github.com/mengelbart/rtc/media/keyframe"
	"github.com/mengelbart/rtc/transport"
)

// outCodec holds the payload types the server sends a codec configuration
// with, rtxPT zero for audio. Each configuration of a subscriber connection
// has its own, since all its sections share one BUNDLE group.
type outCodec struct {
	pt, rtxPT uint8
}

// codecConfig identifies a codec configuration, by lower-case name.
type codecConfig struct {
	name      string
	clockRate uint32
	channels  int
	fmtp      string
}

func configOf(c jsep.Codec) codecConfig {
	return codecConfig{name: strings.ToLower(c.Name), clockRate: c.ClockRate, channels: c.Channels, fmtp: offerFmtp(c)}
}

// offerFmtp returns the format parameters subscribers are offered c with. They
// are the same for all configurations a receiver may treat as one codec, which
// a BUNDLE group needs to use one payload type for them. Limits and preferences
// of the publisher as a receiver are left out.
func offerFmtp(c jsep.Codec) string {
	params := map[string]string{}
	for p := range strings.SplitSeq(strings.ToLower(c.Fmtp), ";") {
		k, v, _ := strings.Cut(strings.TrimSpace(p), "=")
		params[k] = v
	}
	param := func(name, def string) string { return cmp.Or(params[name], def) }
	switch strings.ToLower(c.Name) {
	case "opus":
		return "minptime=10;useinbandfec=1"
	case "vp9":
		return "profile-id=" + param("profile-id", "0")
	case "av1":
		return "profile=" + param("profile", "0")
	case "h264":
		// The default is the Baseline profile (RFC 6184, section 8.1).
		id := param("profile-level-id", "42000a")
		if len(id) == 6 {
			id = id[:4] + offerH264Level
		}
		return "level-asymmetry-allowed=1;packetization-mode=" + param("packetization-mode", "0") + ";profile-level-id=" + id
	}
	return ""
}

// dynamicPTs are the payload types for configurations whose outCodecs entry
// is taken.
var dynamicPTs = func() []uint8 {
	var pts []uint8
	for pt := uint8(96); pt <= 127; pt++ {
		pts = append(pts, pt)
	}
	for pt := uint8(35); pt <= 63; pt++ {
		pts = append(pts, pt)
	}
	return pts
}()

// forwardable lists the codecs the relay forwards, by lower-case name.
var forwardable = map[jsep.Kind][]string{
	jsep.KindAudio: {"opus"},
	jsep.KindVideo: {"vp8", "h264", "vp9", "av1"},
}

// outCodecs are the payload types of each codec's first configuration.
var outCodecs = map[string]outCodec{
	"opus": {pt: 111},
	"vp8":  {pt: 96, rtxPT: 97},
	"vp9":  {pt: 98, rtxPT: 99},
	"h264": {pt: 102, rtxPT: 103},
	"av1":  {pt: 45, rtxPT: 46},
}

const (
	// outTransportCCID is the transport-cc header extension id of subscriber offers.
	outTransportCCID = 3
	outCNAME         = "mrtp"
	// offerH264Level is the level_idc of all H264 offers, level 3.1.
	offerH264Level = "1f"
)

// publishExtensions are the header extensions publish answers accept.
var publishExtensions = []jsep.HeaderExtension{
	{URI: jsep.ExtMid}, {URI: jsep.ExtRID}, {URI: jsep.ExtRepairedRID}, {URI: jsep.ExtTransportCC},
}

// publishOffer is a parsed and checked publish offer.
type publishOffer struct {
	desc   *jsep.Description
	remote transport.Parameters
	media  []publishMedia
}

// publishMedia is one m-section of a publish offer.
type publishMedia struct {
	*jsep.Section
	// codec is nil if the section has no forwardable codec, rtx nil if the
	// codec has no retransmission codec.
	codec, rtx *jsep.Codec
	// codecs are all forwardable codecs of the section, the first is codec.
	codecs                       []publishCodec
	midExt, ridExt, rridExt, tcc int
}

// publishCodec is a forwardable codec of a publish offer with its
// retransmission codec, nil if it has none.
type publishCodec struct {
	codec, rtx *jsep.Codec
}

// sends reports whether the section carries media to the relay.
func (m *publishMedia) sends() bool {
	return m.codec != nil && !m.Rejected && m.Mid != "" &&
		(m.Direction == jsep.DirectionSendOnly || m.Direction == jsep.DirectionSendRecv || m.Direction == "")
}

// trackID is the msid track id of the section, or its mid.
func (m *publishMedia) trackID() string {
	if len(m.MSID) == 2 && m.MSID[1] != "" && m.MSID[1] != "-" {
		return strings.Trim(m.MSID[1], "{}")
	}
	return m.Mid
}

// rids returns the simulcast layers in offered order, lowest quality first by
// convention, or a single empty layer without simulcast.
func (m *publishMedia) rids() []string {
	var rids []string
	if m.Simulcast != nil {
		for _, alts := range m.Simulcast.Send {
			rids = append(rids, alts[0].RID)
		}
	}
	if len(rids) == 0 {
		return []string{""}
	}
	return rids
}

// ccfb reports whether the relay sends CCFB instead of transport-cc, which it
// does if every section it receives offers it for all forwardable codecs. If
// all of them offer transport-cc too, it is preferred for video without RTX, see
// subscribeAnswer.useCCFB.
func (o *publishOffer) ccfb() bool {
	found, transportCC, videoWithoutRTX := false, true, false
	for _, m := range o.media {
		if !m.sends() {
			continue
		}
		for _, pc := range m.codecs {
			if !slices.Contains(pc.codec.Feedback, jsep.FeedbackCCFB) {
				return false
			}
			if m.tcc == 0 || !slices.Contains(pc.codec.Feedback, jsep.FeedbackTransportCC) {
				transportCC = false
			}
			if m.Kind == jsep.KindVideo && pc.rtx == nil {
				videoWithoutRTX = true
			}
		}
		found = true
	}
	return found && (!videoWithoutRTX || !transportCC)
}

func parsePublishOffer(raw string) (*publishOffer, error) {
	d, err := jsep.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse publish offer: %w", err)
	}
	if err := jsep.DefaultRules.Check(d); err != nil {
		return nil, fmt.Errorf("publish offer: %w", err)
	}
	o := &publishOffer{desc: d, remote: d.Transport()}
	if len(o.remote.Fingerprints) == 0 {
		return nil, errors.New("publish offer has no media")
	}
	for _, s := range d.Sections {
		m := publishMedia{Section: s}
		m.midExt, _ = s.HeaderExtensionID(jsep.ExtMid)
		m.ridExt, _ = s.HeaderExtensionID(jsep.ExtRID)
		m.rridExt, _ = s.HeaderExtensionID(jsep.ExtRepairedRID)
		m.tcc, _ = s.HeaderExtensionID(jsep.ExtTransportCC)
		m.codec = pickCodec(s)
		m.rtx = rtxOf(s, m.codec)
		m.codecs = forwardableCodecs(s)
		o.media = append(o.media, m)
	}
	return o, nil
}

// pickCodec returns the first codec of the section the relay forwards, so the
// publisher's preference wins.
func pickCodec(s *jsep.Section) *jsep.Codec {
	for i := range s.Codecs {
		if slices.Contains(forwardable[s.Kind], strings.ToLower(s.Codecs[i].Name)) {
			return &s.Codecs[i]
		}
	}
	return nil
}

// forwardableCodecs returns the codecs of the section the relay forwards in
// offered order, so that the publisher can switch between them.
func forwardableCodecs(s *jsep.Section) []publishCodec {
	var out []publishCodec
	for i := range s.Codecs {
		if c := &s.Codecs[i]; slices.Contains(forwardable[s.Kind], strings.ToLower(c.Name)) {
			out = append(out, publishCodec{codec: c, rtx: rtxOf(s, c)})
		}
	}
	return out
}

func rtxOf(s *jsep.Section, c *jsep.Codec) *jsep.Codec {
	if c == nil {
		return nil
	}
	for i := range s.Codecs {
		if apt, ok := jsep.APT(s.Codecs[i]); ok && apt == c.PayloadType {
			return &s.Codecs[i]
		}
	}
	return nil
}

// keyframeCodec returns the keyframe detector of a video codec.
func keyframeCodec(c jsep.Codec) keyframe.Codec {
	k, _ := keyframe.CodecFromMimeType("video/" + c.Name)
	return k
}

// publishAnswer writes the ICE-lite, DTLS passive answer receiving the
// forwardable codecs of each sending section, with NACK and RTX for video, and
// the first alternative of each simulcast layer. It accepts either CCFB or
// transport-cc.
func publishAnswer(o *publishOffer, local transport.Parameters) (string, error) {
	l := jsep.Local{Transport: local}
	ccfb := o.ccfb()
	extensions := publishExtensions
	if ccfb {
		extensions = slices.DeleteFunc(slices.Clone(extensions), func(e jsep.HeaderExtension) bool { return e.URI == jsep.ExtTransportCC })
	}
	for _, m := range o.media {
		if !m.sends() {
			l.Media = append(l.Media, jsep.Media{Mid: m.Mid, Kind: m.Kind, Protocol: m.Protocol, Rejected: true})
			continue
		}
		am := jsep.Media{
			Mid:              m.Mid,
			Kind:             m.Kind,
			Protocol:         m.Protocol,
			Direction:        jsep.DirectionRecvOnly,
			HeaderExtensions: jsep.MatchHeaderExtensions(m.HeaderExtensions, extensions),
		}
		if ccfb {
			am.Feedback = []string{jsep.FeedbackCCFB}
		}
		for _, pc := range m.codecs {
			c := *pc.codec
			c.Feedback = nil
			want := []string{jsep.FeedbackPLI, jsep.FeedbackFIR}
			if !ccfb && m.tcc != 0 {
				want = append(want, jsep.FeedbackTransportCC)
			}
			if m.Kind == jsep.KindVideo {
				want = append(want, jsep.FeedbackNACK)
			}
			for _, fb := range want {
				if slices.Contains(pc.codec.Feedback, fb) {
					c.Feedback = append(c.Feedback, fb)
				}
			}
			am.Codecs = append(am.Codecs, c)
			if m.Kind == jsep.KindVideo && pc.rtx != nil {
				rtx := *pc.rtx
				rtx.Feedback = nil
				am.Codecs = append(am.Codecs, rtx)
			}
		}
		if m.Simulcast != nil && len(m.Simulcast.Send) > 0 {
			// Only the first alternative of each layer is a layer in rids.
			am.Simulcast = &jsep.Simulcast{}
			for _, alts := range m.Simulcast.Send {
				am.RIDs = append(am.RIDs, jsep.RID{ID: alts[0].RID, Direction: "recv"})
				am.Simulcast.Recv = append(am.Simulcast.Recv, alts[:1])
			}
		}
		l.Media = append(l.Media, am)
	}
	if !slices.ContainsFunc(l.Media, func(m jsep.Media) bool { return !m.Rejected }) {
		return "", errors.New("publish offer has no forwardable media")
	}
	return jsep.Answer(o.desc, l)
}

// subscribeMedia returns the sendonly m-section of a subscriber offer for d.
func subscribeMedia(mid string, d *downTrack) jsep.Media {
	t := d.info
	kind := t.kind
	m := jsep.Media{
		Mid:              mid,
		Kind:             kind,
		Feedback:         []string{jsep.FeedbackCCFB},
		HeaderExtensions: []jsep.HeaderExtension{{ID: outTransportCCID, URI: jsep.ExtTransportCC}},
	}
	c := t.codec
	c.PayloadType = d.pt
	c.Fmtp = offerFmtp(c)
	c.Feedback = []string{jsep.FeedbackTransportCC}
	if kind == jsep.KindVideo {
		c.Feedback = append(c.Feedback, jsep.FeedbackNACK, jsep.FeedbackPLI, jsep.FeedbackFIR)
	}
	m.Codecs = []jsep.Codec{c}
	stream, track := t.stream, t.id
	msid := stream + " " + track
	m.Direction = jsep.DirectionSendOnly
	m.MSID = []string{stream, track}
	m.SSRCs = []jsep.SSRC{{SSRC: d.ssrc, CNAME: outCNAME, MSID: msid}}
	if kind == jsep.KindVideo {
		m.Codecs = append(m.Codecs, jsep.Codec{PayloadType: d.rtxPT, Name: "rtx", ClockRate: c.ClockRate, Fmtp: fmt.Sprintf("apt=%d", d.pt)})
		m.SSRCs = append(m.SSRCs, jsep.SSRC{SSRC: d.rtxSSRC, CNAME: outCNAME, MSID: msid})
		m.SSRCGroups = []jsep.SSRCGroup{{Semantics: "FID", SSRCs: []uint32{d.ssrc, d.rtxSSRC}}}
	}
	return m
}

// inactive returns m without its stream, for a removed track.
func inactive(m jsep.Media) jsep.Media {
	m.Direction = jsep.DirectionInactive
	m.MSID, m.SSRCs, m.SSRCGroups = nil, nil, nil
	return m
}

// subscribeAnswer is what the server needs from a subscriber's answer.
type subscribeAnswer struct {
	remote transport.Parameters
	role   transport.DTLSRole
	// transportCC is set if the client accepted transport-cc feedback.
	transportCC bool
	// video is set if the client receives video, videoWithoutRTX if it receives
	// some without RTX.
	video, videoWithoutRTX bool
	// receiving, rtx and ccfb are indexed like the m-sections. ccfb is only set
	// for sections the client receives.
	receiving, rtx, ccfb []bool
}

// useCCFB reports whether the server relies on CCFB. Without RTX, a
// retransmission has the SSRC and sequence number of the original, which CCFB
// cannot tell apart, so transport-cc is preferred. It is also preferred without
// video, since video added later may lack RTX.
func (a subscribeAnswer) useCCFB() bool {
	if !slices.Contains(a.receiving, true) || !slices.Equal(a.receiving, a.ccfb) {
		return false
	}
	return !a.transportCC || a.video && !a.videoWithoutRTX
}

func parseSubscribeAnswer(raw string, offer jsep.Local) (subscribeAnswer, error) {
	var a subscribeAnswer
	d, err := jsep.Parse(raw)
	if err != nil {
		return a, fmt.Errorf("parse subscribe answer: %w", err)
	}
	if err := jsep.DefaultRules.Check(d); err != nil {
		return a, fmt.Errorf("subscribe answer: %w", err)
	}
	if a.role, err = jsep.CheckAnswer(offer, d); err != nil {
		return a, fmt.Errorf("subscribe answer: %w", err)
	}
	for i, s := range d.Sections {
		receiving := !s.Rejected && s.Direction != jsep.DirectionInactive
		a.receiving = append(a.receiving, receiving)
		rtx := false
		if i < len(offer.Media) && len(offer.Media[i].Codecs) > 1 {
			rtxPT := offer.Media[i].Codecs[1].PayloadType
			rtx = slices.ContainsFunc(s.Codecs, func(c jsep.Codec) bool { return c.PayloadType == rtxPT })
		}
		a.rtx = append(a.rtx, rtx)
		if _, ok := s.HeaderExtensionID(jsep.ExtTransportCC); ok && receiving {
			a.transportCC = true
		}
		media, _ := s.Codec(offer.Media[i].Codecs[0].PayloadType)
		a.ccfb = append(a.ccfb, receiving && slices.Contains(media.Feedback, jsep.FeedbackCCFB))
		if receiving && s.Kind == jsep.KindVideo {
			a.video = true
			a.videoWithoutRTX = a.videoWithoutRTX || !rtx
		}
	}
	a.remote = d.Transport()
	if len(a.remote.Fingerprints) == 0 {
		return a, errors.New("subscribe answer has no media")
	}
	return a, nil
}
