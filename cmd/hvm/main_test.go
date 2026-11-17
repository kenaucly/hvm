package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var ctx = context.Background()

// noEnv is a getenv with nothing set.
func noEnv(string) string { return "" }

// stubServer starts an http.Server on a Unix socket under t.TempDir() with h
// and returns the socket's path (helper duplicated from the client tests,
// kept local).
func stubServer(t *testing.T, h http.Handler) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hvmd.sock")
	ln, err := net.Listen("unix", path)
	require.NoError(t, err)
	srv := &http.Server{Handler: h}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	t.Cleanup(func() {
		assert.NoError(t, srv.Close())
		assert.ErrorIs(t, <-done, http.ErrServerClosed)
	})
	return path
}

// tarNames returns the names of the entries of the tar stream r.
func tarNames(t *testing.T, r io.Reader) []string {
	t.Helper()
	var names []string
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return names
		}
		require.NoError(t, err)
		names = append(names, h.Name)
	}
}

// longGrace makes interruptGrace 5 s until t ends, so a test that must not
// wait for it fails by seconds when it does.
func longGrace(t *testing.T) {
	t.Helper()
	orig := interruptGrace
	interruptGrace = 5 * time.Second
	t.Cleanup(func() { interruptGrace = orig })
}

// fakeUID makes getuid return uid until t ends.
func fakeUID(t *testing.T, uid int) {
	t.Helper()
	orig := getuid
	getuid = func() int { return uid }
	t.Cleanup(func() { getuid = orig })
}

// lsMux serves GET /v1/workspaces with demo and big, owned by 1000 and 1001.
func lsMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]api.Workspace{
			{Name: "demo", OwnerUID: 1000, State: "running", Address: "172.16.0.2/30", VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10},
			{Name: "big", OwnerUID: 1001, State: "stopped", Address: "172.16.0.6/30", VCPUs: 8, MemoryMiB: 16384, DiskGiB: 100},
		})
	})
	return mux
}

// lsWithOwner is what ls prints for lsMux's workspaces with the OWNER column.
const lsWithOwner = "NAME  STATE    ADDRESS        VCPUS  MEMORY     DISK     OWNER\n" +
	"demo  running  172.16.0.2/30  2      2048 MiB   10 GiB   1000\n" +
	"big   stopped  172.16.0.6/30  8      16384 MiB  100 GiB  1001\n"

func TestLsTable(t *testing.T) {
	fakeUID(t, 1000)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]api.Workspace{
			{Name: "demo", OwnerUID: 1000, State: "running", Address: "172.16.0.2/30", VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10},
			{Name: "big", OwnerUID: 1001, State: "stopped", Address: "172.16.0.6/30", VCPUs: 8, MemoryMiB: 16384, DiskGiB: 100},
			{Name: "data", OwnerUID: 1000, State: "stopped", Address: "172.16.0.9/30", VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10, DataMount: "/home", DataGiB: 20},
		})
	})
	var out, errb bytes.Buffer
	code := run(ctx, []string{"--socket", stubServer(t, mux), "ls"}, &out, &errb, noEnv)
	require.Equal(t, 0, code, errb.String())
	want := "NAME  STATE    ADDRESS        VCPUS  MEMORY     DISK\n" +
		"demo  running  172.16.0.2/30  2      2048 MiB   10 GiB\n" +
		"big   stopped  172.16.0.6/30  8      16384 MiB  100 GiB\n" +
		"data  stopped  172.16.0.9/30  2      2048 MiB   10+20 GiB\n"
	assert.Equal(t, want, out.String())
	assert.Empty(t, errb.String())
}

// Root sees every user's workspaces, so the OWNER column is shown.
func TestLsShowsOwnerAsRoot(t *testing.T) {
	fakeUID(t, 0)
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"--socket", stubServer(t, lsMux()), "ls"}, &out, &errb, noEnv), errb.String())
	assert.Equal(t, lsWithOwner, out.String())
	assert.Empty(t, errb.String())
}

func TestWriteTableWithoutOwner(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, writeTable(&out, []api.Workspace{
		{Name: "demo", OwnerUID: 1000, State: "running", Address: "172.16.0.2/30", VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10},
		{Name: "data", OwnerUID: 1000, State: "stopped", Address: "172.16.0.6/30", VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10, DataMount: "/home", DataGiB: 20},
	}, false))
	assert.Equal(t, "NAME  STATE    ADDRESS        VCPUS  MEMORY    DISK\n"+
		"demo  running  172.16.0.2/30  2      2048 MiB  10 GiB\n"+
		"data  stopped  172.16.0.6/30  2      2048 MiB  10+20 GiB\n", out.String())
}

func TestCreatePacksContextAndStreamsLog(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "hvm.yaml"), []byte("name: demo\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Dockerfile.hvm"), []byte("FROM ubuntu:24.04\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".dockerignore"), []byte("*.log\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "junk.log"), nil, 0o644))
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		mr, _ := r.MultipartReader()
		p, _ := mr.NextPart()
		var cs api.CreateSpec
		json.NewDecoder(p).Decode(&cs)
		assert.Equal(t, api.CreateSpec{Name: "demo", Dockerfile: "Dockerfile.hvm", Resources: api.Resources{VCPUs: api.Int(2), MemoryMiB: api.Int(2048), DiskGiB: api.Int(10)}}, cs, "no dns: hvmd fills its default")
		p, _ = mr.NextPart()
		assert.ElementsMatch(t, []string{"Dockerfile.hvm", ".dockerignore"}, tarNames(t, p))
		io.WriteString(w, "{\"log\":\"#1 FROM ubuntu:24.04\"}\n{\"workspace\":{\"name\":\"demo\",\"id\":\"1a2b3c4d5e6f\"}}\n")
	})
	sock := stubServer(t, mux)
	var out, errb bytes.Buffer
	code := run(ctx, []string{"create", "-f", filepath.Join(dir, "hvm.yaml")}, &out, &errb, func(k string) string {
		if k == "HVM_SOCKET" {
			return sock
		}
		return ""
	})
	require.Equal(t, 0, code, errb.String())
	assert.Equal(t, "#1 FROM ubuntu:24.04\ncreated demo (1a2b3c4d5e6f)\n", out.String())
}

