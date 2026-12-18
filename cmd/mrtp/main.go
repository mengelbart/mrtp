// Command mrtp runs the v2 media relay and its research clients.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
)

type command struct {
	help string
	run  func(ctx context.Context, args []string) error
}

var commands = map[string]command{
	"relay":   {"run the MoQ and WebRTC relay", runRelay},
	"moq-pub": {"publish a fake, IVF or webcam track to a MoQ relay", runMoQPub},
	"moq-sub": {"subscribe to a track at a MoQ relay", runMoQSub},
	"webpage": {"serve the browser test page of the WebRTC relay", runWebPage},
}

func usage() {
	fmt.Fprintf(os.Stderr, "Usage: %v [-v] <command> [command flags]\n\nCommands:\n", os.Args[0])
	names := make([]string, 0, len(commands))
	for name := range commands {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		fmt.Fprintf(os.Stderr, "  %-10s %v\n", name, commands[name].help)
	}
}

func main() {
	verbose := flag.Bool("v", false, "log debug messages")
	flag.Usage = usage
	flag.Parse()
	if *verbose {
		slog.SetLogLoggerLevel(slog.LevelDebug)
	}
	cmd, ok := commands[flag.Arg(0)]
	if !ok {
		usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := cmd.run(ctx, flag.Args()[1:]); err != nil && ctx.Err() == nil {
		fmt.Fprintf(os.Stderr, "%v: %v\n", flag.Arg(0), err)
		os.Exit(1)
	}
}

// splitNamespace parses a namespace flag of "/"-separated tuple elements.
func splitNamespace(s string) []string {
	return strings.Split(strings.Trim(s, "/"), "/")
}
