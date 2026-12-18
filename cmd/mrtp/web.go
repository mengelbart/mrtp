package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"time"
)

//go:embed web
var webFiles embed.FS

// runWebPage serves the browser test page and the viewer page of the WebRTC
// relay.
func runWebPage(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("webpage", flag.ExitOnError)
	addr := fs.String("addr", "localhost:8081", "HTTP address of the test page")
	relayURL := fs.String("relay", "ws://localhost:8080/ws", "signaling WebSocket URL of the relay the page connects to by default")
	certFile := fs.String("cert", "", "TLS certificate file, serves HTTPS if set together with -key")
	keyFile := fs.String("key", "", "TLS key file")
	_ = fs.Parse(args)

	if (*certFile == "") != (*keyFile == "") {
		return errors.New("-cert and -key must be set together")
	}
	l, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	scheme := "http"
	if *certFile != "" {
		scheme = "https"
	}
	hs := &http.Server{Handler: webPageHandler(*relayURL), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		_ = hs.Close()
	}()
	slog.Info("test page listening", "url", scheme+"://"+*addr+"/", "relay", *relayURL,
		"hint", "start the relay with -webrtc-origins "+scheme+"://"+*addr)
	if *certFile != "" {
		err = hs.ServeTLS(l, *certFile, *keyFile)
	} else {
		err = hs.Serve(l)
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// webPageHandler serves the embedded pages and their config.json naming the
// default relay.
func webPageHandler(relayURL string) http.Handler {
	sub, _ := fs.Sub(webFiles, "web")
	cfg, _ := json.Marshal(struct {
		Relay string `json:"relay"`
	}{relayURL})
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServerFS(sub))
	mux.HandleFunc("/config.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(cfg)
	})
	return mux
}