// writeDataSpec writes an hvm.yaml for demo with a data disk and its
// Dockerfile.hvm to a new directory and returns the hvm.yaml's path.
func writeDataSpec(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "hvm.yaml"), []byte("name: demo\nresources:\n  disk_gib: 20\ndata:\n  size_gib: 40\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Dockerfile.hvm"), []byte("FROM ubuntu:24.04\n"), 0o644))
	return filepath.Join(dir, "hvm.yaml")
}

// dataSpec is the CreateSpec of writeDataSpec's hvm.yaml.
var dataSpec = api.CreateSpec{
	Name:       "demo",
	Dockerfile: "Dockerfile.hvm",
	Resources:  api.Resources{VCPUs: api.Int(2), MemoryMiB: api.Int(2048), DiskGiB: api.Int(20)},
	Data:       &api.DataSpec{Mount: "/home", SizeGiB: api.Int(40)},
}

func TestBuildSpecFillsData(t *testing.T) {
	path := writeDataSpec(t)
	ws, err := spec.Load(path)
	require.NoError(t, err)
	cs, ctxDir, err := buildSpec(ws)
	require.NoError(t, err)
	assert.Equal(t, dataSpec, cs)
	want, err := filepath.EvalSymlinks(filepath.Dir(path))
	require.NoError(t, err)
	assert.Equal(t, want, ctxDir)
}

// TestCreateSpecCarriesEnvAndWorkdir checks that hvm.yaml's env, its
// values unexpanded, and workdir reach the CreateSpec, and that a file
// without them gives nil and "".
func TestCreateSpecCarriesEnvAndWorkdir(t *testing.T) {
	for name, c := range map[string]struct {
		yaml    string
		env     map[string]string
		workdir string
	}{
		"set":   {"name: demo\nenv:\n  GOPATH: $HOME/go\n  EDITOR: vim\nworkdir: ~/src\n", map[string]string{"GOPATH": "$HOME/go", "EDITOR": "vim"}, "~/src"},
		"unset": {"name: demo\n", nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hvm.yaml")
			require.NoError(t, os.WriteFile(path, []byte(c.yaml), 0o644))
			ws, err := spec.Load(path)
			require.NoError(t, err)
			cs := createSpec(ws)
			assert.Equal(t, c.env, cs.Env)
			assert.Equal(t, c.workdir, cs.Workdir)
		})
	}
}

func TestRebuildPacksContextAndStreamsLog(t *testing.T) {
	path := writeDataSpec(t)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/demo/rebuild", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "1000", r.URL.Query().Get("owner"))
		mr, _ := r.MultipartReader()
		p, _ := mr.NextPart()
		var cs api.CreateSpec
		json.NewDecoder(p).Decode(&cs)
		assert.Equal(t, dataSpec, cs)
		p, _ = mr.NextPart()
		assert.ElementsMatch(t, []string{"Dockerfile.hvm"}, tarNames(t, p))
		io.WriteString(w, "{\"log\":\"#1 FROM ubuntu:24.04\"}\n{\"workspace\":{\"name\":\"demo\",\"id\":\"1a2b3c4d5e6f\"}}\n")
	})
	var out, errb bytes.Buffer
	code := run(ctx, []string{"--socket", stubServer(t, mux), "--owner", "1000", "rebuild", "-f", path}, &out, &errb, noEnv)
	require.Equal(t, 0, code, errb.String())
	assert.Equal(t, "#1 FROM ubuntu:24.04\nrebuilt demo (1a2b3c4d5e6f)\n", out.String())
}

func TestResizePostsSpec(t *testing.T) {
	path := writeDataSpec(t)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/demo/resize", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		var cs api.CreateSpec
		require.NoError(t, json.NewDecoder(r.Body).Decode(&cs))
		want := dataSpec
		want.Dockerfile = "" // resize sends no build paths
		assert.Equal(t, want, cs)
		json.NewEncoder(w).Encode(api.Workspace{Name: "demo", ID: "1a2b3c4d5e6f", DiskGiB: 20, DataGiB: 40})
	})
	var out, errb bytes.Buffer
	code := run(ctx, []string{"--socket", stubServer(t, mux), "resize", "-f", path}, &out, &errb, noEnv)
	require.Equal(t, 0, code, errb.String())
	assert.Equal(t, "resized demo (1a2b3c4d5e6f)\n", out.String())
	assert.Empty(t, errb.String())
}

func TestResizeShrinkExitsOne(t *testing.T) {
	path := writeDataSpec(t)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/demo/resize", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		w.Write([]byte(`{"error":"data disk is 20 GiB; 10 GiB would shrink it"}`))
	})
	var out, errb bytes.Buffer
	code := run(ctx, []string{"--socket", stubServer(t, mux), "resize", "-f", path}, &out, &errb, noEnv)
	assert.Equal(t, 1, code)
	assert.Equal(t, "hvm: data disk is 20 GiB; 10 GiB would shrink it\n", errb.String())
	assert.Empty(t, out.String())
}

func TestRebuildServerErrorExitsOne(t *testing.T) {
	path := writeDataSpec(t)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/demo/rebuild", func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(409)
		w.Write([]byte(`{"error":"wrong workspace state: workspace is running"}`))
	})
	var out, errb bytes.Buffer
	code := run(ctx, []string{"--socket", stubServer(t, mux), "rebuild", "-f", path}, &out, &errb, noEnv)
	assert.Equal(t, 1, code)
	assert.Equal(t, "hvm: wrong workspace state: workspace is running\n", errb.String())
	assert.Empty(t, out.String())
}

