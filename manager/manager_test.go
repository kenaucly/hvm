package manager_test

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/guest/guesttest"
	"github.com/kenaucly/hvm/internal/run"
	. "github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/storage/storagetest"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm"
	"github.com/kenaucly/hvm/vmm/fcapi/fcapitest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var ctx = context.Background()

// seqRunner is a run.Fake whose "systemctl show" output follows a script:
// each call takes the next entry, and the last entry repeats. A "systemctl kill"
// call replaces the script with afterKill. A "tar" call copies tree, when
// set, into the directory after its -C, standing in for the extracted image;
// files are hard-linked, so a large sparse file in tree costs nothing.
// A "truncate -s" call that succeeds resizes its file, as the real one does,
// and an "mkfs.ext4" or "resize2fs" call that succeeds leaves a superblock
// describing a filesystem as large as its file.
// A "systemctl show" call for a unit that units has an entry for answers
// that entry instead of taking from the script.
// A Run call is passed to onRun, when set, before it is recorded; onRun runs
// under the runner's lock and must not call the runner. All methods are
// goroutine-safe.
type seqRunner struct {
	mu        sync.Mutex
	fake      run.Fake
	show      []string
	units     map[string]string // "systemctl show" output by unit, ahead of show
	afterKill string
	tree      string
	onRun     func(ctx context.Context, call string)
}

func (r *seqRunner) Run(ctx context.Context, name string, args ...string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if strings.HasPrefix(joinCall(name, args), "systemctl kill") && r.afterKill != "" {
		r.show = []string{r.afterKill}
	}
	if r.onRun != nil {
		r.onRun(ctx, joinCall(name, args))
	}
	if err := r.fake.Run(ctx, name, args...); err != nil {
		return err
	}
	if name == "truncate" && len(args) == 3 && args[0] == "-s" {
		n, err := strconv.ParseInt(args[1], 10, 64)
		if err != nil {
			return err
		}
		return os.Truncate(args[2], n)
	}
	if (name == "mkfs.ext4" || name == "resize2fs") && len(args) > 0 {
		// The filesystem fills its file, as after the real tools.
		return fillFS(args[len(args)-1])
	}
	if name == "tar" && r.tree != "" {
		if i := slices.Index(args, "-C"); i >= 0 && i+1 < len(args) {
			return linkTree(args[i+1], r.tree)
		}
	}
	return nil
}

func (r *seqRunner) Output(ctx context.Context, name string, args ...string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out, err := r.fake.Output(ctx, name, args...)
	if err != nil || !strings.HasPrefix(joinCall(name, args), "systemctl show") {
		return out, err
	}
	if len(args) > 0 {
		if unit, ok := r.units[args[len(args)-1]]; ok {
			return []byte(unit), nil
		}
	}
	if len(r.show) == 0 {
		return out, err
	}
	next := r.show[0]
	if len(r.show) > 1 {
		r.show = r.show[1:]
	}
	return []byte(next), nil
}

// fillFS writes a superblock into the image at path describing a filesystem
// as large as the file.
func fillFS(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	return storagetest.WriteSuperblock(path, info.Size())
}

// calls returns a copy of every call recorded so far.
func (r *seqRunner) calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.fake.Calls...)
}

// fail makes every later call starting with prefix return err.
func (r *seqRunner) fail(prefix string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fake.Fail == nil {
		r.fake.Fail = map[string]error{}
	}
	r.fake.Fail[prefix] = err
}

// output makes every later Output call starting with prefix return value.
func (r *seqRunner) output(prefix, value string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fake.Outputs == nil {
		r.fake.Outputs = map[string]string{}
	}
	r.fake.Outputs[prefix] = value
}

// showUnit makes every later "systemctl show" call for unit answer out.
func (r *seqRunner) showUnit(unit, out string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.units == nil {
		r.units = map[string]string{}
	}
	r.units[unit] = out
}

// linkTree recreates the tree at src under dst, directories with their
// modes, each regular file hard-linked, or copied where the link fails across
// filesystems, and each symlink with its target as it is.
func linkTree(dst, src string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
			return os.Chmod(target, info.Mode().Perm())
		case d.Type().IsRegular():
			if os.Link(p, target) == nil {
				return nil
			}
			return copyFile(target, p, info.Mode().Perm())
		case d.Type()&fs.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		default:
			return fmt.Errorf("linkTree: %s is not a directory, regular file or symlink", p)
		}
	})
}

