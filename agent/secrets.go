package agent

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/internal/sshkey"
	"golang.org/x/sys/unix"
)

// secretsRoot is where RunSecrets writes by default, and defaultEnvFile the
// env file under it that ExecRunner reads back. /run is a tmpfs under
// systemd, so a secret never reaches the root disk. recordFile is where
// RunSecrets records the copies it wrote at the secrets' paths by default:
// on the root disk, so that a copy dropped while the workspace is stopped,
// or in a snapshot it was cloned from, is still known at the next Setup.
const (
	secretsRoot    = "/run/hvm"
	defaultEnvFile = secretsRoot + "/env"
	recordFile     = "/var/lib/hvm/paths"
)

// errNotTmpfs is WriteSecrets' answer when Root's parent is not a tmpfs.
var errNotTmpfs = errors.New("/run is not a tmpfs")

// errUnknownUser is what lookupIDs wraps for a name the guest does not have.
var errUnknownUser = errors.New("unknown user")

// packageKeys is the keyring of every RunSecrets whose Keys is nil, made
// once by packageKeysOnce under the Root of the first set that holds a key.
// Both are only touched under setupMu.
var (
	packageKeysOnce sync.Once
	packageKeys     *Keyring
)

// SecretWriter writes a Setup's secret set for a user.
type SecretWriter interface {
	// WriteSecrets makes the secret files match secrets exactly, the env
	// file hold the exported ones, each secret with a path have its copy
	// there and the ssh agent serve the keys among them; user "" is root.
	// Errors read "/run is not a tmpfs", "user dev: unknown user",
	// "secret K: not an openssh private key",
	// "secret K: key has a passphrase; give it as passphrase beside the
	// source, or decrypt a copy with ssh-keygen -p",
	// "secret npmrc: write: <os error>",
	// "secret k: owner alice: unknown user",
	// "secret k: path /run/hvm/x is inside /run/hvm" or
	// "ssh agent: <error>".
	WriteSecrets(user string, secrets []wire.Secret) error
}

// RunSecrets is the real SecretWriter under Root, default /run/hvm. Its zero
// value is the real one; the unexported fields replace parts of it in tests.
type RunSecrets struct {
	// Root is the directory holding secrets/ and env; "" means /run/hvm.
	Root string
	// Record is the file listing the copies written at the secrets'
	// paths; "" means /var/lib/hvm/paths.
	Record string
	// Keys is the ssh agent that serves the keys among the secrets; nil
	// means one keyring for the package, made under Root/ssh at the first
	// set that holds a key.
	Keys *Keyring
	// isTmpfs reports whether dir is on a tmpfs; nil means statfs.
	isTmpfs func(dir string) (bool, error)
	// lookup resolves a user to its uid, gid and home directory, wrapping
	// errUnknownUser for a user the guest does not have; nil means the
	// guest's passwd file through lookupIDs.
	lookup func(user string) (uid, gid int, home string, err error)
	// chown sets the owner of an open file or directory; nil means
	// f.Chown.
	chown func(f *os.File, uid, gid int) error
	// unlink removes a copy an earlier Setup wrote; nil means unix.Unlink.
	unlink func(path string) error
	// log takes the lines about recorded copies left in place; nil means
	// slog.Default().
	log *slog.Logger
}