// A build context reached through a symlink is packed from its target, and
// the Dockerfile path is taken relative to the resolved context.
func TestCreateSymlinkedContext(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	require.NoError(t, os.MkdirAll(filepath.Join(real, "build"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(real, "hvm.yaml"), []byte("name: demo\nbuild:\n  dockerfile: build/Dockerfile\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(real, "build", "Dockerfile"), []byte("FROM ubuntu:24.04\n"), 0o644))
	require.NoError(t, os.Symlink(real, filepath.Join(dir, "link")))
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		mr, _ := r.MultipartReader()
		p, _ := mr.NextPart()
		var cs api.CreateSpec
		json.NewDecoder(p).Decode(&cs)
		assert.Equal(t, "build/Dockerfile", cs.Dockerfile)
		p, _ = mr.NextPart()
		assert.ElementsMatch(t, []string{"build", "build/Dockerfile"}, tarNames(t, p))
		io.WriteString(w, "{\"workspace\":{\"name\":\"demo\",\"id\":\"1a2b3c4d5e6f\"}}\n")
	})
	var out, errb bytes.Buffer
	code := run(ctx, []string{"--socket", stubServer(t, mux), "create", "-f", filepath.Join(dir, "link", "hvm.yaml")}, &out, &errb, noEnv)
	require.Equal(t, 0, code, errb.String())
	assert.Equal(t, "created demo (1a2b3c4d5e6f)\n", out.String())
}

func TestCreateDockerfileOutsideContext(t *testing.T) {
	dir := t.TempDir()
	ws := filepath.Join(dir, "ws")
	require.NoError(t, os.Mkdir(ws, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "hvm.yaml"), []byte("name: demo\nbuild:\n  dockerfile: ../Dockerfile.hvm\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Dockerfile.hvm"), []byte("FROM ubuntu:24.04\n"), 0o644))
	var out, errb bytes.Buffer
	code := run(ctx, []string{"--socket", stubServer(t, http.NewServeMux()), "create", "-f", filepath.Join(ws, "hvm.yaml")}, &out, &errb, noEnv)
	assert.Equal(t, 1, code)
	assert.Equal(t, "hvm: dockerfile must be inside build.context\n", errb.String())
	assert.Empty(t, out.String())
}

func TestServerErrorExitsOne(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/{name}/start", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		w.Write([]byte(`{"error":"workspace not found"}`))
	})
	var out, errb bytes.Buffer
	code := run(ctx, []string{"--socket", stubServer(t, mux), "start", "nope"}, &out, &errb, noEnv)
	assert.Equal(t, 1, code)
	assert.Equal(t, "hvm: workspace not found\n", errb.String())
	assert.Empty(t, out.String())
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{
		nil,                                 // no subcommand
		{"frobnicate"},                      // unknown subcommand
		{"stop"},                            // missing NAME
		{"suspend"},                         // missing NAME
		{"suspend", "a", "b"},               // extra argument
		{"inspect", "a", "b"},               // extra argument
		{"reclaim"},                         // missing NAME
		{"reclaim", "a", "b"},               // extra argument
		{"resize", "-f", "hvm.yaml", "x"},   // extra argument
		{"ls", "--bogus"},                   // unknown flag
		{"--bogus", "ls"},                   // unknown global flag
		{"stop", "demo", "--grace", "soon"}, // bad duration
	} {
		var out, errb bytes.Buffer
		assert.Equal(t, 2, run(ctx, args, &out, &errb, noEnv), "%q", args)
		assert.Contains(t, errb.String(), usage, "%q", args)
		assert.Empty(t, out.String(), "%q", args)
	}
	assert.Contains(t, usage, "\n  exec [-t] [--user NAME] [--workdir DIR] [--stdin] NAME -- CMD [ARGS]  run a command in a workspace; -t gives it a terminal\n")
	assert.Contains(t, usage, "\n  start NAME              boot a workspace\n  suspend NAME            snapshot a running workspace to disk and free its memory; hvm start resumes it\n")
	assert.Contains(t, usage, "\n  suspend NAME            snapshot a running workspace to disk and free its memory; hvm start resumes it\n"+
		"  snapshot take NAME LABEL  copy a workspace's disks to a labelled snapshot on the host; a running one pauses for the copy\n"+
		"  snapshot ls             list snapshots as LABEL SOURCE SIZE CREATED STATE\n"+
		"  snapshot rm LABEL       delete a snapshot\n"+
		"  clone LABEL NAME        make a stopped workspace from a snapshot, with its spec and secrets\n"+
		"  restore NAME LABEL      replace a stopped workspace's disks with a snapshot's\n"+
		"  stop NAME [--grace 10s] shut a workspace down\n"+
		"  reclaim NAME            squeeze a running workspace's file cache and give the memory back to the host\n")
	assert.Contains(t, usage, "\n       hvm --version\n")
	assert.Contains(t, usage, "\n  apply [-f hvm.yaml] [--name NAME] [--secrets FILE] [--dry-run] [--drop-data] [--no-start]  plan and apply the YAML: create, stop, rebuild, resize, secrets and start as needed; --dry-run prints the plan only\n"+
		"  create [-f hvm.yaml] [--name NAME] [--secrets FILE]  build and register a workspace; secrets come from hvm.secrets.yaml next to it\n"+
		"  rebuild [-f hvm.yaml] [--name NAME] [--secrets FILE] [--drop-data]  rebuild a stopped workspace from a fresh build; its data disk is kept; --drop-data loses the data disk when the YAML no longer declares it\n"+
		"  resize [-f hvm.yaml] [--name NAME]  apply the YAML's resources and disk sizes to a stopped workspace; disks only grow\n"+
		"  secrets [-f hvm.yaml] [--name NAME] [--secrets FILE] [--check]  resolve the YAML's secrets on this machine and store them; a running workspace gets them at once; --check reports whether each resolves and sends nothing\n")
}

func TestVersionFlag(t *testing.T) {
	for _, args := range [][]string{
		{"--version"},
		{"--version", "ls"},
		{"--socket", "/nowhere", "--version"},
		{"--context", "nosuch", "--version"},
	} {
		var out, errb bytes.Buffer
		assert.Equal(t, 0, run(ctx, args, &out, &errb, noEnv), "%q", args)
		assert.Equal(t, "hvm dev\n", out.String(), "%q", args)
		assert.Empty(t, errb.String(), "%q", args)
	}
}

