package moq

import (
	"encoding/binary"
	"errors"
	"time"

	"github.com/mengelbart/mrtp/v2"
)

// Objects of mrtp research clients carry one encoded frame each, behind a
// header of a flags byte and the varints PTS, duration (microseconds) and send
// time (Unix microseconds). With flagConfig, the varints width, height and
// length of the init data follow, then the init data. The relay forwards
// payloads without parsing them.

const (
	flagKeyframe = 0x01
	flagConfig   = 0x02
)

var errShortFrame = errors.New("moq: short frame payload")

// appendFrame appends the object payload for f, sent at sent.
func appendFrame(buf []byte, f *mrtp.EncodedFrame, sent time.Time) []byte {
	var flags byte
	if f.Keyframe {
		flags |= flagKeyframe
	}
	if f.Config != nil {
		flags |= flagConfig
	}
	buf = append(buf, flags)
	buf = binary.AppendUvarint(buf, uint64(f.PTS.Microseconds()))
	buf = binary.AppendUvarint(buf, uint64(f.Duration.Microseconds()))
	buf = binary.AppendUvarint(buf, uint64(sent.UnixMicro()))
	if c := f.Config; c != nil {
		buf = binary.AppendUvarint(buf, uint64(c.Width))
		buf = binary.AppendUvarint(buf, uint64(c.Height))
		buf = binary.AppendUvarint(buf, uint64(len(c.InitData)))
		buf = append(buf, c.InitData...)
	}
	return append(buf, f.Data...)
}

// frameHeader is the parsed header of an object payload.
type frameHeader struct {
	keyframe bool
	pts      time.Duration
	duration time.Duration
	sent     time.Time
	// config is nil without flagConfig, its InitData aliases the payload.
	config *mrtp.VideoConfig
	// data is the frame data, aliasing the payload.
	data []byte
}

func parseFrame(p []byte) (frameHeader, error) {
	if len(p) < 1 {
		return frameHeader{}, errShortFrame
	}
	flags := p[0]
	h := frameHeader{keyframe: flags&flagKeyframe != 0}
	p = p[1:]
	var vals [3]uint64
	for i := range vals {
		v, n := binary.Uvarint(p)
		if n <= 0 {
			return frameHeader{}, errShortFrame
		}
		vals[i] = v
		p = p[n:]
	}
	h.pts = time.Duration(vals[0]) * time.Microsecond
	h.duration = time.Duration(vals[1]) * time.Microsecond
	h.sent = time.UnixMicro(int64(vals[2]))
	if flags&flagConfig != 0 {
		var cv [3]uint64
		for i := range cv {
			v, n := binary.Uvarint(p)
			if n <= 0 {
				return frameHeader{}, errShortFrame
			}
			cv[i] = v
			p = p[n:]
		}
		if cv[2] > uint64(len(p)) {
			return frameHeader{}, errShortFrame
		}
		h.config = &mrtp.VideoConfig{Width: uint(cv[0]), Height: uint(cv[1])}
		if cv[2] > 0 {
			h.config.InitData = p[:cv[2]]
			p = p[cv[2]:]
		}
	}
	h.data = p
	return h, nil
}
