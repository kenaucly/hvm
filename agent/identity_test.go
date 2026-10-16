package agent_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kenaucly/hvm/agent"
	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// identityFiles is every file storage.IdentityFiles renders, machine-id
// included.
var identityFiles = []string{"etc/hostname", "etc/hosts", "etc/resolv.conf", "etc/machine-id"}

// past is the mtime a test gives every identity file before an Apply, so a
// rewrite shows as a newer one.
var past = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// identityRoot returns a tree holding what Finalize wrote for workspace
// demo at index 0, with a machine-id systemd filled, every file dated past.
func identityRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, storage.Finalize(root, storage.GuestIdentity{Hostname: "demo", DNS: []string{"1.1.1.1"}}))
	machineID := filepath.Join(root, "etc", "machine-id")
	require.NoError(t, os.Chmod(machineID, 0o644))
	require.NoError(t, os.WriteFile(machineID, []byte("0123456789abcdef0123456789abcdef\n"), 0o644))
	for _, rel := range identityFiles {
		require.NoError(t, os.Chtimes(filepath.Join(root, rel), past, past))
	}
	return root
}

// rewritten returns the identity files under root whose mtime is no longer
// past, in identityFiles order, and dates them past again.
func rewritten(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	for _, rel := range identityFiles {
		path := filepath.Join(root, rel)
		info, err := os.Stat(path)
		require.NoError(t, err)
		if !info.ModTime().Equal(past) {
			out = append(out, rel)
			require.NoError(t, os.Chtimes(path, past, past))
		}
	}
	return out
}

// identitySeams stands in for the kernel hostname, "demo" unless kernel is
// set, which sethostname changes, and records the calls of an
// OSIdentifier's sethostname, failing each with sethostnameErr when set.
type identitySeams struct {
	kernel         string
	hostnames      []string
	sethostnameErr error
}

func (s *identitySeams) identifier(root string) *agent.OSIdentifier {
	if s.kernel == "" {
		s.kernel = "demo"
	}
	return agent.NewOSIdentifier(root,
		func() (string, error) { return s.kernel, nil },
		func(name string) error {
			s.hostnames = append(s.hostnames, name)
			if s.sethostnameErr != nil {
				return s.sethostnameErr
			}
			s.kernel = name
			return nil
		})
}

func TestOSIdentifierWritesOnlyChangedFiles(t *testing.T) {
	root := identityRoot(t)
	seams := &identitySeams{}
	idf := seams.identifier(root)
	assert.Equal(t, "demo", idf.Hostname(), "before any Apply, the boot hostname")

	demo := wire.Identity{Hostname: "demo", Address: "172.16.0.2/30", Gateway: "172.16.0.1", DNS: []string{"1.1.1.1"}}
	require.NoError(t, idf.Apply(demo))
	assert.Empty(t, rewritten(t, root), "an unchanged identity writes nothing")
	assert.Empty(t, seams.hostnames)

	renamed := demo
	renamed.Hostname = "demo2"
	require.NoError(t, idf.Apply(renamed))
	assert.Equal(t, []string{"etc/hostname", "etc/hosts"}, rewritten(t, root))
	assert.Equal(t, []string{"demo2"}, seams.hostnames)
	assert.Equal(t, "demo2", idf.Hostname())
	hosts, err := os.ReadFile(filepath.Join(root, "etc", "hosts"))
	require.NoError(t, err)
	assert.Contains(t, string(hosts), "127.0.1.1 demo2\n")

	moved := renamed
	moved.Address, moved.Gateway = "172.16.0.6/30", "172.16.0.5"
	require.NoError(t, idf.Apply(moved))
	assert.Empty(t, rewritten(t, root), "the address is the kernel's, no file carries it")
	assert.Equal(t, []string{"demo2"}, seams.hostnames, "the hostname did not change again")
	assert.NoDirExists(t, filepath.Join(root, "etc", "systemd", "network"))

	machineID, err := os.ReadFile(filepath.Join(root, "etc", "machine-id"))
	require.NoError(t, err)
	assert.Equal(t, "0123456789abcdef0123456789abcdef\n", string(machineID), "machine-id is never touched, though it differs")
}