// copyFile copies the regular file src to a new file dst with mode perm.
func copyFile(dst, src string, perm fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func joinCall(name string, args []string) string {
	return strings.Join(append([]string{name}, args...), " ")
}

const (
	showActive  = "LoadState=loaded\nActiveState=active\nSubState=running\nMainPID=4242\nExecMainStatus=0\nResult=success\n"
	showExited0 = "LoadState=not-found\nActiveState=inactive\nSubState=dead\nMainPID=0\nExecMainStatus=0\nResult=success\n"
	showFailed1 = "LoadState=loaded\nActiveState=failed\nSubState=failed\nMainPID=0\nExecMainStatus=1\nResult=exit-code\n"
	showKilled  = "LoadState=loaded\nActiveState=failed\nSubState=failed\nMainPID=0\nExecMainStatus=9\nResult=signal\n"
)

// fakeMem scripts the host's memory for a fixture. avail, anon and each
// entry of anonByPid are sequences whose last entry repeats; an empty one
// answers 1 << 20 and 0.
type fakeMem struct {
	mu        sync.Mutex
	total     int
	avail     []int         // successive HostMemory answers, MiB
	anon      []int         // successive ProcessMemory answers, MiB
	anonByPid map[int][]int // successive ProcessMemory answers for a pid, ahead of anon
	pids      []int         // every pid ProcessMemory was asked about
}

// host answers Config.HostMemory with total and the next avail entry.
func (m *fakeMem) host() (int, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.total, nextAnswer(&m.avail, 1<<20), nil
}

// process answers Config.ProcessMemory with the next anonByPid entry for
// pid when it has one, else the next anon entry, recording pid.
func (m *fakeMem) process(pid int) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pids = append(m.pids, pid)
	if seq, ok := m.anonByPid[pid]; ok {
		v := nextAnswer(&seq, 0)
		m.anonByPid[pid] = seq
		return v, nil
	}
	return nextAnswer(&m.anon, 0), nil
}

// nextAnswer takes the first entry of *seq, leaving the last one in place
// so that it repeats, and returns empty when *seq has none.
func nextAnswer(seq *[]int, empty int) int {
	if len(*seq) == 0 {
		return empty
	}
	v := (*seq)[0]
	if len(*seq) > 1 {
		*seq = (*seq)[1:]
	}
	return v
}

type fixture struct {
	m      *Manager
	st     *store.Store
	r      *seqRunner
	rec    *fcapitest.Server
	agent  *guesttest.Server // the guest agent the VsockSocket hook points at
	mem    *fakeMem          // the host's memory the HostMemory and ProcessMemory hooks answer
	data   string            // DataDir
	chroot string            // ChrootBase
	db     string            // the store's database file
	cfg    Config
}

// newFixture builds a Manager over a real store and temp directories, with
// every host command going to one seqRunner and the Firecracker API to a
// recorder answering 200, and the guest's vsock to an agent answering Hello.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	return newFixtureWithRecorder(t, fcapitest.NewRecorder(t, 200))
}

// newFixtureWithRecorder is newFixture with rec as the Firecracker API.
func newFixtureWithRecorder(t *testing.T, rec *fcapitest.Server) *fixture {
	t.Helper()
	db := filepath.Join(t.TempDir(), "hvmd.db")
	st, err := store.Open(db)
	require.NoError(t, err)
	t.Cleanup(func() { st.Close() })
	kernel := filepath.Join(t.TempDir(), "vmlinux")
	require.NoError(t, os.WriteFile(kernel, []byte{0}, 0o644))
	agent := filepath.Join(t.TempDir(), "hvm-agent")
	require.NoError(t, os.WriteFile(agent, []byte("AGENT"), 0o700))
	f := &fixture{st: st, r: &seqRunner{}, rec: rec, mem: &fakeMem{}, data: t.TempDir(), chroot: t.TempDir(), db: db}
	f.r.output("docker image inspect", `{"User":"","Env":null,"WorkingDir":""}`)
	f.r.output("docker run --rm --network none --entrypoint cat", "ID=ubuntu\nID_LIKE=debian\n")
	f.agent = guesttest.Mounting(t, wire.Hello{Protocol: wire.Protocol, Version: "test"})
	f.cfg = Config{
		DataDir:            f.data,
		Kernel:             kernel,
		Firecracker:        "/opt/hvm/bin/firecracker",
		Jailer:             "/opt/hvm/bin/jailer",
		FirecrackerVersion: "Firecracker v1.17.0",
		ChrootBase:         f.chroot,
		Agent:              agent,
		MaxContext:         1 << 20,
		PollInterval:       50 * time.Millisecond,
		NewRunner:          func(io.Writer) run.Runner { return f.r },
		APISocket:          func(*vmm.Jail) string { return rec.Socket },
		// f.agent is read at call time, so withAgent needs no new Manager.
		VsockSocket:   func(*vmm.Jail, int) (string, int) { return f.agent.Socket, os.Getuid() },
		HostMemory:    f.mem.host,
		ProcessMemory: f.mem.process,
	}
	f.m = New(f.cfg, st)
	return f
}

// imageConfig returns a docker image inspect {{json .Config}} answer whose
// User is user, with no Env and no WorkingDir.
func imageConfig(user string) string {
	u, _ := json.Marshal(user)
	return `{"User":` + string(u) + `,"Env":null,"WorkingDir":""}`
}

// withAgent points the fixture's vsock at srv for the starts that follow.
func (f *fixture) withAgent(t *testing.T, srv *guesttest.Server) {
	t.Helper()
	f.agent = srv
}

// cfgWith returns a copy of the fixture's Config with fn applied.
func (f *fixture) cfgWith(fn func(*Config)) Config {
	cfg := f.cfg
	fn(&cfg)
	return cfg
}