func TestStopGraceAndRmForce(t *testing.T) {
	mux := http.NewServeMux()
	var grace, force []string
	mux.HandleFunc("POST /v1/workspaces/{name}/stop", func(w http.ResponseWriter, r *http.Request) {
		grace = append(grace, r.PathValue("name")+" "+r.URL.Query().Get("grace"))
		json.NewEncoder(w).Encode(api.Workspace{Name: r.PathValue("name"), State: "stopped"})
	})
	mux.HandleFunc("DELETE /v1/workspaces/{name}", func(w http.ResponseWriter, r *http.Request) {
		force = append(force, r.PathValue("name")+" "+r.URL.Query().Get("force"))
		w.WriteHeader(http.StatusNoContent)
	})
	sock := stubServer(t, mux)
	for _, args := range [][]string{
		{"stop", "demo", "--grace", "3s"},
		{"stop", "-grace=3s", "demo"},
		{"stop", "demo"},
		{"rm", "demo", "--force"},
		{"rm", "--force", "demo"},
		{"rm", "demo"},
	} {
		var out, errb bytes.Buffer
		require.Equal(t, 0, run(ctx, append([]string{"--socket", sock}, args...), &out, &errb, noEnv), "%q: %s", args, errb.String())
		assert.Empty(t, out.String(), "%q", args)
		assert.Empty(t, errb.String(), "%q", args)
	}
	assert.Equal(t, []string{"demo 3s", "demo 3s", "demo "}, grace)
	assert.Equal(t, []string{"demo 1", "demo 1", "demo "}, force)
}

func TestStartPrintsNothing(t *testing.T) {
	mux := http.NewServeMux()
	var started string
	mux.HandleFunc("POST /v1/workspaces/{name}/start", func(w http.ResponseWriter, r *http.Request) {
		started = r.PathValue("name")
		json.NewEncoder(w).Encode(api.CreateEvent{Workspace: &api.Workspace{Name: started, State: "running"}})
	})
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"--socket", stubServer(t, mux), "start", "demo"}, &out, &errb, noEnv), errb.String())
	assert.Equal(t, "demo", started)
	assert.Empty(t, out.String())
}

func TestStartPrintsHookOutput(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/demo/start", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		io.WriteString(w, "{\"log\":\"hvm: on_create 1/1: echo one\"}\n{\"log\":\"one\"}\n{\"workspace\":{\"name\":\"demo\",\"state\":\"running\"}}\n")
	})
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"--socket", stubServer(t, mux), "start", "demo"}, &out, &errb, noEnv), errb.String())
	assert.Equal(t, "hvm: on_create 1/1: echo one\none\n", out.String())
	assert.Empty(t, errb.String())
}

func TestStartHookFailureExitsOne(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/demo/start", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		io.WriteString(w, "{\"log\":\"hvm: on_create 1/1: false\"}\n{\"error\":\"on_create 1/1 failed: exit status 1; workspace is running\"}\n")
	})
	var out, errb bytes.Buffer
	assert.Equal(t, 1, run(ctx, []string{"--socket", stubServer(t, mux), "start", "demo"}, &out, &errb, noEnv))
	assert.Equal(t, "hvm: on_create 1/1: false\n", out.String())
	assert.Equal(t, "hvm: on_create 1/1 failed: exit status 1; workspace is running\n", errb.String())
}

// cancelWriter writes to w and then calls cancel, standing for an interrupt
// that arrives once output has been printed.
type cancelWriter struct {
	w      io.Writer
	cancel context.CancelFunc
}

func (c *cancelWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.cancel()
	return n, err
}

// A cancelled start ends the stream and exits 130 without a message, after
// the output that arrived before it.
func TestStartInterruptedExits130(t *testing.T) {
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/demo/start", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		io.WriteString(w, "{\"log\":\"hvm: on_create 1/1: sleep 600\"}\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	var out, errb bytes.Buffer
	stdout := &cancelWriter{w: &out, cancel: cancel}
	assert.Equal(t, 130, run(cctx, []string{"--socket", stubServer(t, mux), "start", "demo"}, stdout, &errb, noEnv))
	assert.Equal(t, "hvm: on_create 1/1: sleep 600\n", out.String())
	assert.Empty(t, errb.String())
}

// writeHooksSpec writes an hvm.yaml for demo with an on_create hook and its
// Dockerfile.hvm to a new directory and returns the hvm.yaml's path.
func writeHooksSpec(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "hvm.yaml"), []byte("name: demo\nhooks:\n  on_create: [\"true\"]\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Dockerfile.hvm"), []byte("FROM ubuntu:24.04\n"), 0o644))
	return filepath.Join(dir, "hvm.yaml")
}

// The hooks ride in the CreateSpec of create, rebuild and resize.
func TestCreateSendsHooks(t *testing.T) {
	const want = `"hooks":{"on_create":["true"]}`
	path := writeHooksSpec(t)
	for _, tc := range []struct{ cmd, pattern, reply string }{
		{"create", "POST /v1/workspaces", "{\"workspace\":{\"name\":\"demo\",\"id\":\"1a2b3c4d5e6f\"}}\n"},
		{"rebuild", "POST /v1/workspaces/demo/rebuild", "{\"workspace\":{\"name\":\"demo\",\"id\":\"1a2b3c4d5e6f\"}}\n"},
		{"resize", "POST /v1/workspaces/demo/resize", "{\"name\":\"demo\",\"id\":\"1a2b3c4d5e6f\"}\n"},
	} {
		var got []byte
		mux := http.NewServeMux()
		mux.HandleFunc(tc.pattern, func(w http.ResponseWriter, r *http.Request) {
			body := io.Reader(r.Body)
			if tc.cmd != "resize" { // resize posts the spec alone, as JSON
				mr, err := r.MultipartReader()
				if !assert.NoError(t, err, tc.cmd) {
					return
				}
				p, err := mr.NextPart()
				if !assert.NoError(t, err, tc.cmd) {
					return
				}
				body = p
			}
			got, _ = io.ReadAll(body)
			io.WriteString(w, tc.reply)
		})
		var out, errb bytes.Buffer
		require.Equal(t, 0, run(ctx, []string{"--socket", stubServer(t, mux), tc.cmd, "-f", path}, &out, &errb, noEnv), "%s: %s", tc.cmd, errb.String())
		assert.Contains(t, string(got), want, tc.cmd)
	}
}

func TestSuspendPrintsNothing(t *testing.T) {
	mux := http.NewServeMux()
	var suspended string
	mux.HandleFunc("POST /v1/workspaces/{name}/suspend", func(w http.ResponseWriter, r *http.Request) {
		suspended = r.PathValue("name")
		json.NewEncoder(w).Encode(api.Workspace{Name: suspended, State: "suspended"})
	})
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"--socket", stubServer(t, mux), "suspend", "demo"}, &out, &errb, noEnv), errb.String())
	assert.Equal(t, "demo", suspended)
	assert.Empty(t, out.String())
	assert.Empty(t, errb.String())
}

