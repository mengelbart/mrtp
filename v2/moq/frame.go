package moq

import (
	"encoding/binary"
	"errors"
	"time"

	"github.com/mengelbart/mrtp/v2"
)

// Objects of mrtp research clients carry one encoded frame each, behind a
// header of a flags byte and the varints PTS, duration (microseconds) and send
// time (Unix microseconds). The relay forwards payloads without parsing them.

const flagKeyframe = 0x01

var errShortFrame = errors.New("moq: short frame payload")

// appendFrame appends the object payload for f, sent at sent.
func appendFrame(buf []byte, f *mrtp.EncodedFrame, sent time.Time) []byte {
	var flags byte
	if f.Keyframe {
		flags |= flagKeyframe
	}
	buf = append(buf, flags)
	buf = binary.AppendUvarint(buf, uint64(f.PTS.Microseconds()))
	buf = binary.AppendUvarint(buf, uint64(f.Duration.Microseconds()))
	buf = binary.AppendUvarint(buf, uint64(sent.UnixMicro()))
	return append(buf, f.Data...)
}

// frameHeader is the parsed header of an object payload.
type frameHeader struct {
	keyframe bool
	pts      time.Duration
	duration time.Duration
	sent     time.Time
	// data is the frame data, aliasing the payload.
	data []byte
}

func parseFrame(p []byte) (frameHeader, error) {
	if len(p) < 1 {
		return frameHeader{}, errShortFrame
	}
	h := frameHeader{keyframe: p[0]&flagKeyframe != 0}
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
	h.data = p
	return h, nil
}
