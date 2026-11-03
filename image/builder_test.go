package image_test

import (
	"context"
	"encoding/json"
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

// osRelease is the os-release every fake image answers with unless a test
// says otherwise: an Ubuntu, so the debian family.
const osRelease = "ID=ubuntu\nID_LIKE=debian\n"

// plainConfig is the {{json .Config}} every fake image answers with unless a
// test says otherwise: no user, docker's default PATH, no working directory.
const plainConfig = `{"User":"","Env":["PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"],"WorkingDir":""}` + "\n"

// config returns plainConfig with its User set to user.
func config(user string) string {
	u, _ := json.Marshal(user)
	return `{"User":` + string(u) + `,"Env":["PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"],"WorkingDir":""}` + "\n"
}

func TestBuildRunsUserThenProvisionStage(t *testing.T) {
	f := &run.Fake{Outputs: map[string]string{"docker image inspect": plainConfig, "docker run --rm --network none --entrypoint cat": osRelease}}
	work := t.TempDir()
	b := image.DockerBuildx{Run: f, WorkDir: work, Agent: agentFile(t)}
	req := image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/Dockerfile.hvm", Tag: "hvm-build/demo", OutputTar: "/out/rootfs.tar"}
	_, err := b.Build(ctx, keyed(req))
	require.NoError(t, err)
	assert.Equal(t, []string{
		"docker buildx build --builder default --load -t hvm-build/demo:user -f /src/Dockerfile.hvm /src",
		"docker image inspect --format {{json .Config}} hvm-build/demo:user",
		"docker run --rm --network none --entrypoint cat hvm-build/demo:user /etc/os-release",
		"docker buildx build --builder default --output type=tar,dest=/out/rootfs.tar " + filepath.Join(work, "provision"),
	}, f.Calls)
	assert.FileExists(t, filepath.Join(work, "provision", "Dockerfile"))
	assert.FileExists(t, filepath.Join(work, "provision", "autologin.conf"))
}

func TestBuildDetectsFamily(t *testing.T) {
	f := &run.Fake{Outputs: map[string]string{"docker image inspect": plainConfig, "docker run --rm --network none --entrypoint cat": osRelease}}
	work := t.TempDir()
	info, err := image.DockerBuildx{Run: f, WorkDir: work, Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.NoError(t, err)
	assert.Equal(t, "debian", info.Family)
	require.Len(t, f.Calls, 4)
	assert.Equal(t, "docker image inspect --format {{json .Config}} t:user", f.Calls[1])
	assert.Equal(t, "docker run --rm --network none --entrypoint cat t:user /etc/os-release", f.Calls[2],
		"read after the inspect and before the provisioning stage")
	assert.Contains(t, f.Calls[3], "docker buildx build --builder default --output")

	f = &run.Fake{Outputs: map[string]string{"docker image inspect": plainConfig, "docker run --rm --network none --entrypoint cat": "ID=\"almalinux\"\nID_LIKE=\"rhel centos fedora\"\n"}}
	work = t.TempDir()
	info, err = image.DockerBuildx{Run: f, WorkDir: work, Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.NoError(t, err)
	assert.Equal(t, "rhel", info.Family)
	df, err := os.ReadFile(filepath.Join(work, "provision", "Dockerfile"))
	require.NoError(t, err)
	assert.Contains(t, string(df), "microdnf")
}

func TestBuildUnsupportedWritesNothing(t *testing.T) {
	f := &run.Fake{Outputs: map[string]string{"docker image inspect": plainConfig, "docker run --rm --network none --entrypoint cat": "ID=alpine\n"}}
	work := t.TempDir()
	_, err := image.DockerBuildx{Run: f, WorkDir: work, Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.EqualError(t, err, "unsupported base image: alpine; supported families: debian, rhel")
	assert.ErrorIs(t, err, image.ErrUnsupported)
	assert.NoDirExists(t, filepath.Join(work, "provision"))
	assert.Equal(t, 1, countPrefix(f.Calls, "docker buildx build"), "only the user stage was built")
}

func TestBuildOSReleaseFailure(t *testing.T) {
	f := &run.Fake{Outputs: map[string]string{"docker image inspect": plainConfig}, Fail: map[string]error{"docker run --rm --network none --entrypoint cat": errors.New("exit status 1")}}
	work := t.TempDir()
	_, err := image.DockerBuildx{Run: f, WorkDir: work, Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.EqualError(t, err, "read os-release: exit status 1")
	assert.NoDirExists(t, filepath.Join(work, "provision"))
	assert.Equal(t, 1, countPrefix(f.Calls, "docker buildx build"), "only the user stage was built")
}

// countPrefix returns how many of calls start with prefix.
func countPrefix(calls []string, prefix string) int {
	n := 0
	for _, c := range calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func TestBuildWritesProvisionContext(t *testing.T) {
	work := t.TempDir()
	b := image.DockerBuildx{Run: &run.Fake{Outputs: map[string]string{"docker image inspect": plainConfig, "docker run --rm --network none --entrypoint cat": osRelease}}, WorkDir: work, Agent: agentFile(t)}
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

func TestBuildReadsEnvAndWorkDir(t *testing.T) {
	f := &run.Fake{Outputs: map[string]string{
		"docker image inspect":                            `{"User":"dev","Env":["PATH=/opt/bin:/usr/bin","PS1=\\$ "],"WorkingDir":"/srv/app"}` + "\n",
		"docker run --rm --network none --entrypoint cat": osRelease,
	}}
	info, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.NoError(t, err)
	assert.Equal(t, image.BuildInfo{DefaultUser: "dev", Family: "debian", WorkDir: "/srv/app", Env: []string{"PATH=/opt/bin:/usr/bin", "PS1=\\$ "}}, info)
	assert.Equal(t, 1, countPrefix(f.Calls, "docker image inspect"), "one inspect reads the user, the env and the working directory")
}

func TestBuildEmptyEnv(t *testing.T) {
	f := &run.Fake{Outputs: map[string]string{
		"docker image inspect":                            `{"User":"","Env":null,"WorkingDir":""}` + "\n",
		"docker run --rm --network none --entrypoint cat": osRelease,
	}}
	info, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.NoError(t, err)
	assert.Nil(t, info.Env)
	assert.Equal(t, "", info.WorkDir)
	assert.Equal(t, "", info.DefaultUser)
}

// envConfig returns a {{json .Config}} whose Env holds entries.
func envConfig(t *testing.T, entries ...string) string {
	t.Helper()
	b, err := json.Marshal(struct {
		User       string
		Env        []string
		WorkingDir string
	}{Env: entries})
	require.NoError(t, err)
	return string(b) + "\n"
}

func TestBuildRefusesHugeEnv(t *testing.T) {
	huge := "A=" + strings.Repeat("x", image.MaxImageEnv-2)
	f := &run.Fake{Outputs: map[string]string{
		"docker image inspect":                            envConfig(t, huge),
		"docker run --rm --network none --entrypoint cat": osRelease,
	}}
	work := t.TempDir()
	_, err := image.DockerBuildx{Run: f, WorkDir: work, Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.EqualError(t, err, "image env is over 64 KiB")
	assert.Equal(t, 0, countPrefix(f.Calls, "docker run --rm --network none --entrypoint cat"), "refused before the os-release read")
	assert.NoDirExists(t, filepath.Join(work, "provision"))

	// Each entry counts one byte beyond its length: two entries whose
	// lengths sum to 64 KiB less one are over, one byte shorter is not.
	f = &run.Fake{Outputs: map[string]string{
		"docker image inspect":                            envConfig(t, "A=a", "B="+strings.Repeat("x", image.MaxImageEnv-3-2-1)),
		"docker run --rm --network none --entrypoint cat": osRelease,
	}}
	_, err = image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.EqualError(t, err, "image env is over 64 KiB")

	f = &run.Fake{Outputs: map[string]string{
		"docker image inspect":                            envConfig(t, "A=a", "B="+strings.Repeat("x", image.MaxImageEnv-3-2-2)),
		"docker run --rm --network none --entrypoint cat": osRelease,
	}}
	info, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.NoError(t, err, "exactly 64 KiB is allowed")
	assert.Len(t, info.Env, 2)
}

// TestBuildRefusesHugeEnvBeforeUserLookup pins the order: an Env over the
// bound fails before a numeric user is resolved with getent.
func TestBuildRefusesHugeEnvBeforeUserLookup(t *testing.T) {
	cfg, err := json.Marshal(struct {
		User       string
		Env        []string
		WorkingDir string
	}{User: "1001", Env: []string{"A=" + strings.Repeat("x", image.MaxImageEnv-2)}})
	require.NoError(t, err)
	f := &run.Fake{Outputs: map[string]string{
		"docker image inspect":                               string(cfg) + "\n",
		"docker run --rm --network none --entrypoint getent": "dev:x:1001:1001::/home/dev:/bin/sh\n",
		"docker run --rm --network none --entrypoint cat":    osRelease,
	}}
	_, err = image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.EqualError(t, err, "image env is over 64 KiB")
	assert.Equal(t, 0, countPrefix(f.Calls, "docker run --rm --network none --entrypoint getent"), "refused before the user lookup")
}

func TestBuildInspectFailure(t *testing.T) {
	f := &run.Fake{
		Outputs: map[string]string{"docker run --rm --network none --entrypoint cat": osRelease},
		Fail:    map[string]error{"docker image inspect": errors.New("exit status 1")},
	}
	work := t.TempDir()
	_, err := image.DockerBuildx{Run: f, WorkDir: work, Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.EqualError(t, err, "read image config: exit status 1")
	assert.Equal(t, 0, countPrefix(f.Calls, "docker run --rm --network none --entrypoint cat"))
	assert.NoDirExists(t, filepath.Join(work, "provision"))

	f = &run.Fake{Outputs: map[string]string{"docker image inspect": "1001\n", "docker run --rm --network none --entrypoint cat": osRelease}}
	_, err = image.DockerBuildx{Run: f, WorkDir: work, Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "read image config: json: cannot unmarshal number"), err.Error())
	assert.Equal(t, 0, countPrefix(f.Calls, "docker run --rm --network none --entrypoint cat"))
	assert.NoDirExists(t, filepath.Join(work, "provision"))
}

func TestBuildStopsWhenUserStageFails(t *testing.T) {
	f := &run.Fake{Fail: map[string]error{"docker buildx build --builder default --load": errors.New("boom")}, Outputs: map[string]string{"docker image inspect": plainConfig, "docker run --rm --network none --entrypoint cat": osRelease}}
	_, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.ErrorContains(t, err, "boom")
	assert.Len(t, f.Calls, 1)
}

func TestBuildRequiresAgent(t *testing.T) {
	f := &run.Fake{Outputs: map[string]string{"docker image inspect": plainConfig, "docker run --rm --network none --entrypoint cat": osRelease}}
	_, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir()}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	assert.ErrorIs(t, err, image.ErrNoAgent)
	assert.Empty(t, f.Calls, "checked before docker runs")
}

func TestBuildFailsWhenAgentMissing(t *testing.T) {
	f := &run.Fake{Outputs: map[string]string{"docker image inspect": plainConfig, "docker run --rm --network none --entrypoint cat": osRelease}}
	_, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: "/nonexistent/hvm-agent"}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.Error(t, err)
	assert.ErrorContains(t, err, "hvm-agent")
	assert.ErrorContains(t, err, "no such file")
	assert.Equal(t, []string{"docker buildx build --builder default --load -t t:user -f /src/D /src", "docker image inspect --format {{json .Config}} t:user", "docker run --rm --network none --entrypoint cat t:user /etc/os-release"}, f.Calls,
		"the user stage ran, the provisioning stage did not")
}

func TestBuildReadsDefaultUser(t *testing.T) {
	for in, want := range map[string]string{"": "", "root\n": "root", "vscode\n": "vscode", "vscode:vscode\n": "vscode", "1001:1001\n": "dev", "  1001 \n": "dev"} {
		f := &run.Fake{Outputs: map[string]string{
			"docker image inspect":                               config(in),
			"docker run --rm --network none --entrypoint getent": "dev:x:1001:1001::/home/dev:/bin/sh\n",
			"docker run --rm --network none --entrypoint cat":    osRelease,
		}}
		work := t.TempDir()
		info, err := image.DockerBuildx{Run: f, WorkDir: work, Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
		require.NoError(t, err, in)
		assert.Equal(t, want, info.DefaultUser, "%q", in)
		df, _ := os.ReadFile(filepath.Join(work, "provision", "Dockerfile"))
		assert.Equal(t, image.ProvisionDockerfile(image.Debian(), "t:user", want), string(df), "%q", in)
	}
}

func TestBuildResolvesNumericUser(t *testing.T) {
	f := &run.Fake{Outputs: map[string]string{
		"docker image inspect":                               config("1001\n"),
		"docker run --rm --network none --entrypoint getent": "dev:x:1001:1001::/home/dev:/bin/sh\n",
		"docker run --rm --network none --entrypoint cat":    osRelease,
	}}
	info, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.NoError(t, err)
	assert.Equal(t, "dev", info.DefaultUser)
	assert.Contains(t, f.Calls, "docker run --rm --network none --entrypoint getent t:user passwd 1001")
}

func TestBuildKeepsNumericUserWhenLookupFails(t *testing.T) {
	for name, f := range map[string]*run.Fake{
		"fails": {
			Outputs: map[string]string{"docker image inspect": config("1001\n"), "docker run --rm --network none --entrypoint getent": "dev:x:1001:1001::/home/dev:/bin/sh\n", "docker run --rm --network none --entrypoint cat": osRelease},
			Fail:    map[string]error{"docker run --rm --network none --entrypoint getent": errors.New("exit status 2")},
		},
		"empty": {Outputs: map[string]string{"docker image inspect": config("1001\n"), "docker run --rm --network none --entrypoint cat": osRelease}},
	} {
		work := t.TempDir()
		info, err := image.DockerBuildx{Run: f, WorkDir: work, Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
		require.NoError(t, err, name)
		assert.Equal(t, "1001", info.DefaultUser, name)
		df, _ := os.ReadFile(filepath.Join(work, "provision", "Dockerfile"))
		assert.Contains(t, string(df), "getent passwd '1001'", "%s: the provisioning stage decides whether the uid exists", name)
	}
}

func TestBuildLooksUpOnlyNumericUsers(t *testing.T) {
	for _, in := range []string{"", "root\n", "vscode\n", "vscode:1000\n", "1001a\n"} {
		f := &run.Fake{Outputs: map[string]string{"docker image inspect": config(in), "docker run --rm --network none --entrypoint cat": osRelease}}
		_, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
		require.NoError(t, err, in)
		for _, c := range f.Calls {
			assert.NotContains(t, c, "--entrypoint getent", "%q", in)
		}
	}
}

func TestBuildWritesKeyFiles(t *testing.T) {
	work := t.TempDir()
	_, err := image.DockerBuildx{Run: &run.Fake{Outputs: map[string]string{"docker image inspect": plainConfig, "docker run --rm --network none --entrypoint cat": osRelease}}, WorkDir: work, Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.NoError(t, err)
	for name, want := range map[string]struct {
		content string
		mode    os.FileMode
	}{
		"hvm.conf":                 {"ListenAddress 127.0.0.1\nHostKey /etc/ssh/ssh_host_ed25519_key\nPasswordAuthentication no\nKbdInteractiveAuthentication no\nPermitRootLogin prohibit-password\nAuthorizedKeysFile /etc/ssh/authorized_keys.d/%u\n", 0o644},
		"ssh_host_ed25519_key":     {"PRIV\n", 0o600},
		"ssh_host_ed25519_key.pub": {"ssh-ed25519 HOST\n", 0o644},
		"authorized_key":           {"ssh-ed25519 OWNER\n", 0o644},
		"hvm-secrets.sh":           {string(image.SecretsProfile), 0o644},
		"hvm-env.sh":               {string(image.EnvProfile), 0o644},
	} {
		b, err := os.ReadFile(filepath.Join(work, "provision", name))
		require.NoError(t, err, name)
		assert.Equal(t, want.content, string(b), name)
		info, _ := os.Stat(filepath.Join(work, "provision", name))
		assert.Equal(t, want.mode, info.Mode().Perm(), name)
	}
}

func TestBuildRequiresKeys(t *testing.T) {
	f := &run.Fake{Outputs: map[string]string{"docker image inspect": plainConfig, "docker run --rm --network none --entrypoint cat": osRelease}}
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
		f := &run.Fake{Outputs: map[string]string{"docker image inspect": config("1000\n"), "docker run --rm --network none --entrypoint getent": out, "docker run --rm --network none --entrypoint cat": osRelease}}
		info, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
		require.NoError(t, err, out)
		assert.Equal(t, want, info.DefaultUser, "%q", out)
	}
	f := &run.Fake{Outputs: map[string]string{"docker image inspect": config("1000\n"), "docker run --rm --network none --entrypoint getent": strings.Repeat("a", 32) + ":x:1000:1000::/:/bin/sh\n", "docker run --rm --network none --entrypoint cat": osRelease}}
	info, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.NoError(t, err)
	assert.Equal(t, strings.Repeat("a", 32), info.DefaultUser, "32 bytes is the limit")
}

// TestBuildProvisioningFailureNamesHVMLine pins that a failed provisioning
// stage is named by the hvm: line it printed, found behind BuildKit's
// "#14 0.456 " prefix and cut at its line end, with the runner's error
// still wrapped.
func TestBuildProvisioningFailureNamesHVMLine(t *testing.T) {
	// The tail as buildx prints it: the step header and the summary echo the
	// Dockerfile's own echo 'hvm: ...' source; only the printed line carries
	// a timestamp prefix.
	boom := errors.New("exit status 1: #14 [10/13] RUN u=$(getent passwd '1001') || { echo 'hvm: default user \"1001\" does not exist in the image' >&2; exit 1; }\n" +
		"#14 0.215 hvm: default user \"1001\" does not exist in the image\n" +
		"#14 ERROR: process \"/bin/sh -c u=$(getent passwd '1001') || { echo 'hvm: default user \\\"1001\\\" does not exist in the image' >&2; exit 1; }\" did not complete successfully: exit code: 1\n" +
		"------\n > [10/13] RUN u=$(getent passwd '1001') || { echo 'hvm: default user \"1001\" does not exist in the image' >&2; exit 1; }:\n0.215 hvm: default user \"1001\" does not exist in the image\n------")
	f := &run.Fake{
		Outputs: map[string]string{"docker image inspect": plainConfig, "docker run --rm --network none --entrypoint cat": osRelease},
		Fail:    map[string]error{"docker buildx build --builder default --output": boom},
	}
	_, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.Error(t, err)
	assert.Equal(t, `build provisioning layer: default user "1001" does not exist in the image`, err.Error())
	assert.ErrorIs(t, err, boom)
}

// TestBuildProvisioningFailureSkipsEchoedSource pins that a tail that opens
// inside an earlier step's echoed `echo 'hvm: ...'` source still names the
// printed line, not the source.
func TestBuildProvisioningFailureSkipsEchoedSource(t *testing.T) {
	boom := errors.New("exit status 1: sshd_config lacks Include /etc/ssh/sshd_config.d' >&2; exit 1; }; }  && systemctl enable ssh\n" +
		"#14 0.215 hvm: default user \"1001\" does not exist in the image\n#14 ERROR: process did not complete successfully")
	f := &run.Fake{
		Outputs: map[string]string{"docker image inspect": plainConfig, "docker run --rm --network none --entrypoint cat": osRelease},
		Fail:    map[string]error{"docker buildx build --builder default --output": boom},
	}
	_, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.Error(t, err)
	assert.Equal(t, `build provisioning layer: default user "1001" does not exist in the image`, err.Error())
}

// TestBuildProvisioningFailureWithoutHVMLine pins that a failure with no
// hvm: text keeps the runner's full error.
func TestBuildProvisioningFailureWithoutHVMLine(t *testing.T) {
	boom := errors.New("exit status 1: #6 ERROR: apt-get failed")
	f := &run.Fake{
		Outputs: map[string]string{"docker image inspect": plainConfig, "docker run --rm --network none --entrypoint cat": osRelease},
		Fail:    map[string]error{"docker buildx build --builder default --output": boom},
	}
	_, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
	require.Error(t, err)
	assert.Equal(t, "build provisioning layer: exit status 1: #6 ERROR: apt-get failed", err.Error())
	assert.ErrorIs(t, err, boom)
}

// secretsReq returns a keyed request for tag t with the secrets A=one and
// B=two.
func secretsReq() image.BuildRequest {
	return keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar",
		Secrets: []image.BuildSecret{{Name: "A", Value: []byte("one")}, {Name: "B", Value: []byte("two")}}})
}

func TestBuildPassesSecretsAndCacheFlags(t *testing.T) {
	f := &run.Fake{Outputs: map[string]string{"docker image inspect": plainConfig, "docker run --rm --network none --entrypoint cat": osRelease}}
	work := t.TempDir()
	req := secretsReq()
	_, err := image.DockerBuildx{Run: f, WorkDir: work, Agent: agentFile(t)}.Build(ctx, req)
	require.NoError(t, err)
	secrets := filepath.Join(work, "secrets")
	require.Len(t, f.Calls, 4)
	assert.Equal(t, "docker buildx build --builder default --load -t t:user -f /src/D"+
		" --secret id=A,src="+filepath.Join(secrets, "A")+
		" --secret id=B,src="+filepath.Join(secrets, "B")+
		" /src", f.Calls[0])
	assert.Equal(t, "docker buildx build --builder default --output type=tar,dest=/o.tar "+filepath.Join(work, "provision"), f.Calls[3],
		"the provisioning build gets neither the secrets nor the cache flags")
	assert.NoDirExists(t, secrets)

	f = &run.Fake{Outputs: map[string]string{"docker image inspect": plainConfig, "docker run --rm --network none --entrypoint cat": osRelease}}
	work = t.TempDir()
	req = secretsReq()
	req.Secrets = req.Secrets[:1]
	req.NoCache = true
	_, err = image.DockerBuildx{Run: f, WorkDir: work, Agent: agentFile(t)}.Build(ctx, req)
	require.NoError(t, err)
	require.Len(t, f.Calls, 4)
	assert.Equal(t, "docker buildx build --builder default --load -t t:user -f /src/D"+
		" --secret id=A,src="+filepath.Join(work, "secrets", "A")+" --no-cache /src", f.Calls[0])
	assert.Equal(t, "docker buildx build --builder default --output type=tar,dest=/o.tar "+filepath.Join(work, "provision"), f.Calls[3])
	assert.NoDirExists(t, filepath.Join(work, "secrets"))

	f = &run.Fake{Outputs: map[string]string{"docker image inspect": plainConfig, "docker run --rm --network none --entrypoint cat": osRelease}}
	work = t.TempDir()
	req = secretsReq()
	req.SSH = []string{"B", "default"}
	req.NoCacheStages = []string{"tokens", "final"}
	_, err = image.DockerBuildx{Run: f, WorkDir: work, Agent: agentFile(t)}.Build(ctx, req)
	require.NoError(t, err)
	secrets = filepath.Join(work, "secrets")
	require.Len(t, f.Calls, 4)
	assert.Equal(t, "docker buildx build --builder default --load -t t:user -f /src/D"+
		" --secret id=A,src="+filepath.Join(secrets, "A")+
		" --secret id=B,src="+filepath.Join(secrets, "B")+
		" --ssh B="+filepath.Join(secrets, "B")+
		" --no-cache-filter=tokens --no-cache-filter=final /src", f.Calls[0],
		"no --ssh default= since no secret is named default, the filters after the ssh flag")
	assert.Equal(t, "docker buildx build --builder default --output type=tar,dest=/o.tar "+filepath.Join(work, "provision"), f.Calls[3])
	assert.NoDirExists(t, secrets)

	f = &run.Fake{Outputs: map[string]string{"docker image inspect": plainConfig, "docker run --rm --network none --entrypoint cat": osRelease}}
	work = t.TempDir()
	req.NoCache = true
	_, err = image.DockerBuildx{Run: f, WorkDir: work, Agent: agentFile(t)}.Build(ctx, req)
	require.NoError(t, err)
	secrets = filepath.Join(work, "secrets")
	require.Len(t, f.Calls, 4)
	assert.Equal(t, "docker buildx build --builder default --load -t t:user -f /src/D"+
		" --secret id=A,src="+filepath.Join(secrets, "A")+
		" --secret id=B,src="+filepath.Join(secrets, "B")+
		" --ssh B="+filepath.Join(secrets, "B")+" --no-cache /src", f.Calls[0],
		"NoCache wins over the stage filter")
	assert.Equal(t, "docker buildx build --builder default --output type=tar,dest=/o.tar "+filepath.Join(work, "provision"), f.Calls[3])
	assert.NoDirExists(t, secrets)
}

func TestBuildReportsLeftoverSecrets(t *testing.T) {
	image.SetRemoveAll(t, func(string) error { return errors.New("boom") })

	f := &run.Fake{Outputs: map[string]string{"docker image inspect": plainConfig, "docker run --rm --network none --entrypoint cat": osRelease}}
	info, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, secretsReq())
	require.EqualError(t, err, "build user image: remove build secrets: boom")
	assert.Equal(t, image.BuildInfo{}, info)
	require.Len(t, f.Calls, 4)
	assert.True(t, strings.HasPrefix(f.Calls[3], "docker buildx build --builder default --output "),
		"the provisioning build still ran")

	f = &run.Fake{
		Outputs: map[string]string{"docker image inspect": plainConfig, "docker run --rm --network none --entrypoint cat": osRelease},
		Fail:    map[string]error{"docker buildx build --builder default --load": errors.New("bang")},
	}
	_, err = image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, secretsReq())
	require.Error(t, err)
	assert.ErrorContains(t, err, "bang")
	assert.ErrorContains(t, err, "remove build secrets: boom")
}

// peekRunner delegates to a run.Fake and, on the first docker buildx build,
// records the content and mode of the secret file at path and the mode of
// its directory.
type peekRunner struct {
	*run.Fake
	path              string
	seen              bool
	content           string
	fileMode, dirMode os.FileMode
	err               error
}

func (p *peekRunner) Run(ctx context.Context, name string, args ...string) error {
	if !p.seen && name == "docker" && len(args) > 1 && args[0] == "buildx" && args[1] == "build" {
		p.seen = true
		b, err := os.ReadFile(p.path)
		if err != nil {
			p.err = err
		}
		p.content = string(b)
		if fi, err := os.Stat(p.path); err == nil {
			p.fileMode = fi.Mode().Perm()
		}
		if di, err := os.Stat(filepath.Dir(p.path)); err == nil {
			p.dirMode = di.Mode().Perm()
		}
	}
	return p.Fake.Run(ctx, name, args...)
}

func TestBuildSecretFilesExistDuringTheBuild(t *testing.T) {
	work := t.TempDir()
	p := &peekRunner{Fake: &run.Fake{Outputs: map[string]string{"docker image inspect": plainConfig, "docker run --rm --network none --entrypoint cat": osRelease}},
		path: filepath.Join(work, "secrets", "A")}
	_, err := image.DockerBuildx{Run: p, WorkDir: work, Agent: agentFile(t)}.Build(ctx, secretsReq())
	require.NoError(t, err)
	require.True(t, p.seen)
	require.NoError(t, p.err)
	assert.Equal(t, "one", p.content)
	assert.Equal(t, os.FileMode(0o600), p.fileMode)
	assert.Equal(t, os.FileMode(0o700), p.dirMode)
	assert.NoDirExists(t, filepath.Join(work, "secrets"))
}

func TestBuildRemovesSecretsAfterFailure(t *testing.T) {
	for _, prefix := range []string{
		"docker buildx build --builder default --load",
		"docker buildx build --builder default --output",
	} {
		f := &run.Fake{
			Outputs: map[string]string{"docker image inspect": plainConfig, "docker run --rm --network none --entrypoint cat": osRelease},
			Fail:    map[string]error{prefix: errors.New("boom")},
		}
		work := t.TempDir()
		_, err := image.DockerBuildx{Run: f, WorkDir: work, Agent: agentFile(t)}.Build(ctx, secretsReq())
		require.ErrorContains(t, err, "boom", prefix)
		assert.NoDirExists(t, filepath.Join(work, "secrets"), prefix)
	}
}

func TestBuildSecretWriteFailure(t *testing.T) {
	// A WorkDir that is a regular file: the secrets directory under it
	// cannot be made, even as root.
	work := filepath.Join(t.TempDir(), "work")
	require.NoError(t, os.WriteFile(work, nil, 0o600))
	f := &run.Fake{Outputs: map[string]string{"docker image inspect": plainConfig, "docker run --rm --network none --entrypoint cat": osRelease}}
	_, err := image.DockerBuildx{Run: f, WorkDir: work, Agent: agentFile(t)}.Build(ctx, secretsReq())
	require.ErrorContains(t, err, "write build secrets:")
	assert.Empty(t, f.Calls, "no docker command runs")
}

// TestHvmLine pins which lines of a failed buildx run's text name the
// provisioning stage's message: a timestamped hvm: line, cut before a CR,
// the last line without a newline included; never an empty message or the
// Dockerfile's own echo source.
func TestHvmLine(t *testing.T) {
	for _, c := range []struct {
		text, want string
		ok         bool
	}{
		{"0.215 hvm: boom\r\n", "boom", true},
		{"#3 0.215 hvm: \n", "", false},
		{"#3 [2/2] RUN true\n#3 DONE 0.1s\n0.215 hvm: last line", "last line", true},
		{"echo 'hvm: x'\n", "", false},
	} {
		msg, ok := image.HvmLine(errors.New(c.text))
		assert.Equal(t, c.ok, ok, "%q", c.text)
		assert.Equal(t, c.want, msg, "%q", c.text)
	}
}