func TestReclaim(t *testing.T) {
	mux := http.NewServeMux()
	answer := api.Reclaim{Name: "demo", FreedMiB: 2174, Reclaimed: true}
	mux.HandleFunc("POST /v1/workspaces/{name}/reclaim", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(answer)
	})
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"--socket", stubServer(t, mux), "reclaim", "demo"}, &out, &errb, noEnv), errb.String())
	assert.Equal(t, "reclaimed 2174 MiB from demo\n", out.String())
	answer = api.Reclaim{Name: "demo"}
	out.Reset()
	require.Equal(t, 0, run(ctx, []string{"--socket", stubServer(t, mux), "reclaim", "demo"}, &out, &errb, noEnv))
	assert.Equal(t, "nothing to reclaim from demo\n", out.String())
}

func TestInspectJSON(t *testing.T) {
	mux := http.NewServeMux()
	ws := api.Workspace{ID: "1a2b3c4d5e6f", Name: "demo", OwnerUID: 1000, State: "running", DNS: []string{"1.1.1.1"},
		Hooks: api.Hooks{OnCreate: []string{"true"}, Env: map[string]string{"PATH": "$HOME/.local/bin:$PATH"}, Workdir: "~/app"}}
	mux.HandleFunc("GET /v1/workspaces/{name}", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(ws)
	})
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"--socket", stubServer(t, mux), "inspect", "demo"}, &out, &errb, noEnv), errb.String())
	want, err := json.MarshalIndent(ws, "", "  ")
	require.NoError(t, err)
	assert.Equal(t, string(want)+"\n", out.String())
	assert.Contains(t, out.String(), `"hooks": {
    "on_create": [
      "true"
    ],
    "env": {
      "PATH": "$HOME/.local/bin:$PATH"
    },
    "workdir": "~/app"
  }`)
}

// hvm inspect asks for the memory object and prints it; hvm ssh-config,
// which reads the same route, does not ask for it.
func TestInspectRequestsMemory(t *testing.T) {
	ws := demoWS
	ws.Memory = &api.Memory{HostMiB: 1700, Balloon: true, GuestTotalMiB: api.Int(1968),
		GuestAvailableMiB: api.Int(1800), GuestCacheMiB: api.Int(1500), GuestFreeMiB: api.Int(100)}
	getenv, _ := remoteEnv(t, nil)
	mux := sshMux(ws, testKey, new(int32))
	var queries []string
	sock := stubServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/workspaces/demo" {
			queries = append(queries, r.URL.RawQuery)
		}
		mux.ServeHTTP(w, r)
	}))
	code, out, errb := runHVM(getenv, "--socket", sock, "inspect", "demo")
	require.Equal(t, 0, code, errb)
	assert.Contains(t, out, `  "memory": {
    "host_mib": 1700,
    "balloon": true,
    "guest_total_mib": 1968,
    "guest_available_mib": 1800,
    "guest_cache_mib": 1500,
    "guest_free_mib": 100
  }`)
	assert.Equal(t, []string{"memory=1"}, queries)

	fakeSSH(t, "exit0", "")
	code, _, errb = runHVM(getenv, "--socket", sock, "ssh-config", "demo")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, []string{"memory=1", ""}, queries, "ssh-config reads no memory")
}

func TestLogsFollow(t *testing.T) {
	mux := http.NewServeMux()
	var follow []string
	mux.HandleFunc("GET /v1/workspaces/{name}/logs", func(w http.ResponseWriter, r *http.Request) {
		follow = append(follow, r.URL.Query().Get("follow"))
		io.WriteString(w, "[    0.000000] Linux version 6.1\nlogin: ")
	})
	sock := stubServer(t, mux)
	for _, args := range [][]string{{"logs", "demo", "-f"}, {"logs", "demo"}} {
		var out, errb bytes.Buffer
		require.Equal(t, 0, run(ctx, append([]string{"--socket", sock}, args...), &out, &errb, noEnv), errb.String())
		assert.Equal(t, "[    0.000000] Linux version 6.1\nlogin: ", out.String())
	}
	assert.Equal(t, []string{"1", ""}, follow)
}

// cancelOnWrite is a writer that cancels a context once it has been written
// to, as a user pressing Ctrl-C after output has arrived.
// It does not embed the buffer, whose ReadFrom io.Copy would call instead.
type cancelOnWrite struct {
	buf    bytes.Buffer
	cancel context.CancelFunc
}

func (c *cancelOnWrite) Write(p []byte) (int, error) {
	defer c.cancel()
	return c.buf.Write(p)
}

// Without a context no ssh can end the stream on Ctrl-C, so a local logs -f
// that cannot connect fails at once, without the interrupt grace.
func TestLogsFollowLocalConnectErrorIsImmediate(t *testing.T) {
	longGrace(t)
	sock := filepath.Join(t.TempDir(), "absent.sock")
	start := time.Now()
	var out, errb bytes.Buffer
	assert.Equal(t, 1, run(ctx, []string{"--socket", sock, "logs", "-f", "demo"}, &out, &errb, noEnv))
	assert.Less(t, time.Since(start), 2*time.Second, "no %v grace", interruptGrace)
	assert.Contains(t, errb.String(), "absent.sock")
	assert.Empty(t, out.String())
}

func TestLogsFollowInterruptedExitsZero(t *testing.T) {
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/workspaces/{name}/logs", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "login: ")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	sock := stubServer(t, mux)
	out := &cancelOnWrite{cancel: cancel}
	var errb bytes.Buffer
	assert.Equal(t, 0, run(cctx, []string{"--socket", sock, "logs", "demo", "-f"}, out, &errb, noEnv))
	assert.Empty(t, errb.String())
	assert.Equal(t, "login: ", out.buf.String())
}

func TestVersion(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/version", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(api.VersionInfo{HVMD: "0.2.0", Firecracker: "v1.10.1", Kernel: "6.1.102"})
	})
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"--socket", stubServer(t, mux), "version"}, &out, &errb, noEnv), errb.String())
	assert.Equal(t, "hvm dev\nhvmd 0.2.0\nfirecracker v1.10.1\nkernel 6.1.102\n", out.String())
}

