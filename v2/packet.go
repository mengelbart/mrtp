package mrtp

import "time"

// A Packet is one owned reference to a value of type T. [Sink.Write] and
// [Puller.Pull] transfer ownership, so the receiver must either Release the
// packet or pass it downstream. Clone first to keep or fan out a packet.
type Packet[T any] interface {
	// Value is valid until Release.
	Value() *T

	// Clone returns an independent reference, which the caller must Release.
	Clone() Packet[T]

	// Release gives the reference up.
	Release()
}

// RawFrame is one decoded picture, its planes pointing into pooled buffers.
type RawFrame struct {
	Y, Cb, Cr []byte

	PTS      time.Duration
	Duration time.Duration
}

// EncodedFrame is one coded picture.
type EncodedFrame struct {
	Data []byte

	PTS      time.Duration
	Duration time.Duration

	Keyframe bool
	// Config is set on keyframes and nil otherwise.
	Config *VideoConfig

	// Group and Object locate the frame in its track: a group starts at a
	// keyframe, and objects count from 0 within it.
	Group, Object uint64
	// Layer is the simulcast layer, indexed from the lowest quality up.
	Layer int
	// Ingress is when the frame entered the relay or pipeline, zero if unknown.
	Ingress time.Time
}

// VideoConfig is the configuration of the group a keyframe starts.
type VideoConfig struct {
	Width, Height uint
	// InitData is codec initialization data, nil when the bitstream carries it.
	InitData []byte
}

// RTPPacket is one marshalled RTP packet.
type RTPPacket struct {
	Data []byte
}

// RTPBytes says where an RTP packet keeps its buffer, for the io adapters.
func RTPBytes(p *RTPPacket) *[]byte {
	return &p.Data
}

// Marker reports the RTP marker bit, which ends an access unit.
func (p *RTPPacket) Marker() bool {
	return len(p.Data) > 1 && p.Data[1]&0x80 != 0
}

// DataChunk is non-media payload, such as a data channel's.
type DataChunk struct {
	Data []byte
}

// RTCPPacket is one marshalled RTCP packet.
type RTCPPacket struct {
	Data []byte
}

// RTCPBytes says where an RTCP packet keeps its buffer, for the io adapters.
func RTCPBytes(p *RTCPPacket) *[]byte {
	return &p.Data
}
