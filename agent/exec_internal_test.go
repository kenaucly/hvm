package agent

import (
	"io/fs"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// statInfo is an os.FileInfo whose Sys is a syscall.Stat_t owned by root
// with group gid, as the agent writes the env file.
type statInfo struct{ gid uint32 }

func (s statInfo) Name() string       { return "env" }
func (s statInfo) Size() int64        { return 0 }
func (s statInfo) Mode() fs.FileMode  { return 0o440 }
func (s statInfo) ModTime() time.Time { return time.Time{} }
func (s statInfo) IsDir() bool        { return false }
func (s statInfo) Sys() any           { return &syscall.Stat_t{Uid: 0, Gid: s.gid} }

// TestExecRunnerEnvFileNotForOtherGroups pins who gets the exported
// secrets: root, and a user whose primary or supplementary group is the env
// file's group; nobody else.
func TestExecRunnerEnvFileNotForOtherGroups(t *testing.T) {
	info := statInfo{gid: 10000}
	assert.True(t, envFileFor(info, 0, 0, nil), "root")
	assert.True(t, envFileFor(info, 0, 65534, []uint32{65534}), "root whatever its group")
	assert.True(t, envFileFor(info, 10000, 10000, []uint32{10000}), "the default user")
	assert.True(t, envFileFor(info, 10001, 10001, []uint32{10001, 27, 10000}), "a member of the file's group")
	assert.False(t, envFileFor(info, 65534, 65534, []uint32{65534}), "nobody")
	assert.False(t, envFileFor(info, 10001, 10001, nil), "another user with no groups listed")
}
