package webrtc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/mengelbart/rtc/jsep"
	"github.com/mengelbart/rtc/media/keyframe"
	"github.com/mengelbart/rtc/media/pacer"
	"github.com/mengelbart/rtc/transport"
	"github.com/pion/rtcp"
)

// allocationTick is how often layers are selected and probes sent.
const allocationTick = 20 * time.Millisecond

// maxAnswerFailures is how many answers in a row may fail before the sections
// are only offered again once they change.
const maxAnswerFailures = 3

// section is one m-section of the subscriber offers. Sections are never
// removed or reused.
type section struct {
	mid   string
	media jsep.Media
	// down is nil once the track was removed.
	down *downTrack
}

// subscriber sends the tracks of a room's other clients to one client over a
// server-offered connection. At most one offer is in flight, changes made
// meanwhile go into the next one.
type subscriber struct {
	client    *client
	conn      *connection
	sessionID uint64
	// joinAge is Config.JoinMaxAge.
	joinAge time.Duration

	mu       sync.Mutex
	sections []*section
	// pts are the payload types of the offers by codec configuration. They
	// are never freed, since removed sections stay in the offers.
	pts     map[codecConfig]outCodec
	version uint64
	// offered is the offer in flight, offeredDowns its tracks by m-section.
	offered      *jsep.Local
	offeredDowns []*downTrack
	// changed is set if sections differ from the latest offer, or if they are
	// to be offered again after a failed answer.
	changed bool
	// failures counts the failed answers since the last accepted one.
	failures int
	// pacer is set once the first answer started the connection.
	pacer *pacer.Pacer
	// ccfb is set if the pacer relies on CCFB, fixed by the first answer.
	ccfb bool
	// unpaced sends the tracks accepted without CCFB while the pacer relies on
	// it. It is nil without ccfb.
	unpaced *pacer.Pacer
	cancel  context.CancelFunc
	touched time.Time
}

func newSubscriber(c *client, conn *connection) *subscriber {
	s := &subscriber{
		client:    c,
		conn:      conn,
		sessionID: rand.Uint64() >> 1,
		joinAge:   c.srv.cfg.JoinMaxAge,
		pts:       map[codecConfig]outCodec{},
	}
	conn.t.OnRTCP(s.onRTCP)
	return s
}

// add subscribes to ups. negotiate sends the offer.
func (s *subscriber) add(ups []upstream) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, up := range ups {
		t := up.info()
		oc, ok := s.payloadTypesLocked(t)
		if !ok {
			s.client.log.Warn("no free payload type", "track", t.name)
			continue
		}
		d := newDownTrack(s, up, t, oc)
		mid := strconv.Itoa(len(s.sections))
		s.sections = append(s.sections, &section{mid: mid, media: subscribeMedia(mid, d), down: d})
		s.changed = true
	}
}

// payloadTypesLocked returns the payload types of t's codec configuration,
// allocating them on first use. ok is false if none are free.
func (s *subscriber) payloadTypesLocked(t trackInfo) (oc outCodec, ok bool) {
	cfg := configOf(t.codec)
	if oc, ok := s.pts[cfg]; ok {
		return oc, true
	}
	used := map[uint8]bool{}
	for _, oc := range s.pts {
		used[oc.pt], used[oc.rtxPT] = true, true
	}
	free := func(pt uint8) bool { return pt != 0 && !used[pt] }
	next := func() uint8 {
		for _, pt := range dynamicPTs {
			if free(pt) {
				used[pt] = true
				return pt
			}
		}
		return 0
	}
	video := t.kind == jsep.KindVideo
	oc = outCodecs[cfg.name]
	if !free(oc.pt) || video && !free(oc.rtxPT) {
		oc = outCodec{pt: next()}
		if video {
			oc.rtxPT = next()
		}
		if oc.pt == 0 || video && oc.rtxPT == 0 {
			return outCodec{}, false
		}
	}
	s.pts[cfg] = oc
	return oc, true
}

