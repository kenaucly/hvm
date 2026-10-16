package image_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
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
	_, err := b.Build(ctx, keyed(req))
	require.NoError(t, err)
	assert.Equal(t, []string{
		"docker buildx build --builder default --load -t hvm-build/demo:user -f /src/Dockerfile.hvm /src",
		"docker image inspect --format {{.Config.User}} hvm-build/demo:user",
		"docker buildx build --builder default --output type=tar,dest=/out/rootfs.tar " + filepath.Join(work, "provision"),
	}, f.Calls)
	assert.FileExists(t, filepath.Join(work, "provision", "Dockerfile"))
	assert.FileExists(t, filepath.Join(work, "provision", "autologin.conf"))
}

func TestBuildWritesProvisionContext(t *testing.T) {
	work := t.TempDir()
	b := image.DockerBuildx{Run: &run.Fake{}, WorkDir: work, Agent: agentFile(t)}
	_, err := b.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "hvm-build/demo", OutputTar: "/o.tar"}))
	require.NoError(t, err)
	df, err := os.ReadFile(filepath.Join(work, "provision", "Dockerfile"))
	require.NoError(t, err)
	assert.Equal(t, image.ProvisionDockerfile(image.Debian(), "hvm-build/demo:user", ""), string(df))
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
	_, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.ErrorContains(t, err, "boom")
	assert.Len(t, f.Calls, 1)
}

func TestBuildRequiresAgent(t *testing.T) {
	f := &run.Fake{}
	_, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir()}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	assert.ErrorIs(t, err, image.ErrNoAgent)
	assert.Empty(t, f.Calls, "checked before docker runs")
}

func TestBuildFailsWhenAgentMissing(t *testing.T) {
	f := &run.Fake{}
	_, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: "/nonexistent/hvm-agent"}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.Error(t, err)
	assert.ErrorContains(t, err, "hvm-agent")
	assert.ErrorContains(t, err, "no such file")
	assert.Equal(t, []string{"docker buildx build --builder default --load -t t:user -f /src/D /src", "docker image inspect --format {{.Config.User}} t:user"}, f.Calls,
		"the user stage ran, the provisioning stage did not")
}