// --socket beats $HVM_SOCKET, and --owner reaches the server as ?owner=.
func TestSocketFlagAndOwner(t *testing.T) {
	mux := http.NewServeMux()
	var owner string
	mux.HandleFunc("GET /v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		owner = r.URL.Query().Get("owner")
		w.Write([]byte("[]"))
	})
	env := func(k string) string {
		if k == "HVM_SOCKET" {
			return filepath.Join(t.TempDir(), "absent.sock")
		}
		return ""
	}
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"--socket", stubServer(t, mux), "--owner", "1000", "ls"}, &out, &errb, env), errb.String())
	assert.Equal(t, "1000", owner)
}

func TestUnreachableSocket(t *testing.T) {
	var out, errb bytes.Buffer
	code := run(ctx, []string{"--socket", filepath.Join(t.TempDir(), "absent.sock"), "ls"}, &out, &errb, noEnv)
	assert.Equal(t, 1, code)
	assert.Contains(t, errb.String(), "hvm: ")
	assert.Contains(t, errb.String(), "absent.sock")
}

// bufConn is a hijacked connection read through the server's buffered
// reader, which may already hold bytes the client sent after its request.
type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (c bufConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// execStub starts a stub hvmd whose POST /v1/workspaces/{name}/exec decodes
// the request, hijacks the connection, writes the 101 and runs h on the raw
// connection, which it closes when h returns; it returns the socket's path
// (helper duplicated from the client tests, kept local).
func execStub(t *testing.T, h func(req wire.ExecRequest, conn net.Conn)) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/{name}/exec", func(w http.ResponseWriter, r *http.Request) {
		var req wire.ExecRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		_, err = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: " + api.ExecUpgrade + "\r\nConnection: Upgrade\r\n\r\n")
		if !assert.NoError(t, err) || !assert.NoError(t, rw.Flush()) {
			return
		}
		h(req, bufConn{Conn: conn, r: rw.Reader})
	})
	return stubServer(t, mux)
}

// fakeStdin makes stdinSource return r and isTerminal until t ends.
func fakeStdin(t *testing.T, r io.Reader, isTerminal bool) {
	t.Helper()
	orig := stdinSource
	stdinSource = func() (io.Reader, bool) { return r, isTerminal }
	t.Cleanup(func() { stdinSource = orig })
}

// readStdin reads frames from dec up to and including StdinEOF and returns
// the concatenated Stdin payloads.
func readStdin(t *testing.T, dec *wire.Decoder) string {
	t.Helper()
	var in bytes.Buffer
	for {
		f, err := dec.Read()
		if !assert.NoError(t, err) || f.Type == wire.TypeStdinEOF {
			return in.String()
		}
		assert.Equal(t, wire.TypeStdin, f.Type)
		in.Write(f.Payload)
	}
}

func TestExecUsage(t *testing.T) {
	for _, args := range [][]string{
		{"exec", "demo", "id"},         // no --
		{"exec", "demo", "--"},         // nothing after --
		{"exec", "--", "id"},           // no NAME
		{"exec", "a", "b", "--", "id"}, // two names
		{"exec", "--bogus", "demo", "--", "id"},
		{"exec", "-t", "demo", "id"}, // -t, still no --
	} {
		var out, errb bytes.Buffer
		assert.Equal(t, 2, run(ctx, args, &out, &errb, noEnv), "%q", args)
		assert.Contains(t, errb.String(), usage, "%q", args)
		assert.Empty(t, out.String(), "%q", args)
	}
}

func TestExecFlagsAndExitCode(t *testing.T) {
	fakeStdin(t, strings.NewReader("ignored"), true)
	sock := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
		assert.Equal(t, wire.ExecRequest{Argv: []string{"ls", "-l", "--all"}, User: "bob", Dir: "/srv"}, req)
		dec, enc := wire.NewDecoder(conn), wire.NewEncoder(conn)
		f, err := dec.Read()
		assert.NoError(t, err)
		assert.Equal(t, wire.TypeStdinEOF, f.Type, "terminal stdin is not read")
		assert.NoError(t, enc.Write(wire.Frame{Type: wire.TypeStdout, Payload: []byte("listing\n")}))
		assert.NoError(t, enc.Write(wire.Frame{Type: wire.TypeStderr, Payload: []byte("warn\n")}))
		assert.NoError(t, enc.WriteJSON(wire.TypeExit, wire.Exit{Code: 3}))
	})
	var out, errb bytes.Buffer
	code := run(ctx, []string{"--socket", sock, "exec", "--user", "bob", "demo", "--workdir", "/srv", "--", "ls", "-l", "--all"}, &out, &errb, noEnv)
	assert.Equal(t, 3, code)
	assert.Equal(t, "listing\n", out.String())
	assert.Equal(t, "warn\n", errb.String())
}

// A command after -- is passed verbatim, a second -- and flag-like words
// included.
func TestExecArgvVerbatim(t *testing.T) {
	fakeStdin(t, strings.NewReader(""), true)
	sock := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
		assert.Equal(t, wire.ExecRequest{Argv: []string{"sh", "-c", "echo", "--", "--user", "x"}}, req)
		readStdin(t, wire.NewDecoder(conn))
		assert.NoError(t, wire.NewEncoder(conn).WriteJSON(wire.TypeExit, wire.Exit{Code: 0}))
	})
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"--socket", sock, "exec", "demo", "--", "sh", "-c", "echo", "--", "--user", "x"}, &out, &errb, noEnv), errb.String())
	assert.Empty(t, out.String())
	assert.Empty(t, errb.String())
}

func TestExecStdinFlagReadsTerminal(t *testing.T) {
	fakeStdin(t, strings.NewReader("typed"), true)
	sock := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
		dec, enc := wire.NewDecoder(conn), wire.NewEncoder(conn)
		assert.NoError(t, enc.WriteJSON(wire.TypeCredit, wire.Credit{Bytes: wire.StdinWindow}))
		f, err := dec.Read()
		assert.NoError(t, err)
		assert.Equal(t, wire.Frame{Type: wire.TypeStdin, Payload: []byte("typed")}, f)
		f, err = dec.Read()
		assert.NoError(t, err)
		assert.Equal(t, wire.TypeStdinEOF, f.Type)
		assert.NoError(t, enc.WriteJSON(wire.TypeExit, wire.Exit{Code: 0}))
	})
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"--socket", sock, "exec", "--stdin", "demo", "--", "cat"}, &out, &errb, noEnv), errb.String())
	assert.Empty(t, out.String())
	assert.Empty(t, errb.String())
}