// WriteSecrets checks that Root's parent is a tmpfs before anything else,
// then that every name is valid, that every secret flagged SSHKey parses
// through sshkey.ParsePrivate, else "secret K: not an openssh private key"
// or "secret K: key has a passphrase; ...", that user exists and that every
// copy's path and owner resolve, so a refused set writes nothing. It makes
// Root 0755, Root/secrets 0700 owned by user and one 0400 file per secret in
// it, owned by user, each replaced by rename so a rotated value is never
// missing or half-written. Regular files in Root/secrets the set does not
// name are removed; directories and symlinks are left alone. The exported
// secrets go to Root/env, one EnvLine each, owned by root with user's group
// and mode 0440: user reads and sources it but cannot change it, since root
// login shells source it and every exec, root's included, takes its
// variables. When the set holds a key, Root/env also exports SSH_AUTH_SOCK
// as the socket of Keys, after the secrets' lines, even with no exported
// secret. With neither, Root/env is removed. An empty set creates and chowns
// no directory; it only removes Root/env and sweeps Root/secrets when an
// earlier set left it. The copies at the secrets' paths follow, as
// placeCopies writes them, and last Keys loads the set's keys, each under
// its secret's name, with its socket owned by user; with none it removes the
// socket. A nil Keys is the package's keyring under Root/ssh, made at the
// first set that holds a key; until then a set without one touches no
// keyring. A failure partway leaves a mixed set until the next Setup. It
// holds setupMu for its whole run.
func (s RunSecrets) WriteSecrets(user string, secrets []wire.Secret) error {
	setupMu.Lock()
	defer setupMu.Unlock()
	root, isTmpfs, lookup := s.Root, s.isTmpfs, s.lookup
	if root == "" {
		root = secretsRoot
	}
	root = filepath.Clean(root)
	record := s.Record
	if record == "" {
		record = recordFile
	}
	record = filepath.Clean(record)
	if isTmpfs == nil {
		isTmpfs = statfsTmpfs
	}
	if lookup == nil {
		lookup = lookupIDs
	}
	chown := s.chown
	if chown == nil {
		chown = (*os.File).Chown
	}
	log := s.log
	if log == nil {
		log = slog.Default()
	}
	unlink := s.unlink
	if unlink == nil {
		unlink = unix.Unlink
	}

	tmpfs, err := isTmpfs(filepath.Dir(root))
	if err != nil {
		return err
	}
	if !tmpfs {
		return errNotTmpfs
	}
	for _, sec := range secrets {
		if !validSecretName(sec.Name) {
			return fmt.Errorf("secret %q: not a valid name", sec.Name)
		}
	}
	var loaded []LoadedKey
	for _, sec := range secrets {
		if !sec.SSHKey {
			continue
		}
		key, err := sshkey.ParsePrivate(sec.Value)
		if err != nil {
			return fmt.Errorf("secret %s: %w", sec.Name, err)
		}
		loaded = append(loaded, LoadedKey{Name: sec.Name, Key: key})
	}
	keys := s.Keys
	if keys == nil {
		if len(loaded) > 0 {
			packageKeysOnce.Do(func() { packageKeys = &Keyring{Dir: filepath.Join(root, "ssh")} })
		}
		keys = packageKeys
	}
	uid, gid, home, err := lookup(user)
	if err != nil {
		return err
	}
	targets, err := resolveTargets(root, user, account{uid, gid, home}, secrets, lookup)
	if err != nil {
		return err
	}

	dir := filepath.Join(root, "secrets")
	if len(secrets) > 0 {
		if err := makeDir(root, 0o755); err != nil {
			return fmt.Errorf("secrets: %w", err)
		}
		if err := makeDir(dir, 0o700); err != nil {
			return fmt.Errorf("secrets: %w", err)
		}
		if err := chownPath(dir, func(f *os.File) error { return chown(f, uid, gid) }); err != nil {
			return fmt.Errorf("secrets: %w", err)
		}
	}

	keep := make(map[string]bool, len(secrets))
	var env strings.Builder
	for _, sec := range secrets {
		if err := replaceFile(dir, sec.Name, sec.Value, 0o400, func(f *os.File) error { return chown(f, uid, gid) }); err != nil {
			return fmt.Errorf("secret %s: write: %w", sec.Name, err)
		}
		keep[sec.Name] = true
		if sec.Export {
			env.WriteString(EnvLine(sec.Name, sec.Value))
		}
	}
	if len(loaded) > 0 {
		env.WriteString(EnvLine("SSH_AUTH_SOCK", []byte(keys.Socket())))
	}

	if env.Len() > 0 {
		if err := replaceFile(root, "env", []byte(env.String()), 0o440, func(f *os.File) error { return chown(f, 0, gid) }); err != nil {
			return fmt.Errorf("secrets env: write: %w", err)
		}
	} else if err := os.Remove(filepath.Join(root, "env")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("secrets env: %w", err)
	}

	if err := sweepSecrets(dir, keep); err != nil {
		return err
	}
	if err := placeCopies(record, secrets, targets, chown, unlink, log); err != nil {
		return err
	}
	if keys == nil {
		return nil
	}
	return keys.Load(loaded, uid, gid)
}

