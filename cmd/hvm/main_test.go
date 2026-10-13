package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/kenaucly/hvm/api"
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

func TestLsTable(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]api.Workspace{
			{Name: "demo", OwnerUID: 1000, State: "running", Address: "172.16.0.2/30", VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10},
			{Name: "big", OwnerUID: 1001, State: "stopped", Address: "172.16.0.6/30", VCPUs: 8, MemoryMiB: 16384, DiskGiB: 100},
		})
	})
	var out, errb bytes.Buffer
	code := run(ctx, []string{"--socket", stubServer(t, mux), "ls"}, &out, &errb, noEnv)
	require.Equal(t, 0, code, errb.String())
	want := "NAME  STATE    ADDRESS        VCPUS  MEMORY     DISK\n" +
		"demo  running  172.16.0.2/30  2      2048 MiB   10 GiB\n" +
		"big   stopped  172.16.0.6/30  8      16384 MiB  100 GiB\n"
	if os.Getuid() == 0 {
		want = "NAME  STATE    ADDRESS        VCPUS  MEMORY     DISK     OWNER\n" +
			"demo  running  172.16.0.2/30  2      2048 MiB   10 GiB   1000\n" +
			"big   stopped  172.16.0.6/30  8      16384 MiB  100 GiB  1001\n"
	}
	assert.Equal(t, want, out.String())
	assert.Empty(t, errb.String())
}

func TestWriteTableWithoutOwner(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, writeTable(&out, []api.Workspace{
		{Name: "demo", OwnerUID: 1000, State: "running", Address: "172.16.0.2/30", VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10},
	}, false))
	assert.Equal(t, "NAME  STATE    ADDRESS        VCPUS  MEMORY    DISK\n"+
		"demo  running  172.16.0.2/30  2      2048 MiB  10 GiB\n", out.String())
}

func TestCreatePacksContextAndStreamsLog(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "hvm.yaml"), []byte("name: demo\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "Dockerfile.hvm"), []byte("FROM ubuntu:24.04\n"), 0o644)
	os.WriteFile(filepath.Join(dir, ".dockerignore"), []byte("*.log\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "junk.log"), nil, 0o644)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		mr, _ := r.MultipartReader()
		p, _ := mr.NextPart()
		var cs api.CreateSpec
		json.NewDecoder(p).Decode(&cs)
		assert.Equal(t, api.CreateSpec{Name: "demo", Dockerfile: "Dockerfile.hvm", Resources: api.Resources{VCPUs: api.Int(2), MemoryMiB: api.Int(2048), DiskGiB: api.Int(10)}, Network: api.Network{DNS: []string{"1.1.1.1"}}}, cs)
		p, _ = mr.NextPart()
		assert.ElementsMatch(t, []string{"hvm.yaml", "Dockerfile.hvm", ".dockerignore"}, tarNames(t, p))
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

// A build context reached through a symlink is packed from its target, and
// the Dockerfile path is taken relative to the resolved context.
func TestCreateSymlinkedContext(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	require.NoError(t, os.MkdirAll(filepath.Join(real, "build"), 0o755))
	os.WriteFile(filepath.Join(real, "hvm.yaml"), []byte("name: demo\nbuild:\n  dockerfile: build/Dockerfile\n"), 0o644)
	os.WriteFile(filepath.Join(real, "build", "Dockerfile"), []byte("FROM ubuntu:24.04\n"), 0o644)
	require.NoError(t, os.Symlink(real, filepath.Join(dir, "link")))
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		mr, _ := r.MultipartReader()
		p, _ := mr.NextPart()
		var cs api.CreateSpec
		json.NewDecoder(p).Decode(&cs)
		assert.Equal(t, "build/Dockerfile", cs.Dockerfile)
		p, _ = mr.NextPart()
		assert.ElementsMatch(t, []string{"hvm.yaml", "build", "build/Dockerfile"}, tarNames(t, p))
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
	os.WriteFile(filepath.Join(ws, "hvm.yaml"), []byte("name: demo\nbuild:\n  dockerfile: ../Dockerfile.hvm\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "Dockerfile.hvm"), []byte("FROM ubuntu:24.04\n"), 0o644)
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
		{"inspect", "a", "b"},               // extra argument
		{"create"},                          // create without -f
		{"ls", "--bogus"},                   // unknown flag
		{"--bogus", "ls"},                   // unknown global flag
		{"stop", "demo", "--grace", "soon"}, // bad duration
	} {
		var out, errb bytes.Buffer
		assert.Equal(t, 2, run(ctx, args, &out, &errb, noEnv), "%q", args)
		assert.Contains(t, errb.String(), usage, "%q", args)
		assert.Empty(t, out.String(), "%q", args)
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
		json.NewEncoder(w).Encode(api.Workspace{Name: started, State: "running"})
	})
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"--socket", stubServer(t, mux), "start", "demo"}, &out, &errb, noEnv), errb.String())
	assert.Equal(t, "demo", started)
	assert.Empty(t, out.String())
}

func TestInspectJSON(t *testing.T) {
	mux := http.NewServeMux()
	ws := api.Workspace{ID: "1a2b3c4d5e6f", Name: "demo", OwnerUID: 1000, State: "running", DNS: []string{"1.1.1.1"}}
	mux.HandleFunc("GET /v1/workspaces/{name}", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(ws)
	})
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"--socket", stubServer(t, mux), "inspect", "demo"}, &out, &errb, noEnv), errb.String())
	want, err := json.MarshalIndent(ws, "", "  ")
	require.NoError(t, err)
	assert.Equal(t, string(want)+"\n", out.String())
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
