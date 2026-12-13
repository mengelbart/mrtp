package fake

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/syncodec"
)

// frameCollector keeps the size, PTS, duration and keyframe flag of every
// frame it is written.
type frameCollector struct {
	frames []mrtp.EncodedFrame
	eos    int
}

func (c *frameCollector) Negotiate(mrtp.Format) error { return nil }
func (c *frameCollector) EndOfStream() error          { c.eos++; return nil }
func (c *frameCollector) Close() error                { return nil }

func (c *frameCollector) Write(p mrtp.Packet[mrtp.EncodedFrame]) error {
	defer p.Release()
	f := *p.Value()
	f.Data = make([]byte, len(f.Data))
	c.frames = append(c.frames, f)
	return nil
}

func newSource(t *testing.T, model Model, duration time.Duration, opts ...syncodec.Option) (*Source, *frameCollector) {
	t.Helper()
	codec := syncodec.DefaultConfig()
	for _, o := range opts {
		o(&codec)
	}
	src, err := New(Config{Model: model, Codec: codec, Duration: duration})
	if err != nil {
		t.Fatal(err)
	}
	c := &frameCollector{}
	if err = src.Connect(c); err != nil {
		t.Fatal(err)
	}
	return src, c
}

func TestSourceFrames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// 8 fps for one second at 64 kbit/s is 8 frames of 1000 bytes
		src, c := newSource(t, Perfect, time.Second,
			syncodec.WithFramesPerSecond(8),
			syncodec.WithRateRange(1, 1_000_000),
			syncodec.WithInitialTargetBitrate(64_000),
		)
		start := time.Now()
		if err := src.Run(context.Background()); err != nil {
			t.Fatal(err)
		}

		if len(c.frames) != 8 || c.eos != 1 {
			t.Fatalf("got %v frames and %v ends of stream, want 8 and 1", len(c.frames), c.eos)
		}
		var end time.Duration
		for i, f := range c.frames {
			if len(f.Data) != 1000 {
				t.Errorf("frame %v has %v bytes, want 1000", i, len(f.Data))
			}
			if f.PTS != end {
				t.Errorf("frame %v starts at %v, want the previous frame's end %v", i, f.PTS, end)
			}
			if f.Keyframe != (i == 0) {
				t.Errorf("frame %v keyframe = %v, want %v", i, f.Keyframe, i == 0)
			}
			if (f.Config != nil) != f.Keyframe {
				t.Errorf("frame %v config = %v with keyframe = %v", i, f.Config, f.Keyframe)
			}
			if f.Config != nil && (f.Config.Width != 1280 || f.Config.Height != 720) {
				t.Errorf("frame %v config = %+v, want 1280x720", i, f.Config)
			}
			end = f.PTS + f.Duration
		}
		if end != time.Second {
			t.Errorf("frames end at %v, want 1s", end)
		}
		// the first frame is due one interval after the start, and the
		// frame due at 1s ends the run
		if elapsed := time.Since(start); elapsed != 9*time.Second/8 {
			t.Errorf("run took %v, want %v", elapsed, 9*time.Second/8)
		}
	})
}

func TestSourceTargetBitrate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src, c := newSource(t, Perfect, time.Second,
			syncodec.WithFramesPerSecond(8),
			syncodec.WithRateRange(1, 1_000_000),
			syncodec.WithInitialTargetBitrate(64_000),
		)
		go func() {
			time.Sleep(time.Second / 2)
			if err := src.Control(mrtp.TargetBitrate{Bps: 128_000}); err != nil {
				t.Error(err)
			}
		}()
		if err := src.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if first, last := len(c.frames[0].Data), len(c.frames[len(c.frames)-1].Data); first != 1000 || last != 2000 {
			t.Errorf("first and last frame have %v and %v bytes, want 1000 and 2000", first, last)
		}
	})
}

func TestSourceLayerDemand(t *testing.T) {
	cases := []struct {
		name   string
		demand mrtp.LayerDemand
		want   int
	}{
		{"max of wanted", mrtp.LayerDemand{Layers: []mrtp.LayerWant{{Wanted: true, MaxBps: 128_000}, {Wanted: true, MaxBps: 96_000}, {MaxBps: 500_000}}}, 2000},
		{"no limit", mrtp.LayerDemand{Layers: []mrtp.LayerWant{{Wanted: true, MaxBps: 128_000}, {Wanted: true}}}, 1000},
		{"nothing wanted", mrtp.LayerDemand{Layers: []mrtp.LayerWant{{MaxBps: 128_000}}}, 1000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				src, c := newSource(t, Perfect, time.Second,
					syncodec.WithFramesPerSecond(8),
					syncodec.WithRateRange(1, 1_000_000),
					syncodec.WithInitialTargetBitrate(64_000),
				)
				go func() {
					time.Sleep(time.Second / 2)
					if err := src.Control(tc.demand); err != nil {
						t.Error(err)
					}
				}()
				if err := src.Run(context.Background()); err != nil {
					t.Fatal(err)
				}
				if last := len(c.frames[len(c.frames)-1].Data); last != tc.want {
					t.Errorf("last frame has %v bytes, want %v", last, tc.want)
				}
			})
		})
	}
}

func TestSourceUnsupportedControl(t *testing.T) {
	src, _ := newSource(t, Perfect, 0)
	if err := src.Control(nil); !errors.Is(err, mrtp.ErrUnsupportedControl) {
		t.Errorf("Control(nil) = %v, want %v", err, mrtp.ErrUnsupportedControl)
	}
}

func TestSourceStatisticalKeyframes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src, c := newSource(t, Statistical, 2*time.Second, syncodec.WithSeed(1))
		go func() {
			time.Sleep(time.Second)
			if err := src.Control(mrtp.KeyFrameRequest{}); err != nil {
				t.Error(err)
			}
		}()
		if err := src.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		keyframes := 0
		for _, f := range c.frames {
			if f.Keyframe {
				keyframes++
			}
		}
		if !c.frames[0].Keyframe || keyframes != 2 {
			t.Errorf("first frame keyframe = %v and %v keyframes, want true and 2", c.frames[0].Keyframe, keyframes)
		}
	})
}

func TestSourceCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src, c := newSource(t, Perfect, 0)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := src.Run(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Run = %v, want %v", err, context.DeadlineExceeded)
		}
		if len(c.frames) == 0 || c.eos != 0 {
			t.Errorf("got %v frames and %v ends of stream, want some and 0", len(c.frames), c.eos)
		}
	})
}
