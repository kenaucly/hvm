package image_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/kenaucly/hvm/image"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDetectByID(t *testing.T) {
	for _, tc := range []struct {
		name, osRelease, family string
	}{
		{"ubuntu", "ID=ubuntu\nID_LIKE=debian\n", "debian"},
		{"debian", "ID=debian\n", "debian"},
		{"almalinux", "ID=\"almalinux\"\nID_LIKE=\"rhel centos fedora\"\n", "rhel"},
		{"rocky", "ID=rocky", "rhel"},
		{"centos", `ID="centos"`, "rhel"},
		{"rhel", "ID=rhel", "rhel"},
		{"fedora", "ID=fedora", "rhel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := image.Detect([]byte(tc.osRelease))
			require.NoError(t, err)
			assert.Equal(t, tc.family, f.Name)
		})
	}
}

func TestDetectByIDLike(t *testing.T) {
	for _, tc := range []struct {
		name, osRelease, family string
	}{
		{"linuxmint", "ID=linuxmint\nID_LIKE=\"ubuntu debian\"\n", "debian"},
		{"amzn", "ID=amzn\nID_LIKE=\"centos rhel fedora\"\n", "rhel"},
		{"mystery", "ID=mystery\nID_LIKE=debian\n", "debian"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := image.Detect([]byte(tc.osRelease))
			require.NoError(t, err)
			assert.Equal(t, tc.family, f.Name)
		})
	}
}

// almalinux9 is /etc/os-release as almalinux:9 ships it, with a comment and
// blank lines added: quoted values, and ID after ID_LIKE.
const almalinux9 = `# os-release for AlmaLinux

NAME="AlmaLinux"
VERSION="9.6 (Sage Margay)"
PRETTY_NAME="AlmaLinux 9.6 (Sage Margay)"
VERSION_ID="9.6"
PLATFORM_ID="platform:el9"
ID_LIKE="rhel centos fedora"

ID="almalinux"
ANSI_COLOR="0;34"
LOGO="fedora-logo-icon"
CPE_NAME="cpe:/o:almalinux:almalinux:9::baseos"
HOME_URL="https://almalinux.org/"
`

func TestDetectRealFiles(t *testing.T) {
	f, err := image.Detect([]byte(almalinux9))
	require.NoError(t, err)
	assert.Equal(t, "rhel", f.Name)

	crlf := strings.ReplaceAll(almalinux9, "\n", "\r\n")
	f, err = image.Detect([]byte(crlf))
	require.NoError(t, err, "CRLF line ends")
	assert.Equal(t, "rhel", f.Name)

	f, err = image.Detect([]byte("NAME='Debian GNU/Linux'\nID='debian'\n"))
	require.NoError(t, err, "single quotes")
	assert.Equal(t, "debian", f.Name)
}

func TestDetectUnsupported(t *testing.T) {
	for _, tc := range []struct {
		name, osRelease, msg string
	}{
		{"alpine", "ID=alpine\nID_LIKE=\n", "unsupported base image: alpine; supported families: debian, rhel"},
		{"empty", "", "unsupported base image: unknown; supported families: debian, rhel"},
		{"no id", "ID_LIKE=suse\n", "unsupported base image: unknown; supported families: debian, rhel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := image.Detect([]byte(tc.osRelease))
			require.Error(t, err)
			assert.EqualError(t, err, tc.msg)
			assert.True(t, errors.Is(err, image.ErrUnsupported))
		})
	}
}

func TestFamilyLiterals(t *testing.T) {
	debian, err := image.Detect([]byte("ID=debian"))
	require.NoError(t, err)
	assert.Equal(t, image.Debian(), debian)
	assert.Equal(t, "debian", debian.Name)
	assert.Equal(t, "ssh", debian.SSHUnit)
	assert.Equal(t, "", debian.Extras)
	assert.True(t, strings.HasPrefix(debian.Install, "apt-get update"), debian.Install)
	assert.NotContains(t, debian.Install, "networkd")

	rhel, err := image.Detect([]byte("ID=almalinux"))
	require.NoError(t, err)
	assert.Equal(t, image.RHEL(), rhel)
	assert.Equal(t, "rhel", rhel.Name)
	assert.Equal(t, "sshd", rhel.SSHUnit)
	assert.Equal(t, "systemctl mask sshd-keygen@rsa.service sshd-keygen@ecdsa.service", rhel.Extras)
	assert.Contains(t, rhel.Install, "microdnf")
	assert.Contains(t, rhel.Install, "systemd-udev dbus iproute iputils ca-certificates openssh-server")
}

// TestDetectIDBeatsIDLike pins that a known ID wins over an ID_LIKE that
// names another family.
func TestDetectIDBeatsIDLike(t *testing.T) {
	f, err := image.Detect([]byte("ID=ubuntu\nID_LIKE=rhel\n"))
	require.NoError(t, err)
	assert.Equal(t, "debian", f.Name)
}

// TestDetectIDLikeTokenOrder pins that the first ID_LIKE token claimed by a
// family wins, not the first family in the table.
func TestDetectIDLikeTokenOrder(t *testing.T) {
	f, err := image.Detect([]byte("ID=x\nID_LIKE=\"rhel debian\"\n"))
	require.NoError(t, err)
	assert.Equal(t, "rhel", f.Name)
	f, err = image.Detect([]byte("ID=x\nID_LIKE=\"debian rhel\"\n"))
	require.NoError(t, err)
	assert.Equal(t, "debian", f.Name)
}

// TestDetectReturnsCopy pins that a caller mutating a detected family's IDs
// does not change the package table.
func TestDetectReturnsCopy(t *testing.T) {
	f, err := image.Detect([]byte("ID=debian\n"))
	require.NoError(t, err)
	f.IDs[0] = "zzz"
	f.IDs = append(f.IDs, "alpine")
	again, err := image.Detect([]byte("ID=debian\n"))
	require.NoError(t, err)
	assert.Equal(t, "debian", again.Name)
	assert.Equal(t, []string{"debian", "ubuntu"}, again.IDs)
	_, err = image.Detect([]byte("ID=alpine\n"))
	assert.ErrorIs(t, err, image.ErrUnsupported)
}