// sweepSecrets removes the regular files in dir, Root/secrets, that keep
// does not name. A missing dir is fine when keep is empty.
func sweepSecrets(dir string, keep map[string]bool) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) && len(keep) == 0 {
		return nil
	}
	if err != nil {
		return fmt.Errorf("secrets: %w", err)
	}
	for _, e := range entries {
		if keep[e.Name()] || !e.Type().IsRegular() {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("secrets: %w", err)
		}
	}
	return nil
}

// account is a guest user as a secret's copy needs it.
type account struct {
	uid, gid int
	home     string
}

// target is where a secret's copy goes: its absolute path and its owner.
// A zero path means the secret has no copy.
type target struct {
	path  string
	owner account
}

// resolveTargets returns the target of each secret, in order: the owner,
// user's account def when Owner is empty, else Owner's through lookup, and
// the path, ~/ replaced by the owner's home and cleaned. An unknown owner
// is "secret k: owner alice: unknown user", a path at or under root
// "secret k: path /run/hvm/secrets/x is inside /run/hvm". The CLI has
// checked every other rule of a path; the agent also refuses one that
// does not come out absolute, as from a home that is not, and one with a
// newline, which would split the record placeCopies keeps.
func resolveTargets(root, user string, def account, secrets []wire.Secret, lookup func(string) (int, int, string, error)) ([]target, error) {
	owners := map[string]account{user: def}
	targets := make([]target, len(secrets))
	for i, sec := range secrets {
		if sec.Path == "" {
			continue
		}
		name := sec.Owner
		if name == "" {
			name = user
		}
		owner, ok := owners[name]
		if !ok {
			uid, gid, home, err := lookup(name)
			if errors.Is(err, errUnknownUser) {
				return nil, fmt.Errorf("secret %s: owner %s: unknown user", sec.Name, name)
			}
			if err != nil {
				// The error names the user already: "user alice: uid ...".
				return nil, fmt.Errorf("secret %s: %w", sec.Name, err)
			}
			owner = account{uid, gid, home}
			owners[name] = owner
		}
		path := sec.Path
		if rest, ok := strings.CutPrefix(path, "~/"); ok {
			path = filepath.Join(owner.home, rest)
		}
		path = filepath.Clean(path)
		if strings.Contains(path, "\n") {
			return nil, fmt.Errorf("secret %s: path %q contains a newline", sec.Name, path)
		}
		if !filepath.IsAbs(path) {
			return nil, fmt.Errorf("secret %s: path %s is not absolute", sec.Name, path)
		}
		if path == root || strings.HasPrefix(path, root+string(filepath.Separator)) {
			return nil, fmt.Errorf("secret %s: path %s is inside %s", sec.Name, path, root)
		}
		targets[i] = target{path: path, owner: owner}
	}
	return targets, nil
}

