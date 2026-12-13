package rtp

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/mrtp/v2/pipeline"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
)

const (
	// DefaultMTU is the packet size limit when PacketizerConfig.MTU is zero.
	DefaultMTU = 1200

	rtpHeaderSize = 12
)

func newPayloader(c mrtp.Codec) (rtp.Payloader, error) {
	switch c {
	case mrtp.VP8:
		return &codecs.VP8Payloader{}, nil
	case mrtp.VP9:
		return &codecs.VP9Payloader{}, nil
	case mrtp.H264:
		return &codecs.H264Payloader{}, nil
	case mrtp.AV1:
		return &codecs.AV1Payloader{}, nil
	case mrtp.Fake:
		// G722 splits at the MTU and treats every byte as valid payload
		return &codecs.G722Payloader{}, nil
	}
	return nil, fmt.Errorf("rtp: unsupported codec %v", c)
}

// PacketizerConfig configures a [Packetizer].
type PacketizerConfig struct {
	Codec       mrtp.Codec
	PayloadType uint8
	SSRC        uint32
	// ClockRate is the RTP clock in Hz. Zero selects the codec's clock rate.
	ClockRate uint32
	// MTU is the size limit of a whole RTP packet. Zero selects [DefaultMTU].
	MTU uint16
	// InitialSequence is the sequence number of the first packet. Zero
	// selects a random one.
	InitialSequence uint16
	// TimestampOffset is added to the RTP timestamp, which otherwise is the
	// PTS in clock ticks.
	TimestampOffset uint32
}

// Packetizer turns encoded frames into RTP packets. The timestamp of a frame's
// packets is its PTS in clock ticks, the last packet of a frame carries the
// marker bit, and sequence numbers count up by one per packet.
type Packetizer struct {
	pipeline.UpControl
	cfg       PacketizerConfig
	payloader rtp.Payloader
	seq       uint16

	pool *pipeline.Pool[mrtp.RTPPacket]
	down mrtp.Sink[mrtp.RTPPacket]
}

// NewPacketizer returns a Packetizer for cfg.
func NewPacketizer(cfg PacketizerConfig) *Packetizer {
	if cfg.MTU == 0 {
		cfg.MTU = DefaultMTU
	}
	if cfg.ClockRate == 0 {
		cfg.ClockRate = uint32(cfg.Codec.ClockRate())
	}
	seq := cfg.InitialSequence
	if seq == 0 {
		seq = uint16(rand.Uint32())
	}
	return &Packetizer{
		cfg: cfg,
		seq: seq,
		pool: pipeline.NewPool(
			func() *mrtp.RTPPacket { return &mrtp.RTPPacket{Data: make([]byte, 0, cfg.MTU)} },
			func(p *mrtp.RTPPacket) { p.Data = p.Data[:0] },
		),
	}
}

// Negotiate implements mrtp.Sink. It takes encoded video of the configured
// codec.
func (p *Packetizer) Negotiate(f mrtp.Format) error {
	v, ok := f.(mrtp.EncodedVideo)
	if !ok {
		return fmt.Errorf("rtp: packetizer takes encoded video, not %v", f)
	}
	if v.Codec != p.cfg.Codec {
		return fmt.Errorf("rtp: packetizer is configured for %v, not %v", p.cfg.Codec, v.Codec)
	}
	if p.cfg.MTU <= rtpHeaderSize {
		return fmt.Errorf("rtp: MTU %v leaves no room for payload", p.cfg.MTU)
	}
	pl, err := newPayloader(p.cfg.Codec)
	if err != nil {
		return err
	}
	p.payloader = pl
	return nil
}

// Format implements mrtp.Source.
func (p *Packetizer) Format() mrtp.Format {
	return mrtp.RTP{
		Codec:       p.cfg.Codec,
		PayloadType: p.cfg.PayloadType,
		ClockRate:   p.cfg.ClockRate,
	}
}

// Connect implements mrtp.Source.
func (p *Packetizer) Connect(s mrtp.Sink[mrtp.RTPPacket]) error {
	if p.down != nil {
		return errors.New("rtp: packetizer is already connected")
	}
	p.down = s
	return nil
}

// Write implements mrtp.Sink.
func (p *Packetizer) Write(packet mrtp.Packet[mrtp.EncodedFrame]) error {
	defer packet.Release()
	if p.payloader == nil {
		return errors.New("rtp: packetizer wrote before it was negotiated")
	}
	frame := packet.Value()
	ts := uint32(durationToTicks(frame.PTS, p.cfg.ClockRate)) + p.cfg.TimestampOffset

	payloads := p.payloader.Payload(p.cfg.MTU-rtpHeaderSize, frame.Data)
	for i, payload := range payloads {
		pkt := rtp.Packet{
			Header: rtp.Header{
				Version:        2,
				Marker:         i == len(payloads)-1,
				PayloadType:    p.cfg.PayloadType,
				SequenceNumber: p.seq,
				Timestamp:      ts,
				SSRC:           p.cfg.SSRC,
			},
			Payload: payload,
		}
		p.seq++

		out := p.pool.Get()
		v := out.Value()
		size := pkt.MarshalSize()
		if cap(v.Data) < size {
			v.Data = make([]byte, size)
		}
		v.Data = v.Data[:size]
		if _, err := pkt.MarshalTo(v.Data); err != nil {
			out.Release()
			return err
		}
		if err := p.down.Write(out); err != nil {
			return err
		}
	}
	return nil
}

// EndOfStream implements mrtp.Sink.
func (p *Packetizer) EndOfStream() error { return p.down.EndOfStream() }

// Close implements mrtp.Element.
func (p *Packetizer) Close() error { return nil }

// durationToTicks converts d to clock ticks, without overflowing on long
// streams.
func durationToTicks(d time.Duration, clock uint32) int64 {
	c := int64(clock)
	return int64(d/time.Second)*c + int64(d%time.Second)*c/int64(time.Second)
}

// ticksToDuration converts clock ticks to a duration.
func ticksToDuration(ticks int64, clock uint32) time.Duration {
	c := int64(clock)
	return time.Duration(ticks/c)*time.Second + time.Duration(ticks%c)*time.Second/time.Duration(c)
}

var (
	_ mrtp.Sink[mrtp.EncodedFrame] = (*Packetizer)(nil)
	_ mrtp.Source[mrtp.RTPPacket]  = (*Packetizer)(nil)
)