func TestExecPipedStdinIsForwarded(t *testing.T) {
	fakeStdin(t, strings.NewReader("piped"), false)
	sock := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
		dec, enc := wire.NewDecoder(conn), wire.NewEncoder(conn)
		assert.NoError(t, enc.WriteJSON(wire.TypeCredit, wire.Credit{Bytes: wire.StdinWindow}))
		f, err := dec.Read()
		assert.NoError(t, err)
		assert.Equal(t, wire.Frame{Type: wire.TypeStdin, Payload: []byte("piped")}, f)
		f, err = dec.Read()
		assert.NoError(t, err)
		assert.Equal(t, wire.TypeStdinEOF, f.Type)
		assert.NoError(t, enc.WriteJSON(wire.TypeExit, wire.Exit{Code: 0}))
	})
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"--socket", sock, "exec", "demo", "--", "cat"}, &out, &errb, noEnv), errb.String())
	assert.Empty(t, errb.String())
}

func TestExecErrorFrameExits125(t *testing.T) {
	fakeStdin(t, strings.NewReader(""), true)
	sock := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
		assert.NoError(t, wire.NewEncoder(conn).WriteJSON(wire.TypeError, wire.Error{Message: `unknown user "bob"`}))
	})
	var out, errb bytes.Buffer
	assert.Equal(t, 125, run(ctx, []string{"--socket", sock, "exec", "--user", "bob", "demo", "--", "id"}, &out, &errb, noEnv))
	assert.Equal(t, "hvm: unknown user \"bob\"\n", errb.String())
	assert.Empty(t, out.String())
}

func TestExecLostConnectionExits125(t *testing.T) {
	fakeStdin(t, strings.NewReader(""), true)
	sock := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
		// Closing with the client's StdinEOF unread would reset the
		// connection, a lost stream with another message.
		readStdin(t, wire.NewDecoder(conn))
	})
	var out, errb bytes.Buffer
	assert.Equal(t, 125, run(ctx, []string{"--socket", sock, "exec", "demo", "--", "id"}, &out, &errb, noEnv))
	assert.Equal(t, "hvm: connection to guest lost\n", errb.String())
	assert.Empty(t, out.String())
}

func TestExecMalformedExitExits125(t *testing.T) {
	fakeStdin(t, strings.NewReader(""), true)
	sock := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
		assert.NoError(t, wire.NewEncoder(conn).Write(wire.Frame{Type: wire.TypeExit, Payload: []byte("{")}))
	})
	var out, errb bytes.Buffer
	assert.Equal(t, 125, run(ctx, []string{"--socket", sock, "exec", "demo", "--", "id"}, &out, &errb, noEnv))
	assert.Equal(t, "hvm: exec: protocol error: malformed exit frame: unexpected end of JSON input\n", errb.String())
	assert.Empty(t, out.String())
}

func TestExecServerErrorExitsOne(t *testing.T) {
	fakeStdin(t, strings.NewReader(""), true)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/{name}/exec", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		w.Write([]byte(`{"error":"wrong workspace state: workspace is stopped"}`))
	})
	var out, errb bytes.Buffer
	assert.Equal(t, 1, run(ctx, []string{"--socket", stubServer(t, mux), "exec", "demo", "--", "id"}, &out, &errb, noEnv))
	assert.Equal(t, "hvm: wrong workspace state: workspace is stopped\n", errb.String())
	assert.Empty(t, out.String())
}

// Through a local socket no ssh can end the stream on Ctrl-C: a lost stream
// is reported at once, not after the interrupt grace.
func TestExecLostStreamLocalIsImmediate(t *testing.T) {
	longGrace(t)
	fakeStdin(t, strings.NewReader(""), true)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sock := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
		readStdin(t, wire.NewDecoder(conn))
		time.AfterFunc(3*time.Second, cancel) // within the grace, after the bound
	})
	start := time.Now()
	var out, errb bytes.Buffer
	assert.Equal(t, 125, run(cctx, []string{"--socket", sock, "exec", "demo", "--", "sleep", "60"}, &out, &errb, noEnv))
	assert.Less(t, time.Since(start), 2*time.Second, "no %v grace", interruptGrace)
	assert.NoError(t, cctx.Err(), "returned before the cancel")
	assert.Equal(t, "hvm: connection to guest lost\n", errb.String())
	assert.Empty(t, out.String())
}

func TestExecInterruptedExits130(t *testing.T) {
	fakeStdin(t, strings.NewReader(""), true)
	sock := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
		io.Copy(io.Discard, conn) // until the client closes the stream
	})
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	time.AfterFunc(100*time.Millisecond, cancel)
	var out, errb bytes.Buffer
	assert.Equal(t, 130, run(cctx, []string{"--socket", sock, "exec", "demo", "--", "sleep", "60"}, &out, &errb, noEnv))
	assert.Empty(t, errb.String())
	assert.Empty(t, out.String())
}

// fakeTerminal is a terminal for tests: every fd is a terminal when
// isTerminal, each has size, MakeRaw fails with rawErr when set, restored
// counts the restores of raw mode, Resizes returns resize, and calls records
// the order of Size and Resizes.
type fakeTerminal struct {
	isTerminal bool
	size       wire.Size
	resize     chan wire.Size
	rawErr     error
	rawFd      int
	restored   int
	calls      []string
}

func (f *fakeTerminal) IsTerminal(int) bool { return f.isTerminal }

func (f *fakeTerminal) MakeRaw(fd int) (func(), error) {
	if f.rawErr != nil {
		return nil, f.rawErr
	}
	f.rawFd = fd
	return func() { f.restored++ }, nil
}

func (f *fakeTerminal) Size(int) (wire.Size, error) {
	f.calls = append(f.calls, "Size")
	return f.size, nil
}