// placeCopies makes the copies match targets, the resolved target of each
// of secrets. It reads the file record, the copies earlier Setups wrote,
// and removes each one targets no longer names while Lstat still finds a
// regular file there, through unlink; one that is now something else, or
// gone, or that cannot be removed is logged and left. Dropped copies go
// first, so a path that moves from one secret to another keeps the new
// copy. It then writes each copy: its missing parent directories made 0700
// and owned by its owner, then the file replaced by rename with Mode, or
// 0600 when Mode is 0, and the same owner, stopping at the first failure.
// Whether the copies all succeed or one fails, it last rewrites the record
// with writeRecord as the copies this run wrote, the recorded ones still
// wanted and then the dropped ones it could not remove, so that the next
// Setup tries those again, and the record never names a path no Setup
// wrote. A record that cannot be written after a failed copy is logged,
// and the copy's error returned.
func placeCopies(record string, secrets []wire.Secret, targets []target, chown func(f *os.File, uid, gid int) error, unlink func(path string) error, log *slog.Logger) error {
	want := map[string]bool{}
	var paths []string
	for _, tg := range targets {
		if tg.path != "" && !want[tg.path] {
			want[tg.path] = true
			paths = append(paths, tg.path)
		}
	}

	recorded, err := readPaths(record)
	if err != nil {
		return fmt.Errorf("secrets record: %w", err)
	}
	kept := map[string]bool{}
	var retry []string
	for _, p := range recorded {
		switch {
		case want[p]:
			kept[p] = true
		case !removeCopy(p, unlink, log):
			retry = append(retry, p)
		}
	}

	written := map[string]bool{}
	err = writeCopies(secrets, targets, chown, written)
	var list []string
	for _, p := range paths {
		if written[p] || kept[p] {
			list = append(list, p)
		}
	}
	list = append(list, retry...)
	if rerr := writeRecord(record, list, chown); rerr != nil {
		if err != nil {
			log.Warn("secret copies not recorded", "path", record, "err", rerr)
			return err
		}
		return rerr
	}
	return err
}

// writeCopies writes the copy of each secret that has a target, in order,
// adding each path it wrote to written, and stops at the first failure.
func writeCopies(secrets []wire.Secret, targets []target, chown func(f *os.File, uid, gid int) error, written map[string]bool) error {
	for i, sec := range secrets {
		tg := targets[i]
		if tg.path == "" {
			continue
		}
		own := func(f *os.File) error { return chown(f, tg.owner.uid, tg.owner.gid) }
		dir := filepath.Dir(tg.path)
		if err := makeParents(dir, own); err != nil {
			return fmt.Errorf("secret %s: write: %w", sec.Name, stepError(err))
		}
		mode := os.FileMode(sec.Mode) & fs.ModePerm
		if mode == 0 {
			mode = 0o600
		}
		if err := replaceFile(dir, filepath.Base(tg.path), sec.Value, mode, own); err != nil {
			return fmt.Errorf("secret %s: write: %w", sec.Name, err)
		}
		written[tg.path] = true
	}
	return nil
}

// writeRecord replaces the file record with paths, one per line, mode 0600
// owned by root, its missing directories made 0700 owned by root; with no
// paths it removes record.
func writeRecord(record string, paths []string, chown func(f *os.File, uid, gid int) error) error {
	if len(paths) == 0 {
		if err := os.Remove(record); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("secrets record: %w", stepError(err))
		}
		return nil
	}
	root := func(f *os.File) error { return chown(f, 0, 0) }
	dir := filepath.Dir(record)
	if err := makeParents(dir, root); err != nil {
		return fmt.Errorf("secrets record: %w", stepError(err))
	}
	list := []byte(strings.Join(paths, "\n") + "\n")
	if err := replaceFile(dir, filepath.Base(record), list, 0o600, root); err != nil {
		return fmt.Errorf("secrets record: write: %w", err)
	}
	return nil
}

// readPaths returns the absolute paths listed in the file at path, one per
// line; a missing file lists none. A line that is not an absolute clean
// path is skipped, so that no removal ever goes by a relative one.
func readPaths(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		if filepath.IsAbs(line) && filepath.Clean(line) == line {
			out = append(out, line)
		}
	}
	return out, nil
}

