package main

import (
	"context"
	"flag"
	"log/slog"
	"time"

	"github.com/mengelbart/mrtp/v2/moq"
	"github.com/mengelbart/mrtp/v2/relay"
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
	var qf quicFlags
	qf.register(fs, false)
	_ = fs.Parse(args)

	tlsConf, err := serverTLS(*certFile, *keyFile)
	if err != nil {
		return err
	}
	r := relay.New(relay.Config{IdleTimeout: *idle})
	defer func() { _ = r.Close() }()
	srv, err := moq.NewServer(moq.ServerConfig{
		Relay:  r,
		Cache:  moq.CacheConfig{MaxGroups: *cacheGroups},
		Egress: moq.EgressConfig{MaxDelay: *maxDelay},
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
	return srv.Serve(ctx, l)
}