// create calls m.Create for owner/name with contextTar and io.Discard. storage.MakeExt4 creates the
// sparse rootfs.ext4 itself before running the (fake) mkfs, so the file exists for PrepareJail to link.
func (f *fixture) create(t *testing.T, owner int, name string) api.Workspace {
	t.Helper()
	w, err := f.m.Create(ctx, owner, api.CreateSpec{Name: name}, contextTar(t), io.Discard)
	require.NoError(t, err)
	return w
}

// createWithData is create with a data disk of gib GiB mounted at mount.
func (f *fixture) createWithData(t *testing.T, owner int, name, mount string, gib int) api.Workspace {
	t.Helper()
	w, err := f.m.Create(ctx, owner, api.CreateSpec{Name: name, Data: &api.DataSpec{Mount: mount, SizeGiB: api.Int(gib)}}, contextTar(t), io.Discard)
	require.NoError(t, err)
	return w
}

// createWithSecrets is create with the secrets list.
func (f *fixture) createWithSecrets(t *testing.T, owner int, name string, list []api.Secret) api.Workspace {
	t.Helper()
	w, err := f.m.Create(ctx, owner, api.CreateSpec{Name: name, Secrets: list}, contextTar(t), io.Discard)
	require.NoError(t, err)
	return w
}

// storeRow returns the store's row for workspace id.
func storeRow(t *testing.T, f *fixture, id string) store.Workspace {
	t.Helper()
	w, err := f.st.GetByID(ctx, id)
	require.NoError(t, err)
	return w
}

// contextTar returns a tar with Dockerfile.hvm containing "FROM ubuntu:24.04\n".
func contextTar(t *testing.T) io.Reader {
	t.Helper()
	return contextTarWith(t, "Dockerfile.hvm")
}

// contextTarWith is contextTar with the Dockerfile at name, parent directories included.
func contextTarWith(t *testing.T, name string) io.Reader {
	t.Helper()
	return contextTarWithDockerfile(t, name, "FROM ubuntu:24.04\n")
}

// contextTarWithDockerfile is contextTarWith with the Dockerfile holding
// content.
func contextTarWithDockerfile(t *testing.T, name, content string) io.Reader {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	var dirs []string
	for d := path.Dir(name); d != "."; d = path.Dir(d) {
		dirs = append([]string{d}, dirs...)
	}
	for _, d := range dirs {
		require.NoError(t, tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: d + "/", Mode: 0o755}))
	}
	writeFile(t, tw, name, content)
	require.NoError(t, tw.Close())
	return &buf
}

// tarWithEntry returns a tar holding one regular file called name, used for a hostile context.
func tarWithEntry(t *testing.T, name string) io.Reader {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	writeFile(t, tw, name, "x")
	require.NoError(t, tw.Close())
	return &buf
}

func writeFile(t *testing.T, tw *tar.Writer, name, content string) {
	t.Helper()
	require.NoError(t, tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(content))}))
	_, err := tw.Write([]byte(content))
	require.NoError(t, err)
}

func TestGetListsSecretsInNameOrder(t *testing.T) {
	f := newFixture(t)
	f.createWithSecrets(t, 1000, "demo", []api.Secret{
		{Name: "TOKEN", Export: true, Value: []byte("t")},
		{Name: "DEPLOY_KEY", Value: []byte("k")},
	})
	got, err := f.m.Get(ctx, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, []api.SecretInfo{{Name: "DEPLOY_KEY"}, {Name: "TOKEN", Export: true}}, got.Secrets)
	js, err := json.Marshal(got)
	require.NoError(t, err)
	assert.NotContains(t, string(js), `"value"`)
}

func TestGetWithoutSecretsMarshalsEmptyList(t *testing.T) {
	f := newFixture(t)
	f.create(t, 1000, "demo")
	got, err := f.m.Get(ctx, 1000, "demo")
	require.NoError(t, err)
	js, err := json.Marshal(got)
	require.NoError(t, err)
	assert.Contains(t, string(js), `"secrets":[]`)
	list, err := f.m.List(ctx, 1000, false)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.NotNil(t, list[0].Secrets)
}

func TestGetShowsHooksAndCreatePending(t *testing.T) {
	f := newFixture(t)
	hooks := api.Hooks{OnCreate: []string{"make setup"}, OnStart: []string{"make serve"}, OnSecrets: []string{"reload"}}
	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Hooks: hooks}, contextTar(t), io.Discard)
	require.NoError(t, err)
	assert.Equal(t, hooks, w.Hooks)
	assert.True(t, w.CreatePending)
	require.NoError(t, f.st.SetCreatePending(ctx, w.ID, false))
	got, err := f.m.Get(ctx, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, hooks, got.Hooks)
	assert.False(t, got.CreatePending)
	js, err := json.Marshal(got)
	require.NoError(t, err)
	assert.Contains(t, string(js), `"hooks":{"on_create":["make setup"],"on_start":["make serve"],"on_secrets":["reload"]}`)
	assert.Contains(t, string(js), `"create_pending":false`)
}
