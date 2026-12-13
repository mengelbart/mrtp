package mediafile

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/mrtp/v2/pipeline"
)

func TestIVFRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.ivf")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	format := mrtp.EncodedVideo{Codec: mrtp.VP8}
	sink := NewIVFSink(file)
	if err := sink.Negotiate(format); err != nil {
		t.Fatal(err)
	}
	pool := pipeline.NewPool(func() *mrtp.EncodedFrame { return &mrtp.EncodedFrame{} }, func(*mrtp.EncodedFrame) {})
	// VP8 frame tags: an even first byte is a key frame.
	payloads := [][]byte{{0, 2, 3}, {1, 5}, {2}}
	for i, payload := range payloads {
		p := pool.Get()
		p.Value().Data = payload
		p.Value().Config = &mrtp.VideoConfig{Width: 64, Height: 48}
		p.Value().PTS = time.Hour + time.Duration(i)*33*time.Millisecond
		if err := sink.Write(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := sink.Close(); err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		reader, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		src, err := NewIVFSource(reader)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = src.Close() }()
		if src.Format() != format {
			t.Fatalf("format %v, want %v", src.Format(), format)
		}
		if src.frames != uint32(len(payloads)) {
			t.Fatalf("frame count %v, want %v", src.frames, len(payloads))
		}
		start := time.Now()
		for i, want := range payloads {
			p, err := src.Pull(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			f := p.Value()
			pts := time.Duration(i) * 33 * time.Millisecond
			if !bytes.Equal(f.Data, want) || f.PTS != pts || time.Since(start) != pts {
				t.Fatalf("frame %v: data %v pts %v at %v", i, f.Data, f.PTS, time.Since(start))
			}
			if f.Keyframe != (i != 1) {
				t.Fatalf("frame %v: keyframe %v", i, f.Keyframe)
			}
			if f.Keyframe && (f.Config == nil || f.Config.Width != 64 || f.Config.Height != 48) {
				t.Fatalf("frame %v: config %+v, want 64x48", i, f.Config)
			}
			if !f.Keyframe && f.Config != nil {
				t.Fatalf("frame %v: config %+v on a delta frame", i, f.Config)
			}
			p.Release()
		}
		if _, err := src.Pull(context.Background()); !errors.Is(err, io.EOF) {
			t.Fatalf("pull after the last frame: %v", err)
		}
	})
}

func TestIsKeyframeVP9(t *testing.T) {
	for _, tc := range []struct {
		b    byte
		want bool
	}{
		{0b1000_0000, true},  // profile 0, key frame
		{0b1000_0100, false}, // profile 0, non-key frame
		{0b1000_1000, false}, // profile 0, show_existing_frame
		{0b1011_0000, true},  // profile 3, reserved bit, key frame
		{0b1011_0010, false}, // profile 3, non-key frame
		{0b0000_0000, false}, // bad frame marker
	} {
		if got := isKeyframe(mrtp.VP9, []byte{tc.b}); got != tc.want {
			t.Errorf("isKeyframe(%08b) = %v, want %v", tc.b, got, tc.want)
		}
	}
}

func TestIVFSinkRejectsH264(t *testing.T) {
	if err := NewIVFSink(nopWriteCloser{}).Negotiate(mrtp.EncodedVideo{Codec: mrtp.H264}); err == nil {
		t.Fatal("H264 accepted")
	}
}

type nopWriteCloser struct{}

func (nopWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (nopWriteCloser) Close() error                { return nil }
