//go:build cgo

package gstreamer

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/go-gst/go-gst/gst"
	"github.com/mengelbart/mrtp"
)

type Source int

const (
	Videotestsrc Source = iota
	Filesrc
)

type StreamSourceOption func(*StreamSource) error

type StreamSource struct {
	source             Source
	codec              mrtp.Codec
	fileSourceLocation string
	payloadType        uint

	bin      *gst.Bin
	elements []*gst.Element
	encoder  *gst.Element
}

func StreamSourcePayloadType(pt int) StreamSourceOption {
	return func(rs *StreamSource) error {
		rs.payloadType = uint(pt)
		return nil
	}
}

func StreamSourceType(source Source) StreamSourceOption {
	return func(rs *StreamSource) error {
		rs.source = source
		return nil
	}
}

func StreamSourceCodec(codec mrtp.Codec) StreamSourceOption {
	return func(rs *StreamSource) error {
		rs.codec = codec
		return nil
	}
}

func StreamSourceFileSourceLocation(location string) StreamSourceOption {
	return func(rs *StreamSource) error {
		rs.fileSourceLocation = location
		return nil
	}
}

func NewStreamSource(name string, opts ...StreamSourceOption) (*StreamSource, error) {
	s := &StreamSource{
		source:             Videotestsrc,
		codec:              mrtp.H264,
		fileSourceLocation: "",
		payloadType:        96,
		bin:                gst.NewBin(name),
		elements:           []*gst.Element{},
		encoder:            &gst.Element{},
	}
	for _, opt := range opts {
		if err := opt(s); err != nil {
			return nil, err
		}
	}

	followUpElms := make([]*gst.Element, 0)

	cs, err := gst.NewElement("clocksync")
	if err != nil {
		return nil, err
	}
	followUpElms = append(followUpElms, cs)

	var pay *gst.Element
	switch s.codec {
	case mrtp.H264:
		encSettings := map[string]any{
			"pass":          0,    // const rate
			"speed-preset":  1,    // ultrafast
			"tune":          4,    // zerolatency
			"bitrate":       750,  // init bitrate in kbps
			"key-int-max":   0,    // auto
			"intra-refresh": true, // use intra refresh instead of key frames
		}
		s.encoder, err = gst.NewElementWithProperties("x264enc", encSettings)
		if err != nil {
			return nil, err
		}
		paySettings := map[string]any{
			"pt":             s.payloadType,
			"mtu":            uint(1200),
			"aggregate-mode": 1, // zero-latency
			"seqnum-offset":  1,
		}
		pay, err = gst.NewElementWithProperties("rtph264pay", paySettings)
		if err != nil {
			return nil, err
		}
		followUpElms = append(followUpElms, s.encoder, pay)
	case mrtp.VP8:
		settings := map[string]any{
			"deadline":        1,  // real time
			"cpu-used":        16, // quality/speed
			"error-resilient": 0,  // better for packet loss
			"threads":         8,
			"end-usage":       1, // constant bitrate
		}
		s.encoder, err = gst.NewElementWithProperties("vp8enc", settings)
		if err != nil {
			return nil, err
		}
		pay, err = gst.NewElement("rtpvp8pay")
		if err != nil {
			return nil, err
		}
		if err = SetProperties(pay, map[string]any{
			"pt":            s.payloadType,
			"mtu":           uint(1200),
			"seqnum-offset": 1,
		}); err != nil {
			return nil, err
		}
		followUpElms = append(followUpElms, s.encoder, pay)
	default:
		return nil, fmt.Errorf("unknown codec: %v", s.codec)
	}

	// probe to log pts before ecnoder
	encSinkPad := s.encoder.GetStaticPad("sink")
	encSinkPad.AddProbe(gst.PadProbeTypeBuffer, getFrameProbe("encoder sink"))

	// probe to log pts after encoder
	encSrcPad := s.encoder.GetStaticPad("src")
	encSrcPad.AddProbe(gst.PadProbeTypeBuffer, getFrameProbe("encoder src"))

	// probe to log mapping PTS -> RTP timestamp
	paySrcPad := pay.GetStaticPad("src")
	paySrcPad.AddProbe(gst.PadProbeTypeBuffer, getRTPtoPTSMappingProbe("rtp to pts mapping"))

	// queue to ensure pipeline acts as a real-time source
	queueSettings := map[string]any{
		"leaky":            2,              // leaky on downstream (old buffers)
		"max-size-buffers": 200 * 2,        // default is 200
		"max-size-bytes":   10485760 * 2,   // default is 10MB
		"max-size-time":    1000000000 * 2, // in nanoseconds, default is 1 second
	}
	queue, err := gst.NewElementWithProperties("queue", queueSettings)
	if err != nil {
		return nil, err
	}
	followUpElms = append(followUpElms, queue)

	switch s.source {
	case Videotestsrc:
		vts, err := gst.NewElement("videotestsrc")
		if err != nil {
			return nil, err
		}
		s.elements = append(s.elements, vts)
		s.elements = append(s.elements, followUpElms...)
		if err := s.bin.AddMany(s.elements...); err != nil {
			return nil, err
		}
		if err := gst.ElementLinkMany(s.elements...); err != nil {
			return nil, err
		}

		srcpad := queue.GetStaticPad("src")
		ghostpad := gst.NewGhostPad("src", srcpad)
		if !s.bin.AddPad(ghostpad.Pad) {
			return nil, errors.New("failed to add ghostpad to RTPStreamSource")
		}

	case Filesrc:
		fs, err := gst.NewElement("filesrc")
		if err != nil {
			return nil, err
		}
		if err = fs.Set("location", s.fileSourceLocation); err != nil {
			return nil, err
		}

		decodebin, err := gst.NewElement("decodebin")
		if err != nil {
			return nil, err
		}
		s.elements = append(s.elements, fs, decodebin)
		if err := s.bin.AddMany(s.elements...); err != nil {
			return nil, err
		}
		if err = fs.Link(decodebin); err != nil {
			return nil, err
		}

		// Create ghost pad with no target yet
		// will be set in decodebin callback
		ghostpad := gst.NewGhostPadNoTarget("src", gst.PadDirectionSource)
		if !s.bin.AddPad(ghostpad.Pad) {
			return nil, errors.New("failed to add ghostpad to RTPStreamSource")
		}

		// decodebin callback
		if _, err = decodebin.Connect("pad-added", func(self *gst.Element, decodeSrcPad *gst.Pad) {
			var isVideo bool
			caps := decodeSrcPad.GetCurrentCaps()
			for i := 0; i < caps.GetSize(); i++ {
				st := caps.GetStructureAt(i)
				if strings.HasPrefix(st.Name(), "video/") {
					isVideo = true
				}
			}

			if !isVideo {
				return
			}

			// link follow up pipeline togehter
			if addErr := s.bin.AddMany(followUpElms...); addErr != nil {
				panic(addErr)
			}
			if linkErr := gst.ElementLinkMany(followUpElms...); linkErr != nil {
				panic(linkErr)
			}
			s.elements = append(s.elements, followUpElms...)

			// link decodebin's src pad to the follow up pipeline
			followUpSinkPad := followUpElms[0].GetStaticPad("sink")
			if decodeSrcPad.Link(followUpSinkPad) != gst.PadLinkOK {
				panic("Failed to link decodebin to encoder")
			}

			// rest is for syncing the elements
			for _, e := range s.elements {
				e.SyncStateWithParent()
			}

			// Set ghost pad target now that pipeline exists
			srcpad := queue.GetStaticPad("src")
			if !ghostpad.SetTarget(srcpad) {
				panic("Failed to set ghostpad target")
			}
		}); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unknown source format: %v", s.source)
	}

	return s, nil
}

func (s *StreamSource) Element() *gst.Element {
	return s.bin.Element
}

func (s *StreamSource) SrcPad() (*gst.Pad, error) {
	pad := s.bin.GetStaticPad("src")
	if pad == nil {
		return nil, errors.New("src pad not found")
	}
	return pad, nil
}

// SetBitrate sets the target bit rate of the encoder
func (s *StreamSource) SetBitrate(ratebps uint) error {
	// reduce target rate
	slog.Info("NEW_TARGET_MEDIA_RATE", "rate", ratebps)

	switch s.codec {
	case mrtp.H264:
		rateKbps := ratebps / 1000
		return s.encoder.Set("bitrate", rateKbps)
	case mrtp.VP8:
		return s.encoder.Set("target-bitrate", int(ratebps))
	default:
		return fmt.Errorf("unknown codec: %v", s.codec)
	}
}

// MimeType returns the media type of the encoded stream in "<media>/<codec>"
// form.
func (s *StreamSource) MimeType() string {
	return s.codec.MimeType()
}