// removeCopy unlinks path, a copy an earlier Setup wrote, when Lstat finds
// a regular file there, and logs why it left it otherwise. Unlink, unlike
// os.Remove, never removes a directory that took the file's place. It
// reports whether the copy is done with: true when it is removed, gone, no
// longer a regular file or unreachable, Lstat failing with ENOENT, ENOTDIR
// or ELOOP; false when the unlink or Lstat failed for another reason, so
// the copy may still be there.
func removeCopy(path string, unlink func(path string) error, log *slog.Logger) bool {
	fi, err := os.Lstat(path)
	switch {
	case err != nil:
		log.Info("secret copy left in place", "path", path, "err", stepError(err))
		return errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP)
	case !fi.Mode().IsRegular():
		log.Info("secret copy left in place", "path", path, "reason", "not a regular file")
	default:
		if err := unlink(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Warn("secret copy not removed", "path", path, "err", err)
			return false
		}
	}
	return true
}

// makeParents creates each missing directory of dir, top down, with mode
// 0700 and the owner own sets on it. A directory that exists, a symlink to
// one included, is left as it is, whatever its mode and owner.
func makeParents(dir string, own func(f *os.File) error) error {
	var missing []string
	for d := dir; ; d = filepath.Dir(d) {
		_, err := os.Stat(d)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		missing = append(missing, d)
		if filepath.Dir(d) == d {
			break
		}
	}
	for i := len(missing) - 1; i >= 0; i-- {
		d := missing[i]
		if err := os.Mkdir(d, 0o700); err != nil {
			if errors.Is(err, fs.ErrExist) {
				continue
			}
			return err
		}
		if err := os.Chmod(d, 0o700); err != nil {
			return err
		}
		if err := chownPath(d, own); err != nil {
			return err
		}
	}
	return nil
}

// makeDir creates dir with its parents and sets its mode to perm, which
// MkdirAll alone leaves to the umask and does not apply to an existing dir.
func makeDir(dir string, perm os.FileMode) error {
	if err := os.MkdirAll(dir, perm); err != nil {
		return err
	}
	return os.Chmod(dir, perm)
}

// chownPath opens path, a directory, and sets its owner through chown.
func chownPath(path string, chown func(f *os.File) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return chown(f)
}

// replaceFile writes data to dir/name with mode perm and the owner chown
// sets on the open file, through a temporary file in dir, flushed with
// fsync and renamed over it, so that a copy on a disk is never found empty
// after a crash. The rename replaces a symlink at dir/name, never follows it.
// An error leaves no temporary file behind and names the failed step
// without the temporary path, as in "no space left on device" or
// "chown: operation not permitted".
func replaceFile(dir, name string, data []byte, perm os.FileMode, chown func(f *os.File) error) (err error) {
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return stepError(err)
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return stepError(err)
	}
	if err := f.Chmod(perm); err != nil {
		return stepError(err)
	}
	if err := chown(f); err != nil {
		return stepError(err)
	}
	if err := f.Sync(); err != nil {
		return stepError(err)
	}
	if err := f.Close(); err != nil {
		return stepError(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		return stepError(err)
	}
	return nil
}

// stepError drops the path from an os error: the bare errno for a failed
// write, "<op>: <errno>" for any other step.
func stepError(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		if pe.Op == "write" {
			return pe.Err
		}
		return fmt.Errorf("%s: %w", pe.Op, pe.Err)
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return fmt.Errorf("%s: %w", le.Op, le.Err)
	}
	return err
}

// statfsTmpfs reports whether dir is on a tmpfs.
func statfsTmpfs(dir string) (bool, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return false, fmt.Errorf("statfs %s: %w", dir, err)
	}
	return st.Type == unix.TMPFS_MAGIC, nil
}

