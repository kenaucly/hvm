package main

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/contexts"
	"github.com/kenaucly/hvm/internal/shellquote"
)

// sshDir is where hvm keeps ssh material: <ConfigDir>/ssh.
func sshDir(getenv func(string) string) (string, error) {
	dir, err := contexts.ConfigDir(getenv)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "ssh"), nil
}

// ensureIdentity returns <dir>/<endpoint>/id_ed25519, fetching the key with
// fetch when the file is missing and writing it 0600 in a 0700 directory; an
// existing file is never refreshed.
//
// The key is written to a temporary file, synced and hard-linked into
// place, so the file never holds a partial key and a caller that loses a
// race keeps the winner's key.
func ensureIdentity(dir, endpoint string, fetch func() (api.SSHKey, error)) (string, error) {
	path := filepath.Join(dir, endpoint, "id_ed25519")
	switch _, err := os.Lstat(path); {
	case err == nil:
		return path, nil
	case !errors.Is(err, fs.ErrNotExist):
		return "", err
	}
	key, err := fetch()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".id_ed25519.tmp*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(key.Private)
	if err == nil {
		err = f.Chmod(0o600)
	}
	if err == nil {
		err = f.Sync() // a crash after the link must not leave path empty
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Link(f.Name(), path)
	}
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	return path, nil
}

// writeKnownHost replaces the line for alias in <dir>/known_hosts (0600,
// written atomically through a temp file) with "<alias> <hostKey>\n", keeping
// every other line, and returns the file's path. Blank lines are dropped.
// An exclusive flock on <dir>/known_hosts.lock, left in place, is held
// around the read, rewrite and rename, so concurrent writers keep each
// other's lines.
func writeKnownHost(dir, alias, hostKey string) (string, error) {
	path := filepath.Join(dir, "known_hosts")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "known_hosts.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return "", err
	}
	defer lock.Close() // releases the lock
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return "", fmt.Errorf("lock %s: %w", lock.Name(), err)
	}
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	var b strings.Builder
	for _, line := range strings.Split(string(old), "\n") {
		if f := strings.Fields(line); len(f) > 0 && f[0] != alias {
			b.WriteString(line + "\n")
		}
	}
	b.WriteString(alias + " " + hostKey + "\n")
	tmp, err := os.CreateTemp(dir, ".known_hosts-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name()) // fails harmlessly once renamed
	_, err = tmp.WriteString(b.String())
	if err == nil {
		err = tmp.Chmod(0o600)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	return path, nil
}

// loginUser returns the user to log into ws as, override when set, else
// ws.DefaultUser. It refuses the values that would add lines to an ssh config
// stanza or to known_hosts: a user with whitespace or a control character,
// and a host key with a carriage return or a line feed.
func loginUser(ws api.Workspace, override string) (string, error) {
	user := cmp.Or(override, ws.DefaultUser)
	if !validUser(user) {
		if override == "" {
			return "", fmt.Errorf("workspace %s has an invalid default user %q", ws.Name, user)
		}
		return "", fmt.Errorf("invalid user %q", user)
	}
	if strings.ContainsAny(ws.HostKey, "\r\n") {
		return "", fmt.Errorf("workspace %s has an invalid host key", ws.Name)
	}
	return user, nil
}

// validUser reports whether user has neither whitespace nor a control
// character, which would add lines to an ssh config stanza.
func validUser(user string) bool {
	return !strings.ContainsFunc(user, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
}

// sshPath returns p for an ssh option value: every % doubled, and the
// whole value double-quoted when it contains a space.
func sshPath(p string) string {
	p = strings.ReplaceAll(p, "%", "%%")
	if strings.Contains(p, " ") {
		return `"` + p + `"`
	}
	return p
}

// proxyCommand returns the ProxyCommand for name: hvm's absolute path, then
// --context NAME or --socket PATH, --owner UID when ep.owner is set, and
// dial-guest NAME, joined with shellquote.Join, with every % then doubled
// since ssh expands % tokens in it.
func proxyCommand(hvm string, ep *endpoint, name string) string {
	args := []string{hvm}
	if ep.socket != "" {
		args = append(args, "--socket", ep.socket)
	} else {
		args = append(args, "--context", ep.name)
	}
	if ep.owner != "" {
		args = append(args, "--owner", ep.owner)
	}
	return strings.ReplaceAll(shellquote.Join(append(args, "dial-guest", name)), "%", "%%")
}

// sshArgs returns the ssh options for alias: -o ProxyCommand=..., -o
// HostKeyAlias=alias, -o UserKnownHostsFile=knownHosts, -o
// StrictHostKeyChecking=yes, -o IdentitiesOnly=yes, -o
// IdentityFile=identity, -o ForwardAgent=yes, -l user, in that order, the
// two paths through sshPath. The identity is an option rather than -i, which
// ssh takes unquoted yet still expands % tokens in, so no escape fits it.
// The agent is forwarded by default; a -a after the options turns it off.
func sshArgs(proxy, alias, knownHosts, identity, user string) []string {
	return []string{
		"-o", "ProxyCommand=" + proxy,
		"-o", "HostKeyAlias=" + alias,
		"-o", "UserKnownHostsFile=" + sshPath(knownHosts),
		"-o", "StrictHostKeyChecking=yes",
		"-o", "IdentitiesOnly=yes",
		"-o", "IdentityFile=" + sshPath(identity),
		"-o", "ForwardAgent=yes",
		"-l", user,
	}
}

// stanza returns the ~/.ssh/config block: "Host alias\n" then eight
// four-space-indented lines (User, ProxyCommand, HostKeyAlias,
// UserKnownHostsFile, StrictHostKeyChecking, IdentitiesOnly, IdentityFile,
// ForwardAgent), newline-terminated, the two paths through sshPath.
func stanza(proxy, alias, knownHosts, identity, user string) string {
	return "Host " + alias + "\n" +
		"    User " + user + "\n" +
		"    ProxyCommand " + proxy + "\n" +
		"    HostKeyAlias " + alias + "\n" +
		"    UserKnownHostsFile " + sshPath(knownHosts) + "\n" +
		"    StrictHostKeyChecking yes\n" +
		"    IdentitiesOnly yes\n" +
		"    IdentityFile " + sshPath(identity) + "\n" +
		"    ForwardAgent yes\n"
}
