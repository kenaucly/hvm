package agent_test

import (
	"errors"
	"net/netip"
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
var identityFiles = []string{"etc/hostname", "etc/hosts", "etc/resolv.conf", "etc/machine-id", "etc/systemd/network/10-eth0.network"}

// past is the mtime a test gives every identity file before an Apply, so a
// rewrite shows as a newer one.
var past = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// identityRoot returns a tree holding what Finalize wrote for workspace
// demo at index 0, with a machine-id systemd filled, every file dated past.
func identityRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, storage.Finalize(root, storage.GuestIdentity{
		Hostname: "demo", Addr: netip.MustParsePrefix("172.16.0.2/30"), Gateway: netip.MustParseAddr("172.16.0.1"), DNS: []string{"1.1.1.1"},
	}))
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

// identitySeams counts the calls of an OSIdentifier's sethostname and
// reload, failing reload with reloadErr when it is set.
type identitySeams struct {
	hostnames []string
	reloads   int
	reloadErr error
}

func (s *identitySeams) identifier(root string) *agent.OSIdentifier {
	return agent.NewOSIdentifier(root,
		func(name string) error { s.hostnames = append(s.hostnames, name); return nil },
		func() error { s.reloads++; return s.reloadErr })
}

func TestOSIdentifierWritesOnlyChangedFiles(t *testing.T) {
	root := identityRoot(t)
	seams := &identitySeams{}
	idf := seams.identifier(root)
	boot, err := os.Hostname()
	require.NoError(t, err)
	assert.Equal(t, boot, idf.Hostname(), "before any Apply, the boot hostname")

	demo := wire.Identity{Hostname: "demo", Address: "172.16.0.2/30", Gateway: "172.16.0.1", DNS: []string{"1.1.1.1"}}
	require.NoError(t, idf.Apply(demo))
	assert.Empty(t, rewritten(t, root), "an unchanged identity writes nothing")
	assert.Empty(t, seams.hostnames)
	assert.Zero(t, seams.reloads)

	renamed := demo
	renamed.Hostname = "demo2"
	require.NoError(t, idf.Apply(renamed))
	assert.Equal(t, []string{"etc/hostname", "etc/hosts"}, rewritten(t, root))
	assert.Equal(t, []string{"demo2"}, seams.hostnames)
	assert.Zero(t, seams.reloads)
	assert.Equal(t, "demo2", idf.Hostname())
	hosts, err := os.ReadFile(filepath.Join(root, "etc", "hosts"))
	require.NoError(t, err)
	assert.Contains(t, string(hosts), "127.0.1.1 demo2\n")

	moved := renamed
	moved.Address, moved.Gateway = "172.16.0.6/30", "172.16.0.5"
	require.NoError(t, idf.Apply(moved))
	assert.Equal(t, []string{"etc/systemd/network/10-eth0.network"}, rewritten(t, root))
	assert.Equal(t, []string{"demo2"}, seams.hostnames, "the hostname did not change again")
	assert.Equal(t, 1, seams.reloads)
	network, err := os.ReadFile(filepath.Join(root, "etc", "systemd", "network", "10-eth0.network"))
	require.NoError(t, err)
	assert.Contains(t, string(network), "Address=172.16.0.6/30\nGateway=172.16.0.5\n")

	machineID, err := os.ReadFile(filepath.Join(root, "etc", "machine-id"))
	require.NoError(t, err)
	assert.Equal(t, "0123456789abcdef0123456789abcdef\n", string(machineID), "machine-id is never touched, though it differs")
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
	seams = &identitySeams{reloadErr: errors.New("boom")}
	moved := id
	moved.Address, moved.Gateway = "172.16.0.6/30", "172.16.0.5"
	assert.EqualError(t, seams.identifier(root).Apply(moved), "identity: networkctl reload: boom")

	for _, bad := range []wire.Identity{
		{Hostname: "demo", Address: "172.16.0.2", Gateway: "172.16.0.1"},
		{Hostname: "demo", Address: "172.16.0.2/30", Gateway: "gw"},
	} {
		root = identityRoot(t)
		seams = &identitySeams{}
		err := seams.identifier(root).Apply(bad)
		require.Error(t, err, "%+v", bad)
		assert.Regexp(t, `^identity: bad (address|gateway) "`, err.Error())
		assert.Empty(t, rewritten(t, root), "nothing is written for a bad identity")
	}
}
