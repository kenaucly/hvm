package agent

import (
	"io"
	"log/slog"
	"os"
	"testing"
	"time"
)

// SetTimings replaces requestTimeout and killDelay until t ends.
func SetTimings(t testing.TB, request, kill time.Duration) {
	oldRequest, oldKill := requestTimeout, killDelay
	requestTimeout, killDelay = request, kill
	t.Cleanup(func() { requestTimeout, killDelay = oldRequest, oldKill })
}

// NewLabelMounter returns a LabelMounter using resolve, mountinfo and mount
// in place of the real ones.
func NewLabelMounter(resolve func(label string) (string, error), mountinfo func() (io.ReadCloser, error), mount func(dev, path string) error) LabelMounter {
	return LabelMounter{resolve: resolve, mountinfo: mountinfo, mount: mount}
}

// NewRunSecrets returns a RunSecrets under root using isTmpfs, lookup,
// chown and log in place of the real ones; nil keeps the real one.
func NewRunSecrets(root string, isTmpfs func(dir string) (bool, error), lookup func(user string) (uid, gid int, home string, err error), chown func(f *os.File, uid, gid int) error, log *slog.Logger) RunSecrets {
	return RunSecrets{Root: root, isTmpfs: isTmpfs, lookup: lookup, chown: chown, log: log}
}

// ErrUnknownUser is what the lookup of RunSecrets wraps for a user the
// guest does not have.
var ErrUnknownUser = errUnknownUser

// StatfsTmpfs is the real isTmpfs of RunSecrets.
var StatfsTmpfs = statfsTmpfs

// OpenPty is the pty opener of ExecRunner.
var OpenPty = openPty

// NewFSFreezer returns an FSFreezer using sync, ioctl, now, settime and log
// in place of the real ones; nil keeps the real one.
func NewFSFreezer(sync func(), ioctl func(path string, req uint) error, now func() int64, settime func(ns int64) error, log *slog.Logger) FSFreezer {
	return FSFreezer{sync: sync, ioctl: ioctl, now: now, settime: settime, log: log}
}

// NewOSIdentifier returns an OSIdentifier over root using kernelHostname
// and sethostname in place of the real ones.
func NewOSIdentifier(root string, kernelHostname func() (string, error), sethostname func(name string) error) *OSIdentifier {
	return &OSIdentifier{root: root, kernelHostname: kernelHostname, sethostname: sethostname}
}
