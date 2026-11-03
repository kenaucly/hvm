package agent

import (
	"io"
	"log/slog"
	"os"
	"os/user"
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

// NewRunSecrets returns a RunSecrets under root with its record of copies
// at record, using isTmpfs, lookup, chown and log in place of the real
// ones and keys as its Keys; nil keeps the real one. An empty record
// panics: a test must never reach the default, which on the host is
// hvmd's own data directory. A test must never pass a flagged key with nil
// keys either: the package keyring's directory is fixed by the first root
// it sees and would then point into one test's temporary directory for the
// whole test binary.
func NewRunSecrets(root, record string, isTmpfs func(dir string) (bool, error), lookup func(user string) (uid, gid int, home string, err error), chown func(f *os.File, uid, gid int) error, log *slog.Logger, keys *Keyring) RunSecrets {
	if record == "" {
		panic("NewRunSecrets: empty record")
	}
	return RunSecrets{Root: root, Record: record, Keys: keys, isTmpfs: isTmpfs, lookup: lookup, chown: chown, log: log}
}

// WithUnlink returns s using unlink in place of unix.Unlink to remove a
// dropped copy.
func WithUnlink(s RunSecrets, unlink func(path string) error) RunSecrets {
	s.unlink = unlink
	return s
}

// RecordFile is the default Record of RunSecrets.
const RecordFile = recordFile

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

// NewKeyring returns a Keyring over dir using chown in place of the real
// one; nil keeps the real one.
func NewKeyring(dir string, chown func(path string, uid, gid int) error) *Keyring {
	return &Keyring{Dir: dir, chown: chown}
}

// WithKeyringLog makes k log through log in place of slog.Default() and
// returns it.
func WithKeyringLog(k *Keyring, log *slog.Logger) *Keyring {
	k.log = log
	return k
}

// NewOSEnvironment returns an OSEnvironment over root naming the workspace
// through idf, using lookup in place of the real user lookup; nil keeps the
// real one.
func NewOSEnvironment(root string, idf Identifier, lookup func(name string) (*user.User, error)) *OSEnvironment {
	return &OSEnvironment{Identity: idf, root: root, lookup: lookup}
}

// WithEnvironmentLog makes e log through log in place of slog.Default() and
// returns it.
func WithEnvironmentLog(e *OSEnvironment, log *slog.Logger) *OSEnvironment {
	e.log = log
	return e
}