func (f *fakeTerminal) Resizes(context.Context) <-chan wire.Size {
	f.calls = append(f.calls, "Resizes")
	return f.resize
}

// fakeTerm makes term ft until t ends.
func fakeTerm(t *testing.T, ft *fakeTerminal) {
	t.Helper()
	orig := term
	term = ft
	t.Cleanup(func() { term = orig })
}

func TestExecTTYNeedsTerminal(t *testing.T) {
	fakeTerm(t, &fakeTerminal{isTerminal: false})
	fakeStdin(t, strings.NewReader(""), false)
	var stderr bytes.Buffer
	code := run(ctx, []string{"--socket", execStub(t, func(wire.ExecRequest, net.Conn) {}), "exec", "-t", "ws", "--", "sh"}, &bytes.Buffer{}, &stderr, noEnv)
	assert.Equal(t, 2, code)
	assert.Equal(t, "hvm: --tty needs a terminal\n", stderr.String())
}

// exec reads $TERM from the process environment, not run's getenv, so noEnv
// keeps a stray $HVM_CONTEXT out while t.Setenv still reaches exec.
func TestExecTTYSendsPtyAndRestores(t *testing.T) {
	ft := &fakeTerminal{isTerminal: true, size: wire.Size{Rows: 24, Cols: 80}, resize: make(chan wire.Size, 1), rawFd: -1}
	fakeTerm(t, ft)
	t.Setenv("TERM", "xterm-256color")
	pr, pw := io.Pipe()
	fakeStdin(t, pr, true)
	var seen wire.ExecRequest
	sock := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
		seen = req
		enc := wire.NewEncoder(conn)
		require.NoError(t, enc.WriteJSON(wire.TypeCredit, wire.Credit{Bytes: wire.StdinWindow}))
		require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeStdout, Payload: []byte("$ ")}))
		require.NoError(t, enc.WriteJSON(wire.TypeExit, wire.Exit{Code: 3}))
	})
	var stdout bytes.Buffer
	code := run(ctx, []string{"--socket", sock, "exec", "--tty", "ws", "--", "sh"}, &stdout, io.Discard, noEnv)
	pw.Close()
	assert.Equal(t, 3, code)
	assert.True(t, seen.Pty)
	assert.Equal(t, "xterm-256color", seen.Term)
	assert.Equal(t, wire.Size{Rows: 24, Cols: 80}, wire.Size{Rows: seen.Rows, Cols: seen.Cols})
	assert.Equal(t, "$ ", stdout.String())
	assert.Equal(t, 1, ft.restored, "raw mode undone once")
	assert.Equal(t, int(os.Stdin.Fd()), ft.rawFd, "raw mode is for stdin")
	assert.Equal(t, []string{"Resizes", "Size"}, ft.calls, "SIGWINCH is watched before the size is read")
}

// Typed input reaches the command and a window change becomes a Resize.
func TestExecTTYForwardsInputAndResizes(t *testing.T) {
	ft := &fakeTerminal{isTerminal: true, size: wire.Size{Rows: 24, Cols: 80}, resize: make(chan wire.Size, 1)}
	fakeTerm(t, ft)
	ft.resize <- wire.Size{Rows: 50, Cols: 132}
	fakeStdin(t, strings.NewReader("ls\r"), true)
	sock := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
		dec, enc := wire.NewDecoder(conn), wire.NewEncoder(conn)
		f, err := dec.Read()
		require.NoError(t, err)
		require.Equal(t, wire.TypeResize, f.Type)
		var s wire.Size
		require.NoError(t, json.Unmarshal(f.Payload, &s))
		assert.Equal(t, wire.Size{Rows: 50, Cols: 132}, s)
		require.NoError(t, enc.WriteJSON(wire.TypeCredit, wire.Credit{Bytes: wire.StdinWindow}))
		assert.Equal(t, "ls\r", readStdin(t, dec))
		require.NoError(t, enc.WriteJSON(wire.TypeExit, wire.Exit{Code: 0}))
	})
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"--socket", sock, "exec", "-t", "ws", "--", "sh"}, &out, &errb, noEnv), errb.String())
	assert.Equal(t, 1, ft.restored)
}

func TestExecTTYRestoresOnErrorFrame(t *testing.T) {
	ft := &fakeTerminal{isTerminal: true}
	fakeTerm(t, ft)
	fakeStdin(t, strings.NewReader(""), true)
	sock := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
		assert.NoError(t, wire.NewEncoder(conn).WriteJSON(wire.TypeError, wire.Error{Message: "no pty"}))
	})
	var out, errb bytes.Buffer
	assert.Equal(t, 125, run(ctx, []string{"--socket", sock, "exec", "-t", "ws", "--", "sh"}, &out, &errb, noEnv))
	assert.Equal(t, "hvm: no pty\n", errb.String())
	assert.Empty(t, out.String())
	assert.Equal(t, 1, ft.restored, "raw mode undone once")
}

func TestExecTTYRestoresOnLostConnection(t *testing.T) {
	ft := &fakeTerminal{isTerminal: true}
	fakeTerm(t, ft)
	fakeStdin(t, strings.NewReader(""), true)
	sock := execStub(t, func(req wire.ExecRequest, conn net.Conn) {})
	var out, errb bytes.Buffer
	assert.Equal(t, 125, run(ctx, []string{"--socket", sock, "exec", "-t", "ws", "--", "sh"}, &out, &errb, noEnv))
	assert.Equal(t, "hvm: connection to guest lost\n", errb.String())
	assert.Empty(t, out.String())
	assert.Equal(t, 1, ft.restored, "raw mode undone once")
}

// A terminal that cannot enter raw mode fails exec before any request.
func TestExecTTYRawModeFailure(t *testing.T) {
	fakeTerm(t, &fakeTerminal{isTerminal: true, rawErr: errors.New("boom")})
	fakeStdin(t, strings.NewReader(""), true)
	sock := execStub(t, func(wire.ExecRequest, net.Conn) { t.Error("a session was started") })
	var out, errb bytes.Buffer
	assert.Equal(t, 1, run(ctx, []string{"--socket", sock, "exec", "-t", "ws", "--", "sh"}, &out, &errb, noEnv))
	assert.Equal(t, "hvm: terminal raw mode: boom\n", errb.String())
	assert.Empty(t, out.String())
}
