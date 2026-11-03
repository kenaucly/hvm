// Command hvm-agent is the HVM guest agent. It runs inside every workspace
// VM, listens on AF_VSOCK port wire.Port on any CID and serves each
// connection as one exec, connect, setup, freeze or thaw session. An exec
// session runs the requested command as the requested user and streams its
// input, output and exit code over the wire protocol; a connect session
// relays raw bytes to a TCP port on the guest's loopback; a setup session
// applies the workspace's identity and mounts data disks by filesystem
// label; a freeze session syncs and freezes the data filesystems before a
// snapshot and a thaw session thaws them.
// SIGTERM closes the listener and ends the running sessions.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/kenaucly/hvm/agent"
	"github.com/kenaucly/hvm/agent/wire"
	"golang.org/x/sys/unix"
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

	// One Identifier applies the identity at Setup and names the workspace
	// in exec sessions and in the environment's expansion, so
	// HVM_WORKSPACE follows a rename.
	idf := &agent.OSIdentifier{}
	slog.Info("listening", "port", wire.Port, "version", version)
	return serve(ctx, l, agent.ExecRunner{Identity: idf}, agent.LabelMounter{}, agent.RunSecrets{}, agent.FSFreezer{}, idf, &agent.OSEnvironment{Identity: idf}, slog.Default())
}

// acceptor is what serve takes connections from: the vsock listener, or a
// scripted one in tests.
type acceptor interface {
	Accept() (*os.File, error)
	Close() error
}

// acceptRetryDelay is the pause after an Accept that failed for want of a
// descriptor (EMFILE, ENFILE).
var acceptRetryDelay = 100 * time.Millisecond

// serve accepts connections on l and serves each as one session with r,
// mnt, sw, fz, idf and env until ctx ends or Accept fails for a reason
// other than running out of descriptors, which is logged and retried after
// acceptRetryDelay. It closes l, waits for every session, and returns nil
// when ctx ended it, else the Accept error.
func serve(ctx context.Context, l acceptor, r agent.Runner, mnt agent.Mounter, sw agent.SecretWriter, fz agent.Freezer, idf agent.Identifier, env agent.Environment, log *slog.Logger) error {
	ctx, cancel := context.WithCancel(ctx)
	// Ending ctx ends every session; closing the listener ends the accept
	// loop.
	context.AfterFunc(ctx, func() { l.Close() })

	// Cancelling ctx ends every session after it has terminated its
	// command; serve waits for them so the agent does not exit first.
	var sessions sync.WaitGroup
	for {
		f, err := l.Accept()
		if errors.Is(err, unix.EMFILE) || errors.Is(err, unix.ENFILE) {
			// Out of descriptors: the queued connection stays queued, and
			// a session ending frees one, so pause and try again.
			log.Warn("accept", "err", err)
			time.Sleep(acceptRetryDelay)
			continue
		}
		if err != nil {
			stopping := ctx.Err() != nil && errors.Is(err, os.ErrClosed)
			cancel()
			l.Close()
			sessions.Wait()
			if stopping {
				log.Info("stopped")
				return nil
			}
			return err
		}
		sessions.Add(1)
		go func() {
			defer sessions.Done()
			err := agent.Serve(ctx, f, r, mnt, sw, fz, idf, env, version)
			switch {
			case err == nil:
			case ctx.Err() != nil, errors.Is(err, net.ErrClosed), errors.Is(err, os.ErrClosed):
				// The agent is stopping or the connection is gone: one
				// warning per open session would only be noise.
				log.Debug("session", "err", err)
			default:
				log.Warn("session", "err", err)
			}
		}()
	}
}