// remove unsubscribes from ups.
func (s *subscriber) remove(ups []upstream) {
	s.mu.Lock()
	var removed []*downTrack
	for _, sec := range s.sections {
		if d := sec.down; d != nil && slices.Contains(ups, d.up) {
			removed = append(removed, d)
			sec.down = nil
			sec.media = inactive(sec.media)
			s.changed = true
		}
	}
	s.mu.Unlock()
	for _, d := range removed {
		d.stop()
	}
}

// negotiate offers the changed sections unless an offer is in flight.
func (s *subscriber) negotiate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.offerLocked()
}

func (s *subscriber) offerLocked() {
	if !s.changed || s.offered != nil || len(s.sections) == 0 {
		return
	}
	log := s.client.log
	local := jsep.Local{Transport: s.conn.t.LocalParameters(), SessionID: s.sessionID, SessionVersion: s.version}
	s.offeredDowns = s.offeredDowns[:0]
	for _, sec := range s.sections {
		local.Media = append(local.Media, sec.media)
		s.offeredDowns = append(s.offeredDowns, sec.down)
	}
	sdp, err := jsep.Offer(local)
	if err != nil {
		log.Error("subscribe offer", "err", err)
		return
	}
	s.version++
	s.changed = false
	s.offered = &local
	if err := s.client.peer.send(Message{Type: TypeSubscribeOffer, SDP: sdp}); err != nil {
		log.Warn("send subscribe offer", "err", err)
	}
}

func (s *subscriber) handleAnswer(raw string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.offered == nil {
		return errors.New("subscribe-answer without an offer")
	}
	offered := *s.offered
	s.offered = nil
	a, err := parseSubscribeAnswer(raw, offered)
	if err == nil && s.pacer == nil {
		err = s.startLocked(a)
	} else if err == nil {
		err = s.checkFeedbackLocked(a)
	}
	if err != nil {
		s.failures++
		if s.failures < maxAnswerFailures {
			// The next negotiate offers the sections again.
			s.changed = true
			return err
		}
		s.client.log.Warn("subscribe answers keep failing", "failures", s.failures)
		return fmt.Errorf("%d subscribe answers failed, next offer when the room's tracks change: %w", s.failures, err)
	}
	s.failures = 0
	for i, d := range s.offeredDowns {
		if d == nil || !a.receiving[i] {
			continue
		}
		if s.ccfb && !a.ccfb[i] {
			d.activate(s.unpaced, a.rtx[i], false)
		} else {
			d.activate(s.pacer, a.rtx[i], s.ccfb)
		}
	}
	s.offerLocked()
	return nil
}

// checkFeedbackLocked returns an error if a drops CCFB for a track that relies
// on it.
func (s *subscriber) checkFeedbackLocked(a subscribeAnswer) error {
	for i, d := range s.offeredDowns {
		if d != nil && a.receiving[i] && !a.ccfb[i] && d.usesCCFB() {
			return errors.New("subscribe answer drops CCFB")
		}
	}
	return nil
}

func (s *subscriber) startLocked(a subscribeAnswer) error {
	if err := s.conn.t.Start(a.remote, a.role); err != nil {
		return err
	}
	log := s.client.log
	ctrl := s.client.srv.cfg.Controller
	opts := pacer.Options{Logger: log}
	switch {
	case ctrl != nil && a.useCCFB():
		s.ccfb = true
		opts.ECN = s.client.srv.cfg.ECN
	case a.transportCC:
		opts.TransportCCExtensionID = outTransportCCID
	default:
		ctrl = nil
	}
	p := pacer.New(ctrl, s.conn.t.WriteRTP, opts)
	s.pacer = p
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	run := func(p *pacer.Pacer) {
		if err := p.Run(ctx); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, transport.ErrClosed) {
			log.Warn("pacer", "err", err)
		}
	}
	go run(p)
	if s.ccfb {
		s.unpaced = pacer.New(nil, s.conn.t.WriteRTP, pacer.Options{Logger: log})
		go run(s.unpaced)
	}
	go s.run(ctx, p)
	return nil
}

func (s *subscriber) addCandidate(c string) error {
	s.mu.Lock()
	started := s.pacer != nil
	s.mu.Unlock()
	if !started {
		return nil
	}
	return s.conn.t.AddRemoteCandidate(c)
}

