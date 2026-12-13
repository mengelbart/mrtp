// Package fake generates encoded frames of the Fake codec from a syncodec
// traffic model. The frames' payloads are zeros.
package fake

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/mrtp/v2/pipeline"
	"github.com/mengelbart/syncodec"
)

// Model selects the syncodec traffic model.
type Model int

const (
	// Perfect emits frames whose sizes add up to exactly the target rate.
	Perfect Model = iota
	// Statistical is the RFC 8593 statistical codec model.
	Statistical
)

// Config configures a Source.
type Config struct {
	Model Model
	// Codec holds the model parameters, see syncodec.DefaultConfig.
	Codec syncodec.Config
	// Duration is how long the source emits frames. Zero runs until the
	// context passed to Run is done.
	Duration time.Duration
}

// Source emits the frames of a syncodec model in real time. Its first frame
// is a keyframe.
type Source struct {
	driver   *syncodec.Driver
	duration time.Duration

	pool *pipeline.Pool[mrtp.EncodedFrame]
	down mrtp.Sink[mrtp.EncodedFrame]

	// written while Run runs
	cancel  context.CancelCauseFunc
	started bool
	origin  time.Duration
}

// New returns a Source for cfg.
func New(cfg Config) (*Source, error) {
	var gen syncodec.Generator
	var err error
	switch cfg.Model {
	case Perfect:
		gen, err = syncodec.NewPerfectGeneratorFromConfig(cfg.Codec)
	case Statistical:
		gen, err = syncodec.NewStatisticalGeneratorFromConfig(cfg.Codec)
	default:
		return nil, fmt.Errorf("fake: unknown model %v", cfg.Model)
	}
	if err != nil {
		return nil, err
	}
	s := &Source{
		duration: cfg.Duration,
		pool: pipeline.NewPool(
			func() *mrtp.EncodedFrame { return &mrtp.EncodedFrame{} },
			func(f *mrtp.EncodedFrame) { *f = mrtp.EncodedFrame{Data: f.Data[:0]} },
		),
	}
	s.driver = syncodec.NewDriver(gen, (*frameWriter)(s))
	s.driver.RequestKeyFrame()
	return s, nil
}

// Format implements mrtp.Source.
func (s *Source) Format() mrtp.Format {
	return mrtp.EncodedVideo{Codec: mrtp.Fake}
}

// Connect implements mrtp.Source.
func (s *Source) Connect(down mrtp.Sink[mrtp.EncodedFrame]) error {
	if s.down != nil {
		return errors.New("fake: source is already connected")
	}
	s.down = down
	return nil
}

// Control implements mrtp.Controllable. It handles TargetBitrate, clamped to
// the model's rate range, and KeyFrameRequest, which the Perfect model
// ignores. For LayerDemand the source is a single layer source, so the highest
// MaxBps of the wanted layers is its target. It keeps its rate if nothing is
// wanted or a wanted layer has no limit.
func (s *Source) Control(e mrtp.ControlEvent) error {
	switch e := e.(type) {
	case mrtp.TargetBitrate:
		s.driver.SetTargetBitrate(e.Bps)
	case mrtp.KeyFrameRequest:
		s.driver.RequestKeyFrame()
	case mrtp.LayerDemand:
		if bps, ok := demandedRate(e); ok {
			s.driver.SetTargetBitrate(bps)
		}
	default:
		return mrtp.UnsupportedControl(e)
	}
	return nil
}

// demandedRate is the highest rate of the wanted layers, false if none is
// wanted or one has no limit.
func demandedRate(d mrtp.LayerDemand) (int, bool) {
	var bps int
	for _, l := range d.Layers {
		switch {
		case !l.Wanted:
		case l.MaxBps <= 0:
			return 0, false
		default:
			bps = max(bps, l.MaxBps)
		}
	}
	return bps, bps > 0
}

// Run implements mrtp.Driver. It ends the stream once Duration has passed.
func (s *Source) Run(ctx context.Context) error {
	if s.down == nil {
		return errors.New("fake: source runs with its output wired")
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	s.cancel = cancel
	if err := s.driver.Run(runCtx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := context.Cause(runCtx); !errors.Is(err, errDone) {
		return err
	}
	return s.down.EndOfStream()
}

// Close implements mrtp.Element.
func (s *Source) Close() error {
	return nil
}

var errDone = errors.New("fake: duration reached")

// frameWriter adapts a Source to syncodec.FrameWriter.
type frameWriter Source

func (w *frameWriter) WriteFrame(f syncodec.Frame) {
	first := !w.started
	if first {
		w.started = true
		w.origin = f.Timestamp
	}
	pts := f.Timestamp - w.origin
	if w.duration > 0 && pts >= w.duration {
		w.cancel(errDone)
		return
	}
	packet := w.pool.Get()
	frame := packet.Value()
	frame.Data = slices.Grow(frame.Data[:0], f.Size)[:f.Size]
	clear(frame.Data)
	frame.PTS = pts
	frame.Duration = f.Duration
	frame.Keyframe = f.KeyFrame || first
	if frame.Keyframe {
		frame.Config = &mrtp.VideoConfig{
			Width:  uint(f.Resolution.Width),
			Height: uint(f.Resolution.Height),
		}
	}
	if err := w.down.Write(packet); err != nil {
		w.cancel(err)
	}
}

var (
	_ mrtp.Source[mrtp.EncodedFrame] = (*Source)(nil)
	_ mrtp.Driver                    = (*Source)(nil)
	_ mrtp.Controllable              = (*Source)(nil)
)
