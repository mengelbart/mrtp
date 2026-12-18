package main

import (
	"errors"
	"io"
	"os/exec"
	"slices"
	"testing"
	"time"
)

func TestWebcamArgs(t *testing.T) {
	c := webcamConfig{device: "/dev/video2", inputFormat: "mjpeg", size: "640x480", fps: 15, rate: 500_000, gop: 30}
	args := c.args()
	for _, want := range [][2]string{
		{"-i", "/dev/video2"},
		{"-input_format", "mjpeg"},
		{"-video_size", "640x480"},
		{"-framerate", "15"},
		{"-b:v", "500000"},
		{"-g", "30"},
	} {
		i := slices.Index(args, want[0])
		if i < 0 || args[i+1] != want[1] {
			t.Errorf("missing %v in %v", want, args)
		}
	}
	// ffmpeg applies input options only before the input.
	if slices.Index(args, "-video_size") > slices.Index(args, "-i") {
		t.Errorf("input options after the input: %v", args)
	}

	c.inputFormat = ""
	if slices.Contains(c.args(), "-input_format") {
		t.Error("empty input format passed to ffmpeg")
	}
}

func TestStartWebcamRejectsConfig(t *testing.T) {
	if _, err := startWebcam(t.Context(), webcamConfig{rate: 1, gop: 1}); err == nil {
		t.Error("no error for 0 fps")
	}
}

func TestProcessReader(t *testing.T) {
	r, err := startProcess(exec.Command("sh", "-c", "printf data"))
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(r); err != nil || string(b) != "data" {
		t.Errorf("read %q, %v", b, err)
	}

	r, err = startProcess(exec.Command("sh", "-c", "printf data; exit 3"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(r)
	var exit *exec.ExitError
	if string(b) != "data" || !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Errorf("read %q, %v, want exit status 3", b, err)
	}
}

func TestProcessReaderClose(t *testing.T) {
	r, err := startProcess(exec.Command("sleep", "60"))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = r.Close()
		_ = r.Close()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not stop the process")
	}
}
