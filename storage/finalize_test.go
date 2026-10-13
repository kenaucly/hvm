package storage

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	"github.com/kenaucly/hvm/internal/run"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var ctx = context.Background()

func assertFile(t *testing.T, root, rel, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(root, rel))
	require.NoError(t, err)
	assert.Equal(t, want, string(got), rel)
}

func TestFinalizeWritesGuestIdentity(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "etc"), 0o755))
	require.NoError(t, os.Symlink("../run/systemd/resolve/stub-resolv.conf", filepath.Join(root, "etc/resolv.conf")))
	id := GuestIdentity{Hostname: "demo", Addr: netip.MustParsePrefix("172.16.0.2/30"), Gateway: netip.MustParseAddr("172.16.0.1"), DNS: []string{"1.1.1.1", "9.9.9.9"}}
	require.NoError(t, Finalize(root, id))
	assertFile(t, root, "etc/hostname", "demo\n")
	assertFile(t, root, "etc/hosts", "127.0.0.1 localhost\n::1 localhost ip6-localhost ip6-loopback\n127.0.1.1 demo\n")
	assertFile(t, root, "etc/resolv.conf", "nameserver 1.1.1.1\nnameserver 9.9.9.9\n")
	assertFile(t, root, "etc/machine-id", "")
	assertFile(t, root, "etc/systemd/network/10-eth0.network",
		"[Match]\nName=eth0\n\n[Network]\nAddress=172.16.0.2/30\nGateway=172.16.0.1\nDNS=1.1.1.1\nDNS=9.9.9.9\n")
	fi, err := os.Lstat(filepath.Join(root, "etc/resolv.conf"))
	require.NoError(t, err)
	assert.True(t, fi.Mode().IsRegular())
	fi, err = os.Lstat(filepath.Join(root, "etc/machine-id"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o444), fi.Mode().Perm())
}

func TestFinalizeReplacesExistingReadOnlyMachineID(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "etc"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "etc/machine-id"), []byte("0123456789abcdef\n"), 0o444))
	id := GuestIdentity{Hostname: "demo", Addr: netip.MustParsePrefix("172.16.0.2/30"), Gateway: netip.MustParseAddr("172.16.0.1")}
	require.NoError(t, Finalize(root, id))
	assertFile(t, root, "etc/machine-id", "")
	assertFile(t, root, "etc/resolv.conf", "")
}

func TestExtractTarCommand(t *testing.T) {
	f := &run.Fake{}
	require.NoError(t, ExtractTar(ctx, f, "/out/rootfs.tar", "/work/root"))
	assert.Equal(t, []string{"tar --numeric-owner --xattrs --xattrs-include=* -xpf /out/rootfs.tar -C /work/root"}, f.Calls)
}

func TestFinalizeRefusesSymlinkedEtcOutsideRoot(t *testing.T) {
	root := t.TempDir()
	elsewhere := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(elsewhere, "hostname"), []byte("host\n"), 0o644))
	require.NoError(t, os.Symlink(elsewhere, filepath.Join(root, "etc")))
	id := GuestIdentity{Hostname: "demo", Addr: netip.MustParsePrefix("172.16.0.2/30"), Gateway: netip.MustParseAddr("172.16.0.1"), DNS: []string{"1.1.1.1"}}

	require.Error(t, Finalize(root, id))

	entries, err := os.ReadDir(elsewhere)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.Equal(t, []string{"hostname"}, names, "nothing may be created outside the root")
	assertFile(t, elsewhere, "hostname", "host\n")
}
