package storage

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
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

func TestIdentityFilesMatchFinalize(t *testing.T) {
	two := GuestIdentity{Hostname: "demo", Addr: netip.MustParsePrefix("172.16.0.2/30"), Gateway: netip.MustParseAddr("172.16.0.1"), DNS: []string{"1.1.1.1", "9.9.9.9"}}
	none := two
	none.DNS = nil
	for _, tc := range []struct {
		name string
		id   GuestIdentity
		dns  int
	}{{"two dns", two, 2}, {"no dns", none, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, Finalize(root, tc.id))
			files := IdentityFiles(tc.id)
			rels := make([]string, len(files))
			for i, f := range files {
				rels[i] = f.Rel
				got, err := os.ReadFile(filepath.Join(root, f.Rel))
				require.NoError(t, err)
				assert.Equal(t, string(got), f.Content, f.Rel)
				fi, err := os.Lstat(filepath.Join(root, f.Rel))
				require.NoError(t, err)
				assert.Equal(t, fi.Mode().Perm(), f.Mode, f.Rel)
			}
			require.Equal(t, []string{"etc/hostname", "etc/hosts", "etc/resolv.conf", "etc/machine-id", "etc/systemd/network/10-eth0.network"}, rels)
			assert.Equal(t, tc.dns, strings.Count(files[2].Content, "nameserver "))
			assert.Equal(t, tc.dns, strings.Count(files[4].Content, "DNS="))
			if tc.dns == 0 {
				assert.Empty(t, files[2].Content)
			}
		})
	}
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