// lookupIDs resolves name through lookupUser to its numeric uid and gid and
// its home directory; a name that does not resolve is
// "user dev: unknown user", wrapping errUnknownUser.
func lookupIDs(name string) (uid, gid int, home string, err error) {
	u, err := lookupUser(name)
	if err != nil {
		if name == "" {
			return 0, 0, "", err
		}
		return 0, 0, "", fmt.Errorf("user %s: %w", name, errUnknownUser)
	}
	if uid, err = strconv.Atoi(u.Uid); err != nil {
		return 0, 0, "", fmt.Errorf("user %s: uid %q: %w", u.Username, u.Uid, err)
	}
	if gid, err = strconv.Atoi(u.Gid); err != nil {
		return 0, 0, "", fmt.Errorf("user %s: gid %q: %w", u.Username, u.Gid, err)
	}
	return uid, gid, u.HomeDir, nil
}

// validSecretName reports whether name is letters, digits and _, not
// starting with a digit: a valid file name and shell variable name.
func validSecretName(name string) bool {
	if name == "" {
		return false
	}
	for i, c := range name {
		switch {
		case c == '_', c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// EnvLine returns the env file line exporting name with value, each single
// quote in value closing the quoted string, escaped and reopening it:
//
//	export NAME='it'\''s'
func EnvLine(name string, value []byte) string {
	return "export " + name + "='" + strings.ReplaceAll(string(value), "'", `'\''`) + "'\n"
}

// maxEnvFile is the largest env file ParseEnvFile reads.
const maxEnvFile = 2 << 20

// ParseEnvFile returns the variables of an env file written by EnvLine.
// An entry it cannot parse is skipped up to the next line starting with
// "export " and its line number is added to bad; an unterminated value
// ends the parse. err is a read error or a file over 2 MiB.
//
// It returns NAME=VALUE strings, in order. An entry parses when it starts
// with "export NAME='", its value has a closing quote and that quote is
// followed by a newline or the end of the file. A line starting with
// "export " inside a value is part of the value: the parse looks for the
// next entry there only after an error.
func ParseEnvFile(r io.Reader) (vars []string, bad []int, err error) {
	b, err := io.ReadAll(io.LimitReader(r, maxEnvFile+1))
	if err != nil {
		return nil, nil, err
	}
	if len(b) > maxEnvFile {
		return nil, nil, errors.New("over 2 MiB")
	}
	rest := string(b)
	for line := 1; rest != ""; {
		v, n, ok := envEntry(rest)
		if ok {
			vars = append(vars, v)
		} else {
			bad = append(bad, line)
		}
		line += strings.Count(rest[:n], "\n")
		rest = rest[n:]
		if ok {
			continue
		}
		i := strings.Index(rest, "\nexport ")
		if i < 0 {
			break
		}
		line += strings.Count(rest[:i+1], "\n")
		rest = rest[i+1:]
	}
	return vars, bad, nil
}

// envEntry parses the entry at the start of s. It returns NAME=VALUE and the
// length of the entry with its newline, or, when the entry does not parse,
// ok false and how far it got: the whole of s for a value with no closing
// quote, so the parse ends there.
func envEntry(s string) (v string, n int, ok bool) {
	after, ok := strings.CutPrefix(s, "export ")
	eq := strings.Index(after, "='")
	if !ok || eq < 0 || !validSecretName(after[:eq]) {
		return "", 0, false
	}
	name := after[:eq]
	rest := after[eq+2:]
	var value strings.Builder
	for {
		i := strings.IndexByte(rest, '\'')
		if i < 0 {
			return "", len(s), false
		}
		value.WriteString(rest[:i])
		rest = rest[i+1:]
		if !strings.HasPrefix(rest, `\''`) {
			break
		}
		value.WriteByte('\'')
		rest = rest[3:]
	}
	if rest != "" && rest[0] != '\n' {
		return "", len(s) - len(rest), false
	}
	rest = strings.TrimPrefix(rest, "\n")
	return name + "=" + value.String(), len(s) - len(rest), true
}
