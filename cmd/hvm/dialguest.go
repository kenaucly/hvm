package main

import (
	"context"
	"io"
)

// sshPort is the guest port dial-guest connects to: the workspace's sshd.
const sshPort = 22

// dialGuest relays stdio to the sshd of the workspace NAME through the
// daemon's connect upgrade; it is hvm ssh's ProxyCommand. An error before the
// upgrade is returned as is; the relay ends with the stream, and ctx being
// done exits 130 silently.
func dialGuest(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	pos, err := parseArgs(newFlagSet("dial-guest", stderr), args, 1, stderr)
	if err != nil {
		return err
	}
	stream, err := ep.client.Connect(ctx, pos[0], sshPort)
	if err == nil {
		in, _ := stdinSource()
		err = relayStream(ctx, stream, in, stdout)
	}
	if ctx.Err() != nil {
		return &exitError{Code: 130} // interrupted
	}
	return err
}

// relayStream copies in to stream and stream to out, and returns nil when the
// stream-to-out copy ends, however it ends: the guest's side closes both
// directions, so there is no half-close to wait for. ctx being done closes
// stream, which ends the copy; stream is closed on return.
//
// It does not wait for the in-to-stream copier, which may be blocked reading
// in: once stream is closed, the copier's next write fails and it ends.
func relayStream(ctx context.Context, stream io.ReadWriteCloser, in io.Reader, out io.Writer) error {
	defer stream.Close()
	stop := context.AfterFunc(ctx, func() { stream.Close() })
	defer stop()
	go io.Copy(stream, in)
	io.Copy(out, stream)
	return nil
}
