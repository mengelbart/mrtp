package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/mengelbart/cca"
	"github.com/mengelbart/cca/registry"
	"github.com/mengelbart/cca/rtpcc"
	"github.com/mengelbart/mrtp"
	"github.com/mengelbart/mrtp/moq"
	"github.com/mengelbart/mrtp/pipeline"
	"github.com/mengelbart/mrtp/relay"
	"github.com/mengelbart/mrtp/webrtc"
	"github.com/mengelbart/rtc/transport"
	"github.com/quic-go/quic-go"
)

func runRelay(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("relay", flag.ExitOnError)
	addr := fs.String("addr", ":4443", "UDP address to listen on")
	certFile := fs.String("cert", "", "TLS certificate file, self-signed if empty")
	keyFile := fs.String("key", "", "TLS key file")
	maxDelay := fs.Duration("max-delay", 500*time.Millisecond, "delay budget of an object on egress, 0 disables dropping groups")
	cacheGroups := fs.Int("cache-groups", 2, "groups cached per track")
	idle := fs.Duration("idle-timeout", time.Minute, "end sessions without activity for this long, 0 disables it")
	autoSubscribe := fs.String("moq-auto-subscribe", "video", "comma-separated track names the relay subscribes to when a MoQ publisher announces a namespace, empty disables it")
	var qf quicFlags
	qf.register(fs, false)
	var wf webrtcFlags
	wf.register(fs)
	_ = fs.Parse(args)

	tlsConf, err := serverTLS(*certFile, *keyFile)
	if err != nil {
		return err
	}
	r := relay.New(relay.Config{IdleTimeout: *idle})
	defer func() { _ = r.Close() }()
	srv, err := moq.NewServer(moq.ServerConfig{
		Relay:         r,
		Cache:         pipeline.CacheConfig{MaxGroups: *cacheGroups},
		Egress:        moq.EgressConfig{MaxDelay: *maxDelay},
		AutoSubscribe: splitList(*autoSubscribe),
		PacingRate:    pacingRate,
	})
	if err != nil {
		return err
	}
	l, err := quic.ListenAddr(*addr, tlsConf, qf.config())
	if err != nil {
		return err
	}
	defer func() { _ = l.Close() }()
	slog.Info("relay listening", "addr", l.Addr(), "cc", qf.cc)

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if wf.http != "" {
		stop, err := wf.serve(ctx, r, pipeline.CacheConfig{MaxGroups: *cacheGroups}, srv.WaitFormat, cancel)
		if err != nil {
			return err
		}
		defer stop()
	}
	if err := srv.Serve(ctx, l); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return err
	}
	return nil
}

// webrtcFlags configure the relay's WebRTC server.
type webrtcFlags struct {
	http     string
	udp      string
	cc       string
	nat1to1  string
	origins  string
	loopback bool
	ecn      bool
}

func (f *webrtcFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.http, "webrtc-http", ":8080", "HTTP address of the WebRTC signaling WebSocket at /ws, empty disables WebRTC")
	fs.StringVar(&f.udp, "webrtc-udp", ":50000", "UDP address of the WebRTC connections")
	fs.StringVar(&f.cc, "webrtc-cc", "gcc", "congestion controller of WebRTC subscribers: "+strings.Join(registry.Names(), ", ")+" or none")
	fs.StringVar(&f.nat1to1, "webrtc-nat1to1", "", "comma-separated IPs advertised instead of the host candidate addresses")
	fs.StringVar(&f.origins, "webrtc-origins", "", "comma-separated web origins allowed besides the relay's own host, * allows any")
	fs.BoolVar(&f.loopback, "webrtc-loopback", false, "advertise loopback host candidates")
	fs.BoolVar(&f.ecn, "webrtc-ecn", false, "send ECN capable packets (ECT(0)) to congestion controlled WebRTC subscribers that report ECN with CCFB")
}

// serve starts the WebRTC server on r. A failure of the HTTP server cancels
// ctx. stop shuts the servers down.
func (f *webrtcFlags) serve(ctx context.Context, r *relay.Relay, cache pipeline.CacheConfig, format func(context.Context, relay.TrackName) (mrtp.EncodedVideo, error), cancel context.CancelCauseFunc) (stop func(), err error) {
	ctrl, err := newRTPController(f.cc)
	if err != nil {
		return nil, err
	}
	mux, err := transport.ListenMux(f.udp, transport.MuxConfig{})
	if err != nil {
		return nil, err
	}
	tcfg := transport.Config{Mux: mux, IncludeLoopback: f.loopback}
	for s := range strings.SplitSeq(f.nat1to1, ",") {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		a, err := netip.ParseAddr(s)
		if err != nil {
			_ = mux.Close()
			return nil, fmt.Errorf("webrtc-nat1to1: %w", err)
		}
		tcfg.PublicAddrs = append(tcfg.PublicAddrs, a)
	}
	var origins []string
	for s := range strings.SplitSeq(f.origins, ",") {
		if s = strings.TrimSpace(s); s != "" {
			origins = append(origins, s)
		}
	}
	ecn := transport.ECNNotECT
	if f.ecn {
		ecn = transport.ECNECT0
	}
	ws, err := webrtc.NewServer(webrtc.Config{
		Relay:       r,
		Transport:   tcfg,
		Controller:  ctrl,
		ECN:         ecn,
		Cache:       cache,
		FrameFormat: format,
		Origins:     origins,
	})
	if err != nil {
		_ = mux.Close()
		return nil, err
	}
	hm := http.NewServeMux()
	hm.Handle("/ws", ws)
	hs := &http.Server{Addr: f.http, Handler: hm}
	go func() {
		if err := hs.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			cancel(fmt.Errorf("webrtc http: %w", err))
		}
	}()
	slog.Info("webrtc listening", "http", f.http, "udp", mux.LocalAddr(), "cc", f.cc)
	return func() {
		_ = hs.Close()
		_ = mux.Close()
	}, nil
}

// newRTPController returns the constructor of a cca controller for RTP, nil
// for "none".
func newRTPController(name string) (rtpcc.NewControllerFunc, error) {
	if name == "none" {
		return nil, nil
	}
	if !slices.Contains(registry.Names(), name) {
		return nil, fmt.Errorf("unknown congestion controller %q", name)
	}
	return func(cfg cca.Config) cca.Controller {
		c, _ := registry.New(name, cfg)
		return c
	}, nil
}

// splitList splits a comma-separated list, ignoring empty elements.
func splitList(s string) []string {
	var out []string
	for e := range strings.SplitSeq(s, ",") {
		if e = strings.TrimSpace(e); e != "" {
			out = append(out, e)
		}
	}
	return out
}
