// Command hvm-agent is the HVM guest agent. It runs inside every workspace
// VM, listens on AF_VSOCK port wire.Port on any CID and serves each
// connection as one exec session: it runs the requested command as the
// requested user and streams its input, output and exit code over the wire
// protocol. SIGTERM closes the listener and ends the running sessions.
package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/kenaucly/hvm/agent"
	"github.com/kenaucly/hvm/agent/wire"
)

// version is hvm-agent's version, set at link time with -X main.version=.
var version = "dev"

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	if err := run(); err != nil {
		slog.Error("hvm-agent", "err", err)
		os.Exit(1)
	}
}

// run serves sessions until SIGTERM or SIGINT. An error means the agent
// could not listen or stopped accepting for another reason; systemd restarts
// it.
func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	fd, err := listenVsock(wire.Port)
	if err != nil {
		return err
	}
	l, err := newListener(fd)
	if err != nil {
		return err
	}
	// The signal cancels ctx, which ends every session; closing the listener
	// ends the accept loop.
	context.AfterFunc(ctx, func() { l.Close() })

	hostname, err := os.Hostname()
	if err != nil {
		slog.Warn("hostname", "err", err)
	}
	runner := agent.ExecRunner{Hostname: hostname}
	slog.Info("listening", "port", wire.Port, "version", version)

	// Cancelling ctx ends every session after it has terminated its
	// command; run waits for them so the agent does not exit first.
	var sessions sync.WaitGroup
	for {
		f, err := l.Accept()
		if err != nil {
			stopping := ctx.Err() != nil && errors.Is(err, os.ErrClosed)
			stop()
			l.Close()
			sessions.Wait()
			if stopping {
				slog.Info("stopped")
				return nil
			}
			return err
		}
		sessions.Add(1)
		go func() {
			defer sessions.Done()
			if err := agent.Serve(ctx, f, runner, version); err != nil {
				slog.Warn("session", "err", err)
			}
		}()
	}
}