func (s *subscriber) close() {
	s.mu.Lock()
	var removed []*downTrack
	for _, sec := range s.sections {
		if sec.down != nil {
			removed = append(removed, sec.down)
			sec.down = nil
		}
	}
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()
	for _, d := range removed {
		d.stop()
	}
	s.conn.close()
}

func (s *subscriber) downs() []*downTrack {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*downTrack
	for _, sec := range s.sections {
		if sec.down != nil {
			out = append(out, sec.down)
		}
	}
	return out
}

// onRTCP feeds congestion control feedback to the pacer and answers NACKs
// and keyframe requests.
func (s *subscriber) onRTCP(in transport.Packet) {
	pkts, err := rtcp.Unmarshal(in.Data)
	if err != nil {
		return
	}
	s.mu.Lock()
	p, ccfb := s.pacer, s.ccfb
	touch := in.Received.Sub(s.touched) >= touchInterval
	if touch {
		s.touched = in.Received
	}
	s.mu.Unlock()
	if touch {
		s.client.rs.Touch()
	}
	if p == nil {
		return
	}
	if err := p.HandleRTCP(selectedFeedback(pkts, ccfb), in.Received); err != nil {
		s.client.log.Debug("feedback", "err", err)
	}
	downs := s.downs()
	now := time.Now()
	for _, pkt := range pkts {
		if n, ok := pkt.(*rtcp.TransportLayerNack); ok {
			for _, d := range downs {
				if d.ssrc == n.MediaSSRC {
					d.retransmit(n, now)
				}
			}
		}
	}
	for _, ssrc := range keyframe.Requests(pkts) {
		for _, d := range downs {
			if d.ssrc == ssrc {
				d.requestKeyframe()
			}
		}
	}
}

// selectedFeedback returns pkts without the congestion control reports of the
// format the pacer does not rely on.
func selectedFeedback(pkts []rtcp.Packet, ccfb bool) []rtcp.Packet {
	var out []rtcp.Packet
	for _, pkt := range pkts {
		switch pkt.(type) {
		case *rtcp.CCFeedbackReport:
			if !ccfb {
				continue
			}
		case *rtcp.TransportLayerCC:
			if ccfb {
				continue
			}
		}
		out = append(out, pkt)
	}
	return out
}

// run selects layers from the pacer's rate and probes until ctx is done.
func (s *subscriber) run(ctx context.Context, p *pacer.Pacer) {
	tick := time.NewTicker(allocationTick)
	defer tick.Stop()
	// budget holds probe bytes not sent yet.
	var budget float64
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if !s.conn.isReady() {
			continue
		}
		probe := s.allocate(p.Rate(), time.Now())
		budget += float64(probe) / 8 * allocationTick.Seconds()
		budget = s.probe(budget)
	}
}

// allocate splits rate equally between the accepted video tracks after the
// accepted audio tracks and selects their layers. It returns the rate to fill
// with probes, so that the estimate of an application-limited connection can
// grow to the next layer.
func (s *subscriber) allocate(rate uint64, now time.Time) uint64 {
	var audio uint64
	var videos []*downTrack
	for _, d := range s.downs() {
		if !d.active() {
			continue
		}
		if d.info.kind == jsep.KindAudio {
			audio += d.up.bitrate(0, now)
		} else {
			videos = append(videos, d)
		}
	}
	if len(videos) == 0 {
		return 0
	}
	share := uint64(math.MaxUint64)
	if rate > 0 {
		share = 0
		if rate > audio {
			share = (rate - audio) / uint64(len(videos))
		}
	}
	current, wanted := audio, audio
	for _, d := range videos {
		c, w := d.allocate(share, now)
		current, wanted = current+c, wanted+w
	}
	if limit := min(rate, wanted); limit > current {
		return limit - current
	}
	return 0
}

// probe sends padding for budget bytes and returns the rest. Only tracks whose
// packets the pacer gets feedback for carry probes.
func (s *subscriber) probe(budget float64) float64 {
	for _, d := range s.downs() {
		if s.ccfb && !d.usesCCFB() {
			continue
		}
		for budget >= paddingSize {
			n := d.probe()
			if n == 0 {
				break
			}
			budget -= float64(n)
		}
	}
	return min(budget, paddingSize)
}
