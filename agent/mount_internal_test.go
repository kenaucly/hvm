package agent

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAlreadyMounted(t *testing.T) {
	mountinfo := "36 25 0:32 / /home rw - ext4 /dev/vdb rw\n37 25 0:33 / /work rw - ext4 /dev/vdc rw\n"
	src, ok := mountedFrom(strings.NewReader(mountinfo), "/home")
	assert.True(t, ok)
	assert.Equal(t, "/dev/vdb", src)
	_, ok = mountedFrom(strings.NewReader(mountinfo), "/srv")
	assert.False(t, ok)
}

func TestAlreadyMountedOptionalFieldsAndEscapes(t *testing.T) {
	mountinfo := "36 25 0:32 / /my\\040home rw,relatime shared:1 master:2 - ext4 /dev/vdb rw\n"
	src, ok := mountedFrom(strings.NewReader(mountinfo), "/my home")
	assert.True(t, ok)
	assert.Equal(t, "/dev/vdb", src)
}

func TestAlreadyMountedTopOfStackWins(t *testing.T) {
	mountinfo := "36 25 0:32 / /home rw - ext4 /dev/vdb rw\n40 36 0:40 / /home rw - ext4 /dev/vdc rw\n"
	src, ok := mountedFrom(strings.NewReader(mountinfo), "/home")
	assert.True(t, ok)
	assert.Equal(t, "/dev/vdc", src)
}

func TestLabelOfSuperblock(t *testing.T) {
	sb := make([]byte, 2048)
	copy(sb[1024+0x78:], "hvm-data")
	assert.Equal(t, "hvm-data", labelOf(sb))
	assert.Equal(t, "", labelOf(make([]byte, 2048)))
	assert.Equal(t, "", labelOf(make([]byte, 100)), "short read")
}
