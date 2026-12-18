package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/mengelbart/mrtp"
	"github.com/mengelbart/mrtp/element/fake"
	"github.com/mengelbart/mrtp/element/mediafile"
	"github.com/mengelbart/mrtp/moq"
	"github.com/mengelbart/mrtp/pipeline"
	"github.com/mengelbart/syncodec"
	"github.com/quic-go/quic-go"
)

func runMoQPub(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("moq-pub", flag.ExitOnError)
	relayAddr := fs.String("relay", "localhost:4443", "relay address")
	namespace := fs.String("namespace", "mrtp", "track namespace, tuple elements separated by /")
	track := fs.String("track", "video", "track name")
	source := fs.String("source", "fake", "media source: fake, ivf or webcam (needs ffmpeg)")
	file := fs.String("file", "", "IVF file of the ivf source")
	duration := fs.Duration("duration", 0, "how long the fake source runs, 0 until interrupted")
	rate := fs.Int("rate", 1_000_000, "initial target bitrate of the fake source and bitrate of the webcam source in bit/s")
	minRate := fs.Int("min-rate", 150_000, "minimum bitrate of the fake source in bit/s")
	maxRate := fs.Int("max-rate", 1_500_000, "maximum bitrate of the fake source in bit/s")
	gop := fs.Int("gop", 60, "frames per group (key frame interval) of the fake and webcam sources")
	device := fs.String("device", "/dev/video0", "V4L2 device of the webcam source")
	inputFormat := fs.String("input-format", "mjpeg", "format requested from the webcam, e.g. mjpeg or yuyv422, empty for ffmpeg's default")
	size := fs.String("size", "1280x720", "video size of the webcam source")
	fps := fs.Int("fps", 30, "frame rate of the webcam source")
	var qf quicFlags
	qf.register(fs, true)
	_ = fs.Parse(args)

	g := pipeline.NewGraph()
	var src mrtp.Source[mrtp.EncodedFrame]
	var terminal mrtp.Driver
	switch *source {
	case "fake":
		codec := syncodec.DefaultConfig()
		for _, o := range []syncodec.Option{
			syncodec.WithInitialTargetBitrate(*rate),
			syncodec.WithRateRange(*minRate, *maxRate),
			syncodec.WithKeyFrameInterval(*gop),
		} {
			o(&codec)
		}
		f, err := fake.New(fake.Config{Model: fake.Statistical, Codec: codec, Duration: *duration})
		if err != nil {
			return err
		}
		src, terminal = f, f
	case "ivf", "webcam":
		var r io.ReadCloser
		var err error
		if *source == "webcam" {
			r, err = startWebcam(ctx, webcamConfig{
				device:      *device,
				inputFormat: *inputFormat,
				size:        *size,
				fps:         *fps,
				rate:        *rate,
				gop:         *gop,
			})
		} else {
			r, err = os.Open(*file)
		}
		if err != nil {
			return err
		}
		ivf, err := mediafile.NewIVFSource(r)
		if err != nil {
			_ = r.Close()
			return err
		}
		defer func() { _ = ivf.Close() }()
		pump := pipeline.NewPump[mrtp.EncodedFrame]()
		if err := g.Attach(ivf, pump); err != nil {
			return err
		}
		src, terminal = pump, pump
	default:
		return errors.New("unknown source " + *source)
	}

	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	qc, err := quic.DialAddr(dialCtx, *relayAddr, qf.clientTLS(), qf.config())
	if err != nil {
		return err
	}
	pub, err := moq.NewPublisher(dialCtx, qc, splitNamespace(*namespace), moq.PublisherConfig{PacingRate: pacingRate})
	if err != nil {
		return err
	}
	defer func() { _ = pub.Close() }()
	sink, err := pub.Track(*track)
	if err != nil {
		return err
	}
	if err := g.Connect(src, sink); err != nil {
		return err
	}
	if err := pub.Announce(dialCtx); err != nil {
		return err
	}
	g.Terminal(terminal)
	slog.Info("publishing", "namespace", *namespace, "track", *track, "source", *source)
	err = g.Run(ctx)
	// Give subscribers the end of the track before the session closes.
	time.Sleep(time.Second)
	return errors.Join(err, g.Close())
}
