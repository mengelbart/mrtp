package moq

import (
	"encoding/binary"
	"errors"
	"slices"
	"time"

	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/mrtp/v2/pipeline"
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

// fillFrame sets f from the parsed header h of the object at group and object,
// received at ingress. It copies everything it keeps out of h.
func fillFrame(f *mrtp.EncodedFrame, h frameHeader, group, object uint64, ingress time.Time) {
	f.Data = append(f.Data[:0], h.data...)
	f.PTS = h.pts
	f.Duration = h.duration
	f.Keyframe = h.keyframe
	f.Config = nil
	if h.config != nil {
		f.Config = &mrtp.VideoConfig{
			Width:    h.config.Width,
			Height:   h.config.Height,
			InitData: slices.Clone(h.config.InitData),
		}
	}
	f.Group, f.Object = group, object
	f.Ingress = ingress
}

var framePool = pipeline.NewPool(
	func() *mrtp.EncodedFrame { return &mrtp.EncodedFrame{} },
	func(f *mrtp.EncodedFrame) { *f = mrtp.EncodedFrame{Data: f.Data[:0]} },
)

// FrameToObject is a pipeline element that maps each encoded frame to one MoQ
// object. It takes the ids of frames that carry them, and otherwise numbers
// groups itself, starting one at each keyframe.
type FrameToObject struct {
	down mrtp.Sink[Object]

	group, object uint64
	started       bool
}

// NewFrameToObject returns a FrameToObject.
func NewFrameToObject() *FrameToObject { return &FrameToObject{} }

// Negotiate implements mrtp.Sink. It takes any encoded video.
func (m *FrameToObject) Negotiate(f mrtp.Format) error {
	if _, ok := f.(mrtp.EncodedVideo); !ok {
		return errors.New("moq: frame mapping takes encoded video")
	}
	return nil
}

// Format implements mrtp.Source.
func (m *FrameToObject) Format() mrtp.Format { return Objects{} }

// Connect implements mrtp.Source.
func (m *FrameToObject) Connect(s mrtp.Sink[Object]) error {
	if m.down != nil {
		return errors.New("moq: frame mapping is already connected")
	}
	m.down = s
	return nil
}

// Write implements mrtp.Sink.
func (m *FrameToObject) Write(p mrtp.Packet[mrtp.EncodedFrame]) error {
	defer p.Release()
	f := p.Value()
	switch {
	case f.Group != 0 || f.Object != 0:
		m.group, m.object = f.Group, f.Object
	case !m.started:
	case f.Keyframe:
		m.group++
		m.object = 0
	default:
		m.object++
	}
	m.started = true
	out := objectPool.Get()
	*out.Value() = Object{ID: m.object, Group: m.group, Payload: appendFrame(nil, f, time.Now())}
	return m.down.Write(out)
}

// EndOfStream implements mrtp.Sink.
func (m *FrameToObject) EndOfStream() error { return m.down.EndOfStream() }

// Close implements mrtp.Element.
func (m *FrameToObject) Close() error { return nil }

// ObjectToFrame is a pipeline element that maps each MoQ object to one encoded
// frame, with the group and object ids of the object.
type ObjectToFrame struct {
	// VideoFormat is what the element reports as its format, since the
	// payload carries no codec. It defaults to the fake codec.
	VideoFormat mrtp.EncodedVideo
	down        mrtp.Sink[mrtp.EncodedFrame]
}

// NewObjectToFrame returns an ObjectToFrame.
func NewObjectToFrame() *ObjectToFrame {
	return &ObjectToFrame{VideoFormat: mrtp.EncodedVideo{Codec: mrtp.Fake}}
}

// Negotiate implements mrtp.Sink. It takes MoQ objects.
func (m *ObjectToFrame) Negotiate(f mrtp.Format) error {
	if _, ok := f.(Objects); !ok {
		return errors.New("moq: object mapping takes moq objects")
	}
	return nil
}

// Format implements mrtp.Source.
func (m *ObjectToFrame) Format() mrtp.Format { return m.VideoFormat }

// Connect implements mrtp.Source.
func (m *ObjectToFrame) Connect(s mrtp.Sink[mrtp.EncodedFrame]) error {
	if m.down != nil {
		return errors.New("moq: object mapping is already connected")
	}
	m.down = s
	return nil
}

// Write implements mrtp.Sink.
func (m *ObjectToFrame) Write(p mrtp.Packet[Object]) error {
	defer p.Release()
	o := p.Value()
	h, err := parseFrame(o.Payload)
	if err != nil {
		return err
	}
	out := framePool.Get()
	fillFrame(out.Value(), h, o.Group, o.ID, time.Now())
	return m.down.Write(out)
}

// EndOfStream implements mrtp.Sink.
func (m *ObjectToFrame) EndOfStream() error { return m.down.EndOfStream() }

// Close implements mrtp.Element.
func (m *ObjectToFrame) Close() error { return nil }

// objectSink is a sink that stores each object in the group it names.
type objectSink struct {
	cache *pipeline.Cache[Object]
}

func (s objectSink) Negotiate(f mrtp.Format) error { return s.cache.Negotiate(f) }
func (s objectSink) Write(p mrtp.Packet[Object]) error {
	s.cache.Append(p.Value().Group, p)
	return nil
}
func (s objectSink) EndOfStream() error { return s.cache.EndOfStream() }
func (s objectSink) Close() error       { return s.cache.EndOfStream() }

var (
	_ mrtp.Sink[mrtp.EncodedFrame]   = (*FrameToObject)(nil)
	_ mrtp.Source[Object]            = (*FrameToObject)(nil)
	_ mrtp.Sink[Object]              = (*ObjectToFrame)(nil)
	_ mrtp.Source[mrtp.EncodedFrame] = (*ObjectToFrame)(nil)
)
