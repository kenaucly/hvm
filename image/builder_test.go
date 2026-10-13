package image_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/kenaucly/hvm/image"
	"github.com/kenaucly/hvm/internal/run"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var ctx = context.Background()

func TestBuildRunsUserThenProvisionStage(t *testing.T) {
	f := &run.Fake{}
	work := t.TempDir()
	b := image.DockerBuildx{Run: f, WorkDir: work, Agent: agentFile(t)}
	req := image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/Dockerfile.hvm", Tag: "hvm-build/demo", OutputTar: "/out/rootfs.tar"}
	require.NoError(t, b.Build(ctx, req))
	assert.Equal(t, []string{
		"docker buildx build --builder default --load -t hvm-build/demo:user -f /src/Dockerfile.hvm /src",
		"docker buildx build --builder default --output type=tar,dest=/out/rootfs.tar " + filepath.Join(work, "provision"),
	}, f.Calls)
	assert.FileExists(t, filepath.Join(work, "provision", "Dockerfile"))
	assert.FileExists(t, filepath.Join(work, "provision", "autologin.conf"))
}

func TestBuildWritesProvisionContext(t *testing.T) {
	work := t.TempDir()
	b := image.DockerBuildx{Run: &run.Fake{}, WorkDir: work, Agent: agentFile(t)}
	require.NoError(t, b.Build(ctx, image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "hvm-build/demo", OutputTar: "/o.tar"}))
	df, err := os.ReadFile(filepath.Join(work, "provision", "Dockerfile"))
	require.NoError(t, err)
	assert.Equal(t, image.ProvisionDockerfile("hvm-build/demo:user"), string(df))
	conf, err := os.ReadFile(filepath.Join(work, "provision", "autologin.conf"))
	require.NoError(t, err)
	assert.Equal(t, "[Service]\nExecStart=\nExecStart=-/sbin/agetty --autologin root --noclear --keep-baud 115200,57600,38400,9600 %I $TERM\n", string(conf))
	agent, err := os.ReadFile(filepath.Join(work, "provision", "hvm-agent"))
	require.NoError(t, err)
	assert.Equal(t, "AGENT", string(agent))
	info, err := os.Stat(filepath.Join(work, "provision", "hvm-agent"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())
	unit, err := os.ReadFile(filepath.Join(work, "provision", "hvm-agent.service"))
	require.NoError(t, err)
	assert.Equal(t, "[Unit]\nDescription=HVM guest agent\nDefaultDependencies=no\nAfter=local-fs.target\nBefore=network-pre.target\nConflicts=shutdown.target\nBefore=shutdown.target\nStartLimitIntervalSec=0\n\n[Service]\nExecStart=/usr/local/sbin/hvm-agent\nRestart=always\nRestartSec=1\nKillMode=mixed\nTimeoutStopSec=10\n\n[Install]\nWantedBy=sysinit.target\n", string(unit))
	info, err = os.Stat(filepath.Join(work, "provision", "hvm-agent.service"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
}

func TestBuildStopsWhenUserStageFails(t *testing.T) {
	f := &run.Fake{Fail: map[string]error{"docker buildx build --builder default --load": errors.New("boom")}}
	err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"})
	require.ErrorContains(t, err, "boom")
	assert.Len(t, f.Calls, 1)
}

func TestBuildRequiresAgent(t *testing.T) {
	f := &run.Fake{}
	err := image.DockerBuildx{Run: f, WorkDir: t.TempDir()}.Build(ctx, image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"})
	assert.ErrorIs(t, err, image.ErrNoAgent)
	assert.Empty(t, f.Calls, "checked before docker runs")
}

func TestBuildFailsWhenAgentMissing(t *testing.T) {
	f := &run.Fake{}
	err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: "/nonexistent/hvm-agent"}.Build(ctx, image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"})
	require.Error(t, err)
	assert.ErrorContains(t, err, "hvm-agent")
	assert.ErrorContains(t, err, "no such file")
	assert.Equal(t, []string{"docker buildx build --builder default --load -t t:user -f /src/D /src"}, f.Calls,
		"the user stage ran, the provisioning stage did not")
}

// agentFile writes a stand-in hvm-agent binary ("AGENT", mode 0700) and
// returns its path.
func agentFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "hvm-agent")
	require.NoError(t, os.WriteFile(p, []byte("AGENT"), 0o700))
	return p
}
