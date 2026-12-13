package webrtc

import (
	"encoding/binary"
	"fmt"
	"strings"
	"sync"

	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/mrtp/v2/pipeline"
	"github.com/mengelbart/webrtc-go/jsep"
	"github.com/mengelbart/webrtc-go/media/keyframe"
)

// audioMinGroups is the least number of packets an audio cache keeps, since
// each audio packet is a group.
const audioMinGroups = 64

var rtpPool = pipeline.NewPool(
	func() *mrtp.RTPPacket { return &mrtp.RTPPacket{} },
	func(p *mrtp.RTPPacket) { p.Data = p.Data[:0] },
)

// unnamedRTP is the format of RTP packets of a codec that mrtp.Codec does not
// name, such as Opus.
type unnamedRTP struct {
	Name        string
	PayloadType uint8
	ClockRate   uint32
}

func (f unnamedRTP) String() string {
	return fmt.Sprintf("RTP %v pt=%v", f.Name, f.PayloadType)
}

// rtpFormat is the format of the packets of codec c in a layer cache.
func rtpFormat(c jsep.Codec) mrtp.Format {
	if name, err := mrtp.NewCodec(c.Name); err == nil {
		return mrtp.RTP{Codec: name, PayloadType: c.PayloadType, ClockRate: c.ClockRate}
	}
	return unnamedRTP{Name: strings.ToLower(c.Name), PayloadType: c.PayloadType, ClockRate: c.ClockRate}
}

// formatCodec returns the lower-case codec name of an RTP format.
func formatCodec(f mrtp.Format) (string, bool) {
	switch f := f.(type) {
	case mrtp.RTP:
		return strings.ToLower(f.Codec.String()), true
	case unnamedRTP:
		return f.Name, true
	}
	return "", false
}

// rtpPolicy is the pipeline.CachePolicy of an RTP layer cache. A video group
// starts at the first packet of a keyframe, and a retransmission or duplicate
// of that packet or a later one of the same keyframe does not start another.
// Every packet of an audio cache is a group.
type rtpPolicy struct {
	audio bool

	mu sync.Mutex
	kf keyframe.Codec
	// keyTS is the timestamp of the latest keyframe start, valid if hasKey.
	keyTS  uint32
	hasKey bool
	// restart makes the next packet start a group.
	restart bool
}

func newRTPPolicy(kind jsep.Kind, kf keyframe.Codec) *rtpPolicy {
	return &rtpPolicy{audio: kind == jsep.KindAudio, kf: kf}
}

// StartsGroup implements pipeline.CachePolicy.
func (p *rtpPolicy) StartsGroup(pkt *mrtp.RTPPacket) bool {
	if p.audio {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	start := p.noteLocked(pkt) || p.restart
	p.restart = false
	return start
}

// Size implements pipeline.CachePolicy.
func (*rtpPolicy) Size(pkt *mrtp.RTPPacket) int { return len(pkt.Data) }

// noteLocked reports whether pkt starts a keyframe newer than the latest one
// seen, so a retransmission or duplicate does not.
func (p *rtpPolicy) noteLocked(pkt *mrtp.RTPPacket) bool {
	ts, payload, ok := rtpParts(pkt.Data)
	if !ok || !keyframe.Starts(p.kf, payload) {
		return false
	}
	if p.hasKey && int32(ts-p.keyTS) <= 0 {
		return false
	}
	p.keyTS, p.hasKey = ts, true
	return true
}

// Seed records pkt as the start of a group the cache starts without asking the
// policy.
func (p *rtpPolicy) Seed(pkt *mrtp.RTPPacket) {
	if p.audio {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.noteLocked(pkt)
	p.restart = false
}

// Restart makes the next packet, of a new source, start a group. The latest
// keyframe is forgotten, since the new source's timestamps are unrelated.
func (p *rtpPolicy) Restart() {
	p.mu.Lock()
	p.restart, p.hasKey = true, false
	p.mu.Unlock()
}

// SetCodec switches to the keyframe detector of another codec.
func (p *rtpPolicy) SetCodec(kf keyframe.Codec) {
	p.mu.Lock()
	p.kf, p.hasKey, p.restart = kf, false, false
	p.mu.Unlock()
}

// rtpParts returns the timestamp and payload of a marshalled RTP packet.
func rtpParts(b []byte) (ts uint32, payload []byte, ok bool) {
	if len(b) < 12 {
		return 0, nil, false
	}
	n := 12 + int(b[0]&0x0f)*4
	if b[0]&0x10 != 0 {
		if len(b) < n+4 {
			return 0, nil, false
		}
		n += 4 + int(binary.BigEndian.Uint16(b[n+2:]))*4
	}
	if n > len(b) {
		return 0, nil, false
	}
	return binary.BigEndian.Uint32(b[4:]), b[n:], true
}

var _ pipeline.CachePolicy[mrtp.RTPPacket] = (*rtpPolicy)(nil)
