package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/mengelbart/mrtp/v2"
	"github.com/mengelbart/mrtp/v2/element/mediafile"
	"github.com/mengelbart/mrtp/v2/moq"
	"github.com/mengelbart/mrtp/v2/pipeline"
	"github.com/quic-go/quic-go"
)

func runMoQSub(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("moq-sub", flag.ExitOnError)
	relayAddr := fs.String("relay", "localhost:4443", "relay address")
	namespace := fs.String("namespace", "mrtp", "track namespace, tuple elements separated by /")
	track := fs.String("track", "video", "track name")
	ivf := fs.String("ivf", "", "write the frames to this IVF file")
	codecName := fs.String("codec", "vp8", "codec of the track, for the IVF file")
	frameLog := fs.String("frame-log", "", "write one JSON line per received object to this file, - for stdout")
	var qf quicFlags
	qf.register(fs, true)
	_ = fs.Parse(args)

	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	qc, err := quic.DialAddr(dialCtx, *relayAddr, qf.clientTLS(), qf.config())
	if err != nil {
		return err
	}
	sub, err := moq.NewSubscriber(qc)
	if err != nil {
		return err
	}
	defer func() { _ = sub.Close() }()
	ns := splitNamespace(*namespace)
	if err := sub.WaitAnnounced(dialCtx, ns); err != nil {
		return err
	}
	src, err := sub.Subscribe(dialCtx, ns, *track)
	if err != nil {
		return err
	}
	slog.Info("subscribed", "namespace", *namespace, "track", *track)

	if *frameLog != "" {
		var w io.Writer = os.Stdout
		if *frameLog != "-" {
			f, err := os.Create(*frameLog)
			if err != nil {
				return err
			}
			defer func() { _ = f.Close() }()
			w = f
		}
		enc := json.NewEncoder(w)
		src.OnFrame = func(f moq.FrameInfo) { _ = enc.Encode(f) }
	}

	var sink mrtp.Sink[mrtp.EncodedFrame] = discard{}
	if *ivf != "" {
		codec, err := mrtp.NewCodec(*codecName)
		if err != nil {
			return err
		}
		src.VideoFormat = mrtp.EncodedVideo{Codec: codec}
		f, err := os.Create(*ivf)
		if err != nil {
			return err
		}
		sink = mediafile.NewIVFSink(f)
	}
	g := pipeline.NewGraph()
	if err := g.Connect(src, sink); err != nil {
		return err
	}
	g.Terminal(src)
	return errors.Join(g.Run(ctx), g.Close())
}

type discard struct{}

func (discard) Negotiate(mrtp.Format) error { return nil }
func (discard) EndOfStream() error          { return nil }
func (discard) Close() error                { return nil }
func (discard) Write(p mrtp.Packet[mrtp.EncodedFrame]) error {
	p.Release()
	return nil
}
