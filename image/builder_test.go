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
	b := image.DockerBuildx{Run: f, WorkDir: work}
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
	b := image.DockerBuildx{Run: &run.Fake{}, WorkDir: work}
	require.NoError(t, b.Build(ctx, image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "hvm-build/demo", OutputTar: "/o.tar"}))
	df, err := os.ReadFile(filepath.Join(work, "provision", "Dockerfile"))
	require.NoError(t, err)
	assert.Equal(t, image.ProvisionDockerfile("hvm-build/demo:user"), string(df))
	conf, err := os.ReadFile(filepath.Join(work, "provision", "autologin.conf"))
	require.NoError(t, err)
	assert.Equal(t, "[Service]\nExecStart=\nExecStart=-/sbin/agetty --autologin root --noclear --keep-baud 115200,57600,38400,9600 %I $TERM\n", string(conf))
}

func TestBuildStopsWhenUserStageFails(t *testing.T) {
	f := &run.Fake{Fail: map[string]error{"docker buildx build --builder default --load": errors.New("boom")}}
	err := image.DockerBuildx{Run: f, WorkDir: t.TempDir()}.Build(ctx, image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"})
	require.ErrorContains(t, err, "boom")
	assert.Len(t, f.Calls, 1)
}