// TestOSIdentifierSetsStaleKernelHostname pins that a kernel hostname that
// differs from the identity is set even when etc/hostname already matches,
// as on a resumed snapshot, and only once.
func TestOSIdentifierSetsStaleKernelHostname(t *testing.T) {
	root := identityRoot(t)
	seams := &identitySeams{kernel: "stale"}
	idf := seams.identifier(root)
	demo := wire.Identity{Hostname: "demo", Address: "172.16.0.2/30", Gateway: "172.16.0.1", DNS: []string{"1.1.1.1"}}
	require.NoError(t, idf.Apply(demo))
	assert.Empty(t, rewritten(t, root), "the files already match")
	assert.Equal(t, []string{"demo"}, seams.hostnames, "a kernel hostname that differs is set")
	require.NoError(t, idf.Apply(demo))
	assert.Equal(t, []string{"demo"}, seams.hostnames, "not again once it matches")
}

// TestOSIdentifierLeavesUnrenderedFiles pins that a file the agent does not
// render, such as the networkd file an older build left, is not touched.
func TestOSIdentifierLeavesUnrenderedFiles(t *testing.T) {
	root := identityRoot(t)
	network := filepath.Join(root, "etc", "systemd", "network", "10-eth0.network")
	require.NoError(t, os.MkdirAll(filepath.Dir(network), 0o755))
	require.NoError(t, os.WriteFile(network, []byte("old"), 0o644))
	seams := &identitySeams{}
	require.NoError(t, seams.identifier(root).Apply(wire.Identity{Hostname: "demo2", Address: "172.16.0.6/30", Gateway: "172.16.0.5", DNS: []string{"1.1.1.1"}}))
	assert.Equal(t, []string{"etc/hostname", "etc/hosts"}, rewritten(t, root))
	got, err := os.ReadFile(network)
	require.NoError(t, err)
	assert.Equal(t, "old", string(got))
}

func TestOSIdentifierReplacesSymlink(t *testing.T) {
	root := identityRoot(t)
	resolv := filepath.Join(root, "etc", "resolv.conf")
	require.NoError(t, os.Remove(resolv))
	require.NoError(t, os.Symlink("/run/systemd/resolve/stub-resolv.conf", resolv))
	seams := &identitySeams{}
	require.NoError(t, seams.identifier(root).Apply(wire.Identity{Hostname: "demo", Address: "172.16.0.2/30", Gateway: "172.16.0.1", DNS: []string{"1.1.1.1"}}))
	info, err := os.Lstat(resolv)
	require.NoError(t, err)
	assert.True(t, info.Mode().IsRegular(), "a symlink is replaced by a regular file")
	got, err := os.ReadFile(resolv)
	require.NoError(t, err)
	assert.Equal(t, "nameserver 1.1.1.1\n", string(got))
}

func TestOSIdentifierErrors(t *testing.T) {
	id := wire.Identity{Hostname: "demo", Address: "172.16.0.2/30", Gateway: "172.16.0.1", DNS: []string{"1.1.1.1"}}

	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "etc"), nil, 0o644))
	seams := &identitySeams{}
	err := seams.identifier(root).Apply(id)
	require.Error(t, err)
	assert.Regexp(t, `^identity: write /etc/hostname: `, err.Error())
	assert.Empty(t, seams.hostnames)

	root = identityRoot(t)
	seams = &identitySeams{sethostnameErr: errors.New("boom")}
	renamed := id
	renamed.Hostname = "demo2"
	idf := seams.identifier(root)
	assert.EqualError(t, idf.Apply(renamed), "identity: sethostname: boom")
	assert.Equal(t, []string{"demo2"}, seams.hostnames)
	assert.Equal(t, "demo", idf.Hostname(), "a failed Apply does not take the new name")
	// The files were written before the failure, so a resent Setup finds
	// them equal and still sets the kernel hostname.
	rewritten(t, root)
	seams.sethostnameErr = nil
	require.NoError(t, idf.Apply(renamed))
	assert.Empty(t, rewritten(t, root), "nothing rewritten on the retry")
	assert.Equal(t, []string{"demo2", "demo2"}, seams.hostnames, "sethostname retried once")
	assert.Equal(t, "demo2", idf.Hostname())
}