func TestBuildReadsDefaultUser(t *testing.T) {
	for in, want := range map[string]string{"": "", "root\n": "root", "vscode\n": "vscode", "vscode:vscode\n": "vscode", "1001:1001\n": "dev", "  1001 \n": "dev"} {
		f := &run.Fake{Outputs: map[string]string{
			"docker image inspect": in,
			"docker run":           "dev:x:1001:1001::/home/dev:/bin/sh\n",
		}}
		work := t.TempDir()
		got, err := image.DockerBuildx{Run: f, WorkDir: work, Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
		require.NoError(t, err, in)
		assert.Equal(t, want, got, "%q", in)
		df, _ := os.ReadFile(filepath.Join(work, "provision", "Dockerfile"))
		assert.Equal(t, image.ProvisionDockerfile(image.Debian(), "t:user", want), string(df), "%q", in)
	}
}

func TestBuildResolvesNumericUser(t *testing.T) {
	f := &run.Fake{Outputs: map[string]string{
		"docker image inspect": "1001\n",
		"docker run":           "dev:x:1001:1001::/home/dev:/bin/sh\n",
	}}
	got, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.NoError(t, err)
	assert.Equal(t, "dev", got)
	assert.Contains(t, f.Calls, "docker run --rm --network none --entrypoint getent t:user passwd 1001")
}

func TestBuildKeepsNumericUserWhenLookupFails(t *testing.T) {
	for name, f := range map[string]*run.Fake{
		"fails": {
			Outputs: map[string]string{"docker image inspect": "1001\n", "docker run": "dev:x:1001:1001::/home/dev:/bin/sh\n"},
			Fail:    map[string]error{"docker run": errors.New("exit status 2")},
		},
		"empty": {Outputs: map[string]string{"docker image inspect": "1001\n"}},
	} {
		work := t.TempDir()
		got, err := image.DockerBuildx{Run: f, WorkDir: work, Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
		require.NoError(t, err, name)
		assert.Equal(t, "1001", got, name)
		df, _ := os.ReadFile(filepath.Join(work, "provision", "Dockerfile"))
		assert.Contains(t, string(df), "getent passwd '1001'", "%s: the provisioning stage decides whether the uid exists", name)
	}
}

func TestBuildLooksUpOnlyNumericUsers(t *testing.T) {
	for _, in := range []string{"", "root\n", "vscode\n", "vscode:1000\n", "1001a\n"} {
		f := &run.Fake{Outputs: map[string]string{"docker image inspect": in}}
		_, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
		require.NoError(t, err, in)
		for _, c := range f.Calls {
			assert.NotContains(t, c, "docker run", "%q", in)
		}
	}
}

func TestBuildWritesKeyFiles(t *testing.T) {
	work := t.TempDir()
	_, err := image.DockerBuildx{Run: &run.Fake{}, WorkDir: work, Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.NoError(t, err)
	for name, want := range map[string]struct {
		content string
		mode    os.FileMode
	}{
		"hvm.conf":                 {"ListenAddress 127.0.0.1\nHostKey /etc/ssh/ssh_host_ed25519_key\nPasswordAuthentication no\nKbdInteractiveAuthentication no\nPermitRootLogin prohibit-password\nAuthorizedKeysFile /etc/ssh/authorized_keys.d/%u\n", 0o644},
		"ssh_host_ed25519_key":     {"PRIV\n", 0o600},
		"ssh_host_ed25519_key.pub": {"ssh-ed25519 HOST\n", 0o644},
		"authorized_key":           {"ssh-ed25519 OWNER\n", 0o644},
		"hvm-secrets.sh":           {"# hvm: exported secrets, written by hvm-agent at every start\n[ -r /run/hvm/env ] && . /run/hvm/env\n", 0o644},
	} {
		b, err := os.ReadFile(filepath.Join(work, "provision", name))
		require.NoError(t, err, name)
		assert.Equal(t, want.content, string(b), name)
		info, _ := os.Stat(filepath.Join(work, "provision", name))
		assert.Equal(t, want.mode, info.Mode().Perm(), name)
	}
}

func TestBuildRequiresKeys(t *testing.T) {
	f := &run.Fake{}
	_, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"})
	assert.ErrorIs(t, err, image.ErrNoKeys)
	assert.Empty(t, f.Calls, "checked before docker runs")
}

// keyed returns req with stand-in key files: the host keypair "PRIV\n" and
// "ssh-ed25519 HOST\n" and the owner's line "ssh-ed25519 OWNER\n".
func keyed(req image.BuildRequest) image.BuildRequest {
	req.HostKey = []byte("PRIV\n")
	req.HostKeyPub = []byte("ssh-ed25519 HOST\n")
	req.AuthorizedKey = []byte("ssh-ed25519 OWNER\n")
	return req
}

// agentFile writes a stand-in hvm-agent binary ("AGENT", mode 0700) and
// returns its path.
func agentFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "hvm-agent")
	require.NoError(t, os.WriteFile(p, []byte("AGENT"), 0o700))
	return p
}

// getent's first field is taken as the user's name only when it is a valid
// user name; anything else keeps the numeric uid.
func TestUserNameRejectsGarbage(t *testing.T) {
	long := strings.Repeat("a", 33)
	for out, want := range map[string]string{
		"x y:x:1000:1000::/home/x:/bin/sh\n":     "1000",
		"../a:x:1000:1000::/home/a:/bin/sh\n":    "1000",
		long + ":x:1000:1000::/home/a:/bin/sh\n": "1000",
		"dev:x:1000:1000::/home/dev:/bin/sh\n":   "dev",
		"dev$:x:1000:1000::/home/dev:/bin/sh\n":  "dev$",
		"_d.e-v:x:1000:1000::/home/d:/bin/sh\n":  "_d.e-v",
		"1dev:x:1000:1000::/home/d:/bin/sh\n":    "1000",
		"de$v:x:1000:1000::/home/d:/bin/sh\n":    "1000",
	} {
		f := &run.Fake{Outputs: map[string]string{"docker image inspect": "1000\n", "docker run": out}}
		got, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
		require.NoError(t, err, out)
		assert.Equal(t, want, got, "%q", out)
	}
	f := &run.Fake{Outputs: map[string]string{"docker image inspect": "1000\n", "docker run": strings.Repeat("a", 32) + ":x:1000:1000::/:/bin/sh\n"}}
	got, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.NoError(t, err)
	assert.Equal(t, strings.Repeat("a", 32), got, "32 bytes is the limit")
}
