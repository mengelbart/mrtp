package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
)

// webcamConfig configures the capture and encoding of a V4L2 device.
type webcamConfig struct {
	device string
	// inputFormat is the pixel format or codec requested from the device,
	// empty for ffmpeg's choice.
	inputFormat string
	size        string
	fps         int
	// rate is the bitrate in bit/s.
	rate int
	// gop is the key frame interval in frames.
	gop int
}

// args returns the ffmpeg arguments that write the device's video to stdout as
// VP8 in IVF.
func (c webcamConfig) args() []string {
	rate := strconv.Itoa(c.rate)
	args := []string{
		"-hide_banner", "-loglevel", "error", "-nostdin",
		"-fflags", "nobuffer",
		"-f", "v4l2",
	}
	if c.inputFormat != "" {
		args = append(args, "-input_format", c.inputFormat)
	}
	return append(args,
		"-framerate", strconv.Itoa(c.fps),
		"-video_size", c.size,
		"-i", c.device,
		"-an",
		"-pix_fmt", "yuv420p",
		"-c:v", "libvpx",
		"-deadline", "realtime",
		"-cpu-used", "8",
		"-lag-in-frames", "0",
		"-b:v", rate, "-maxrate", rate, "-bufsize", rate,
		"-g", strconv.Itoa(c.gop),
		"-f", "ivf",
		"-flush_packets", "1",
		"pipe:1",
	)
}

// processReader reads the output of a process. After the last byte it reports
// why the process failed, or io.EOF if it did not.
type processReader struct {
	name string
	cmd  *exec.Cmd
	out  io.ReadCloser
	wait func() error
}

// startWebcam runs ffmpeg on the device until ctx is done or the reader is
// closed. ffmpeg's error messages go to stderr.
func startWebcam(ctx context.Context, c webcamConfig) (*processReader, error) {
	if c.fps <= 0 || c.rate <= 0 || c.gop <= 0 {
		return nil, errors.New("the webcam source needs a positive -fps, -rate and -gop")
	}
	return startProcess(exec.CommandContext(ctx, "ffmpeg", c.args()...))
}

func startProcess(cmd *exec.Cmd) (*processReader, error) {
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &processReader{name: cmd.Args[0], cmd: cmd, out: out, wait: sync.OnceValue(cmd.Wait)}, nil
}

func (r *processReader) Read(b []byte) (int, error) {
	n, err := r.out.Read(b)
	if err == nil {
		return n, nil
	}
	if werr := r.wait(); werr != nil {
		return n, fmt.Errorf("%v: %w", r.name, werr)
	}
	return n, err
}

// Close stops the process.
func (r *processReader) Close() error {
	_ = r.cmd.Process.Kill()
	_ = r.wait()
	return nil
}
