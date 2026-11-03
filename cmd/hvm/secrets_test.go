package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/internal/sshkey/sshkeytest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeSecretsSpec writes an hvm.yaml for demo declaring TOKEN, exported,
// and npmrc, its Dockerfile.hvm, an hvm.secrets.yaml reading npmrc from the
// file npmrc and that file to a new directory, and returns the directory.
func writeSecretsSpec(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{
		"hvm.yaml":         "name: demo\nsecrets:\n  - name: TOKEN\n    export: true\n  - name: npmrc\n",
		"Dockerfile.hvm":   "FROM ubuntu:24.04\n",
		"hvm.secrets.yaml": "npmrc:\n  file: ./npmrc\n",
		"npmrc":            "reg\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644))
	}
	return dir
}

// resolvedSecrets returns what writeSecretsSpec's files resolve to with
// TOKEN=t.
func resolvedSecrets() []api.Secret {
	return []api.Secret{
		{Name: "TOKEN", Export: true, Value: []byte("t")},
		{Name: "npmrc", Value: []byte("reg\n")},
	}
}

// envWith returns a getenv naming sock as HVM_SOCKET and answering vars.
func envWith(sock string, vars map[string]string) func(string) string {
	return func(k string) string {
		if k == "HVM_SOCKET" {
			return sock
		}
		return vars[k]
	}
}

// secretsStub serves PUT /v1/workspaces/demo/secrets, recording each list it
// receives in *got and answering with an event of demo in the state *state.
func secretsStub(t *testing.T, got *[][]api.Secret, state *string) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /v1/workspaces/demo/secrets", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		var req api.SecretsRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		*got = append(*got, req.Secrets)
		json.NewEncoder(w).Encode(api.CreateEvent{Workspace: &api.Workspace{Name: "demo", State: *state}})
	})
	return stubServer(t, mux)
}

func TestSecretsCommandUpdates(t *testing.T) {
	dir := writeSecretsSpec(t)
	var got [][]api.Secret
	state := "stopped"
	env := envWith(secretsStub(t, &got, &state), map[string]string{"TOKEN": "t"})
	for _, tc := range []struct{ state, want string }{
		{"stopped", "secrets of demo updated\n"},
		{"running", "secrets of demo updated\ndelivered\n"},
	} {
		state = tc.state
		var out, errb bytes.Buffer
		require.Equal(t, 0, run(ctx, []string{"secrets", "-f", filepath.Join(dir, "hvm.yaml")}, &out, &errb, env), errb.String())
		assert.Equal(t, tc.want, out.String(), tc.state)
		assert.Empty(t, errb.String(), tc.state)
	}
	assert.Equal(t, [][]api.Secret{resolvedSecrets(), resolvedSecrets()}, got)
}

// The secrets route's streamed output, the on_secrets hook's, comes before
// the command's own two lines.
func TestSecretsPrintsHookOutput(t *testing.T) {
	dir := writeSecretsSpec(t)
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /v1/workspaces/demo/secrets", func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/x-ndjson")
		io.WriteString(w, "{\"log\":\"hvm: on_secrets 1/1: true\"}\n{\"workspace\":{\"name\":\"demo\",\"state\":\"running\"}}\n")
	})
	env := envWith(stubServer(t, mux), map[string]string{"TOKEN": "t"})
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"secrets", "-f", filepath.Join(dir, "hvm.yaml")}, &out, &errb, env), errb.String())
	assert.Equal(t, "hvm: on_secrets 1/1: true\nsecrets of demo updated\ndelivered\n", out.String())
	assert.Empty(t, errb.String())
}

// An unchanged set says so in place of updated, and a running workspace
// prints no delivered line: nothing was sent.
func TestSecretsPrintsUnchanged(t *testing.T) {
	dir := writeSecretsSpec(t)
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /v1/workspaces/demo/secrets", func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/x-ndjson")
		io.WriteString(w, "{\"workspace\":{\"name\":\"demo\",\"state\":\"running\"},\"unchanged\":true}\n")
	})
	env := envWith(stubServer(t, mux), map[string]string{"TOKEN": "t"})
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"secrets", "-f", filepath.Join(dir, "hvm.yaml")}, &out, &errb, env), errb.String())
	assert.Equal(t, "secrets of demo unchanged\n", out.String())
	assert.Empty(t, errb.String())
}

// A cancelled secrets update exits 130 without a message, as start does.
func TestSecretsInterruptedExits130(t *testing.T) {
	dir := writeSecretsSpec(t)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /v1/workspaces/demo/secrets", func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/x-ndjson")
		io.WriteString(w, "{\"log\":\"hvm: on_secrets 1/1: sleep 600\"}\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	env := envWith(stubServer(t, mux), map[string]string{"TOKEN": "t"})
	var out, errb bytes.Buffer
	stdout := &cancelWriter{w: &out, cancel: cancel}
	assert.Equal(t, 130, run(cctx, []string{"secrets", "-f", filepath.Join(dir, "hvm.yaml")}, stdout, &errb, env))
	assert.Equal(t, "hvm: on_secrets 1/1: sleep 600\n", out.String())
	assert.Empty(t, errb.String())
}

func TestSecretsCommandFlag(t *testing.T) {
	var got [][]api.Secret
	state := "stopped"
	sock := secretsStub(t, &got, &state)
	// secrets runs hvm secrets -f dir/hvm.yaml with extra and vars, after
	// clearing got, and returns the exit status, stdout and stderr.
	secrets := func(dir string, vars map[string]string, extra ...string) (int, string, string) {
		got = nil
		var out, errb bytes.Buffer
		args := append([]string{"secrets", "-f", filepath.Join(dir, "hvm.yaml")}, extra...)
		code := run(ctx, args, &out, &errb, envWith(sock, vars))
		return code, out.String(), errb.String()
	}

	t.Run("other file", func(t *testing.T) {
		// --secrets names another file, whose relative paths resolve
		// against its own directory.
		dir := writeSecretsSpec(t)
		other := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(other, "mine.yaml"), []byte("npmrc:\n  file: npmrc\nTOKEN:\n  value: v\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(other, "npmrc"), []byte("other\n"), 0o644))
		code, _, errb := secrets(dir, nil, "--secrets", filepath.Join(other, "mine.yaml"))
		require.Equal(t, 0, code, errb)
		assert.Equal(t, [][]api.Secret{{
			{Name: "TOKEN", Export: true, Value: []byte("v")},
			{Name: "npmrc", Value: []byte("other\n")},
		}}, got)
	})

	t.Run("no default file", func(t *testing.T) {
		// Without the default file every secret falls back to its own
		// variable.
		dir := writeSecretsSpec(t)
		require.NoError(t, os.Remove(filepath.Join(dir, "hvm.secrets.yaml")))
		code, _, errb := secrets(dir, map[string]string{"TOKEN": "t", "npmrc": "n"})
		require.Equal(t, 0, code, errb)
		assert.Equal(t, [][]api.Secret{{
			{Name: "TOKEN", Export: true, Value: []byte("t")},
			{Name: "npmrc", Value: []byte("n")},
		}}, got)
	})

	t.Run("missing file", func(t *testing.T) {
		// An explicit --secrets file must exist.
		dir := writeSecretsSpec(t)
		missing := filepath.Join(t.TempDir(), "nope.yaml")
		code, out, errb := secrets(dir, map[string]string{"TOKEN": "t", "npmrc": "n"}, "--secrets", missing)
		assert.Equal(t, 1, code)
		assert.Equal(t, "hvm: open "+missing+": no such file or directory\n", errb)
		assert.Empty(t, out)
		assert.Empty(t, got)
	})

	t.Run("unset variable", func(t *testing.T) {
		// An unset variable fails before any request.
		dir := writeSecretsSpec(t)
		code, out, errb := secrets(dir, nil)
		assert.Equal(t, 1, code)
		assert.Equal(t, "hvm: secret TOKEN: variable TOKEN is not set\n", errb)
		assert.Empty(t, out)
		assert.Empty(t, got)
	})
}

func TestSecretsUsage(t *testing.T) {
	for _, args := range [][]string{
		{"secrets", "-f", "hvm.yaml", "x"},
	} {
		var out, errb bytes.Buffer
		assert.Equal(t, 2, run(ctx, args, &out, &errb, noEnv), "%q", args)
		assert.Contains(t, errb.String(), usage, "%q", args)
		assert.Empty(t, out.String(), "%q", args)
	}
}

// buildReq is what buildStub records of one request.
type buildReq struct {
	spec     api.CreateSpec
	names    []string // the build context's tar entries
	dropData string   // the drop_data query
}

// readBuildReq reads the multipart body and the drop_data query of the
// create or rebuild request r.
func readBuildReq(t *testing.T, r *http.Request) buildReq {
	t.Helper()
	req := buildReq{dropData: r.URL.Query().Get("drop_data")}
	mr, err := r.MultipartReader()
	if !assert.NoError(t, err) {
		return req
	}
	p, err := mr.NextPart()
	if !assert.NoError(t, err) {
		return req
	}
	assert.NoError(t, json.NewDecoder(p).Decode(&req.spec))
	p, err = mr.NextPart()
	if assert.NoError(t, err) {
		req.names = tarNames(t, p)
	}
	return req
}

// buildStub serves pattern, a create or rebuild route, recording what
// readBuildReq reads of each request in *got.
func buildStub(t *testing.T, pattern string, got *[]buildReq) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		*got = append(*got, readBuildReq(t, r))
		io.WriteString(w, "{\"workspace\":{\"name\":\"demo\",\"id\":\"1a2b3c4d5e6f\"}}\n")
	})
	return stubServer(t, mux)
}

// testBuildSendsSecrets runs the build command cmd against pattern twice:
// with TOKEN set the resolved list rides in the spec part and the command
// prints want; with TOKEN unset it fails before any request.
func testBuildSendsSecrets(t *testing.T, cmd, pattern, want string) {
	dir := writeSecretsSpec(t)
	var got []buildReq
	sock := buildStub(t, pattern, &got)
	var out, errb bytes.Buffer
	code := run(ctx, []string{cmd, "-f", filepath.Join(dir, "hvm.yaml")}, &out, &errb, envWith(sock, map[string]string{"TOKEN": "t"}))
	require.Equal(t, 0, code, errb.String())
	assert.Equal(t, want, out.String())
	require.Len(t, got, 1)
	assert.Equal(t, resolvedSecrets(), got[0].spec.Secrets)
	// The default secrets file and hvm.yaml sit in the context and are
	// never packed.
	assert.ElementsMatch(t, []string{"Dockerfile.hvm", "npmrc"}, got[0].names)

	got = nil
	out.Reset()
	errb.Reset()
	code = run(ctx, []string{cmd, "-f", filepath.Join(dir, "hvm.yaml")}, &out, &errb, envWith(sock, nil))
	assert.Equal(t, 1, code)
	assert.Equal(t, "hvm: secret TOKEN: variable TOKEN is not set\n", errb.String())
	assert.Empty(t, out.String())
	assert.Empty(t, got)
}

func TestCreateSendsSecrets(t *testing.T) {
	testBuildSendsSecrets(t, "create", "POST /v1/workspaces", "created demo (1a2b3c4d5e6f)\n")
}

func TestRebuildSendsSecrets(t *testing.T) {
	testBuildSendsSecrets(t, "rebuild", "POST /v1/workspaces/demo/rebuild", "rebuilt demo (1a2b3c4d5e6f)\n")
}

// rebuild --drop-data sends drop_data=true; without it no drop_data is sent.
func TestRebuildDropDataFlag(t *testing.T) {
	dir := writeSecretsSpec(t)
	var got []buildReq
	env := envWith(buildStub(t, "POST /v1/workspaces/demo/rebuild", &got), map[string]string{"TOKEN": "t"})
	for _, args := range [][]string{
		{"rebuild", "--drop-data", "-f", filepath.Join(dir, "hvm.yaml")},
		{"rebuild", "-f", filepath.Join(dir, "hvm.yaml")},
	} {
		var out, errb bytes.Buffer
		require.Equal(t, 0, run(ctx, args, &out, &errb, env), errb.String())
		assert.Equal(t, "rebuilt demo (1a2b3c4d5e6f)\n", out.String())
	}
	require.Len(t, got, 2)
	assert.Equal(t, "true", got[0].dropData)
	assert.Empty(t, got[1].dropData)
}

// resize takes no --secrets: it never resolves secrets.
func TestResizeSecretsFlagIsUsage(t *testing.T) {
	var out, errb bytes.Buffer
	assert.Equal(t, 2, run(ctx, []string{"--socket", stubServer(t, http.NewServeMux()), "resize", "-f", "x", "--secrets", "y"}, &out, &errb, noEnv))
	assert.Contains(t, errb.String(), usage)
	assert.Empty(t, out.String())
}

// resize sends no build paths, so it needs no Dockerfile, and it never opens
// the secrets file next to hvm.yaml: one that cannot be read or parsed is no
// error.
func TestResizeWithoutDockerfile(t *testing.T) {
	dir := writeSecretsSpec(t)
	require.NoError(t, os.Remove(filepath.Join(dir, "Dockerfile.hvm")))
	secretsFile := filepath.Join(dir, "hvm.secrets.yaml")
	require.NoError(t, os.WriteFile(secretsFile, []byte("[\n"), 0o600))
	require.NoError(t, os.Chmod(secretsFile, 0))
	mux := http.NewServeMux()
	var body map[string]any
	mux.HandleFunc("POST /v1/workspaces/demo/resize", func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		json.NewEncoder(w).Encode(api.Workspace{Name: "demo", ID: "1a2b3c4d5e6f"})
	})
	var out, errb bytes.Buffer
	code := run(ctx, []string{"resize", "-f", filepath.Join(dir, "hvm.yaml")}, &out, &errb, envWith(stubServer(t, mux), nil))
	require.Equal(t, 0, code, errb.String())
	assert.Equal(t, "resized demo (1a2b3c4d5e6f)\n", out.String())
	assert.Empty(t, errb.String())
	require.NotNil(t, body)
	assert.NotContains(t, body, "secrets")
	assert.Equal(t, "demo", body["name"])
}

func TestInspectShowsSecretInfo(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/workspaces/{name}", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(api.Workspace{Name: "demo", Secrets: []api.SecretInfo{{Name: "TOKEN", Export: true}}})
	})
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"--socket", stubServer(t, mux), "inspect", "demo"}, &out, &errb, noEnv), errb.String())
	assert.Contains(t, out.String(), "\n  \"secrets\": [\n    {\n      \"name\": \"TOKEN\",\n      \"export\": true\n    }\n  ]")
}

// Only the hvm.yaml named by -f stays out of the build context: under
// another name it is left out while a stray hvm.yaml beside it is packed.
func TestCreateNeverPacksSpecFile(t *testing.T) {
	var got []buildReq
	env := envWith(buildStub(t, "POST /v1/workspaces", &got), map[string]string{"TOKEN": "t"})

	dir := writeSecretsSpec(t)
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"create", "-f", filepath.Join(dir, "hvm.yaml")}, &out, &errb, env), errb.String())
	require.Len(t, got, 1)
	assert.Contains(t, got[0].names, "Dockerfile.hvm")
	assert.NotContains(t, got[0].names, "hvm.yaml")
	assert.NotContains(t, got[0].names, "hvm.secrets.yaml")

	got = nil
	dir = writeSecretsSpec(t)
	require.NoError(t, os.Rename(filepath.Join(dir, "hvm.yaml"), filepath.Join(dir, "other.yaml")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "hvm.yaml"), []byte("name: stray\n"), 0o644))
	out.Reset()
	errb.Reset()
	require.Equal(t, 0, run(ctx, []string{"create", "-f", filepath.Join(dir, "other.yaml")}, &out, &errb, env), errb.String())
	require.Len(t, got, 1)
	assert.ElementsMatch(t, []string{"hvm.yaml", "Dockerfile.hvm", "npmrc"}, got[0].names)
}

// The secrets file stays out of the build context wherever it sits in it,
// also when the context is reached through a symlink; one outside the
// context leaves the context whole.
func TestCreateNeverPacksSecretsFile(t *testing.T) {
	var got []buildReq
	sock := buildStub(t, "POST /v1/workspaces", &got)
	env := envWith(sock, map[string]string{"TOKEN": "t"})
	create := func(args ...string) []string {
		t.Helper()
		got = nil
		var out, errb bytes.Buffer
		require.Equal(t, 0, run(ctx, append([]string{"create"}, args...), &out, &errb, env), errb.String())
		require.Len(t, got, 1)
		return got[0].names
	}

	// --secrets naming another file inside the context.
	dir := writeSecretsSpec(t)
	require.NoError(t, os.Remove(filepath.Join(dir, "hvm.secrets.yaml")))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "mine.yaml"), []byte("npmrc:\n  value: v\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "keep"), nil, 0o644))
	names := create("-f", filepath.Join(dir, "hvm.yaml"), "--secrets", filepath.Join(dir, "sub", "mine.yaml"))
	assert.ElementsMatch(t, []string{"Dockerfile.hvm", "npmrc", "sub", "sub/keep"}, names)

	// --secrets naming another file inside the context while the default
	// file is there too: neither is packed.
	dir = writeSecretsSpec(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "other.yaml"), []byte("npmrc:\n  value: v\n"), 0o600))
	names = create("-f", filepath.Join(dir, "hvm.yaml"), "--secrets", filepath.Join(dir, "other.yaml"))
	assert.ElementsMatch(t, []string{"Dockerfile.hvm", "npmrc"}, names)

	// The default file next to an hvm.yaml reached through a symlink.
	dir = writeSecretsSpec(t)
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(dir, link))
	names = create("-f", filepath.Join(link, "hvm.yaml"))
	assert.ElementsMatch(t, []string{"Dockerfile.hvm", "npmrc"}, names)

	// A secrets file reached through a symlink inside the context: neither
	// the link nor its target is packed.
	dir = writeSecretsSpec(t)
	require.NoError(t, os.Rename(filepath.Join(dir, "hvm.secrets.yaml"), filepath.Join(dir, "real.yaml")))
	require.NoError(t, os.Symlink("real.yaml", filepath.Join(dir, "hvm.secrets.yaml")))
	names = create("-f", filepath.Join(dir, "hvm.yaml"))
	assert.ElementsMatch(t, []string{"Dockerfile.hvm", "npmrc"}, names)

	// --secrets outside the context packs the rest of the context.
	dir = writeSecretsSpec(t)
	require.NoError(t, os.Remove(filepath.Join(dir, "hvm.secrets.yaml")))
	other := filepath.Join(t.TempDir(), "mine.yaml")
	require.NoError(t, os.WriteFile(other, []byte("npmrc:\n  value: v\n"), 0o600))
	names = create("-f", filepath.Join(dir, "hvm.yaml"), "--secrets", other)
	assert.ElementsMatch(t, []string{"Dockerfile.hvm", "npmrc"}, names)
}

// Without -f each command reads hvm.yaml from the current directory, with
// the hvm.secrets.yaml next to it.
func TestSpecFromCurrentDirectory(t *testing.T) {
	t.Chdir(writeSecretsSpec(t))
	vars := map[string]string{"TOKEN": "t"}
	for _, tc := range []struct{ cmd, pattern, want string }{
		{"create", "POST /v1/workspaces", "created demo (1a2b3c4d5e6f)\n"},
		{"rebuild", "POST /v1/workspaces/demo/rebuild", "rebuilt demo (1a2b3c4d5e6f)\n"},
	} {
		var got []buildReq
		var out, errb bytes.Buffer
		code := run(ctx, []string{tc.cmd}, &out, &errb, envWith(buildStub(t, tc.pattern, &got), vars))
		require.Equal(t, 0, code, errb.String())
		assert.Equal(t, tc.want, out.String(), tc.cmd)
		require.Len(t, got, 1, tc.cmd)
		assert.Equal(t, resolvedSecrets(), got[0].spec.Secrets, tc.cmd)
		assert.ElementsMatch(t, []string{"Dockerfile.hvm", "npmrc"}, got[0].names, tc.cmd)
	}

	var got [][]api.Secret
	state := "stopped"
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"secrets"}, &out, &errb, envWith(secretsStub(t, &got, &state), vars)), errb.String())
	assert.Equal(t, "secrets of demo updated\n", out.String())
	assert.Equal(t, [][]api.Secret{resolvedSecrets()}, got)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/demo/resize", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(api.Workspace{Name: "demo", ID: "1a2b3c4d5e6f"})
	})
	out.Reset()
	errb.Reset()
	require.Equal(t, 0, run(ctx, []string{"resize"}, &out, &errb, envWith(stubServer(t, mux), nil)), errb.String())
	assert.Equal(t, "resized demo (1a2b3c4d5e6f)\n", out.String())
}

// -f beats an hvm.yaml in the current directory.
func TestSpecFlagBeatsCurrentDirectory(t *testing.T) {
	dir := writeSecretsSpec(t)
	cwd := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(cwd, "hvm.yaml"), []byte("name: other\n"), 0o644))
	t.Chdir(cwd)
	var got [][]api.Secret
	state := "stopped"
	var out, errb bytes.Buffer
	env := envWith(secretsStub(t, &got, &state), map[string]string{"TOKEN": "t"})
	require.Equal(t, 0, run(ctx, []string{"secrets", "-f", filepath.Join(dir, "hvm.yaml")}, &out, &errb, env), errb.String())
	assert.Equal(t, [][]api.Secret{resolvedSecrets()}, got)
}

// Without -f and without hvm.yaml in the current directory a command is a
// usage error that says so.
func TestSpecMissingInCurrentDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, args := range [][]string{
		{"create"},
		{"rebuild"},
		{"resize"},
		{"secrets"},
		{"secrets", "--secrets", "hvm.secrets.yaml"},
	} {
		var out, errb bytes.Buffer
		assert.Equal(t, 2, run(ctx, args, &out, &errb, noEnv), "%q", args)
		assert.Equal(t, "hvm: no -f given and no hvm.yaml in the current directory\n", errb.String(), "%q", args)
		assert.Empty(t, out.String(), "%q", args)
	}
}

// writeCheckSpec writes an hvm.yaml for demo with body as its secrets list
// and its Dockerfile.hvm to a new directory, and returns the directory.
func writeCheckSpec(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "hvm.yaml"), []byte("name: demo\nsecrets:\n"+body), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Dockerfile.hvm"), []byte("FROM ubuntu:24.04\n"), 0o644))
	return dir
}

const (
	checkA = "  - name: A\n    env: A\n"
	checkB = "  - name: B\n    optional: true\n    file: missing\n"
	checkC = "  - name: C\n    env: C\n"
)

func TestSecretsCheckTable(t *testing.T) {
	sock := stubServer(t, http.NewServeMux())
	vars := map[string]string{"A": "secret-a"}

	dir := writeCheckSpec(t, checkA+checkB+checkC)
	abs := filepath.Join(dir, "missing")
	src := len("file "+abs) + 2
	want := fmt.Sprintf("%-6s%-*s%s\n", "NAME", src, "SOURCE", "STATUS") +
		fmt.Sprintf("%-6s%-*s%s\n", "A", src, "env A", "ok") +
		fmt.Sprintf("%-6s%-*s%s\n", "B", src, "file "+abs, "optional, missing: open "+abs+": no such file or directory") +
		fmt.Sprintf("%-6s%-*s%s\n", "C", src, "env C", "missing: variable C is not set")
	var out, errb bytes.Buffer
	code := run(ctx, []string{"secrets", "--check", "-f", filepath.Join(dir, "hvm.yaml")}, &out, &errb, envWith(sock, vars))
	assert.Equal(t, 1, code)
	assert.Equal(t, want, out.String())
	assert.Empty(t, errb.String())
	assert.NotContains(t, out.String(), "secret-a")

	// Only an optional secret missing is success.
	dir = writeCheckSpec(t, checkA+checkB)
	abs = filepath.Join(dir, "missing")
	src = len("file "+abs) + 2
	want = fmt.Sprintf("%-6s%-*s%s\n", "NAME", src, "SOURCE", "STATUS") +
		fmt.Sprintf("%-6s%-*s%s\n", "A", src, "env A", "ok") +
		fmt.Sprintf("%-6s%-*s%s\n", "B", src, "file "+abs, "optional, missing: open "+abs+": no such file or directory")
	out.Reset()
	code = run(ctx, []string{"secrets", "-f", filepath.Join(dir, "hvm.yaml"), "--check"}, &out, &errb, envWith(sock, vars))
	assert.Equal(t, 0, code, errb.String())
	assert.Equal(t, want, out.String())
	assert.Empty(t, errb.String())

	// A flagged value that is not a key is missing, and never printed.
	dir = writeCheckSpec(t, checkA+"  - name: K\n    ssh_key: true\n    env: K\n")
	want = fmt.Sprintf("%-6s%-8s%s\n", "NAME", "SOURCE", "STATUS") +
		fmt.Sprintf("%-6s%-8s%s\n", "A", "env A", "ok") +
		fmt.Sprintf("%-6s%-8s%s\n", "K", "env K", "missing: not an openssh private key")
	out.Reset()
	code = run(ctx, []string{"secrets", "--check", "-f", filepath.Join(dir, "hvm.yaml")}, &out, &errb, envWith(sock, map[string]string{"A": "secret-a", "K": "nope"}))
	assert.Equal(t, 1, code)
	assert.Equal(t, want, out.String())
	assert.Empty(t, errb.String())
	assert.NotContains(t, out.String(), "nope")
}

func TestSecretsCheckNeverCallsServer(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	})
	sock := stubServer(t, mux)
	dir := writeCheckSpec(t, checkA+checkC)
	for _, args := range [][]string{
		{"secrets", "--check", "-f", filepath.Join(dir, "hvm.yaml")},
		{"--socket", sock, "secrets", "--check", "-f", filepath.Join(dir, "hvm.yaml")},
	} {
		var out, errb bytes.Buffer
		assert.Equal(t, 0, run(ctx, args, &out, &errb, envWith(sock, map[string]string{"A": "a", "C": "c"})), errb.String())
		assert.Contains(t, out.String(), "NAME")
		assert.Empty(t, errb.String())
	}
}

func TestSecretsSkipsOptional(t *testing.T) {
	var got [][]api.Secret
	state := "stopped"
	sock := secretsStub(t, &got, &state)
	dir := writeCheckSpec(t, checkA+"  - name: B\n    optional: true\n")
	var out, errb bytes.Buffer
	code := run(ctx, []string{"secrets", "-f", filepath.Join(dir, "hvm.yaml")}, &out, &errb, envWith(sock, map[string]string{"A": "a"}))
	require.Equal(t, 0, code, errb.String())
	assert.Equal(t, "secret B: not set, skipped\n", errb.String())
	assert.Equal(t, "secrets of demo updated\n", out.String())
	assert.Equal(t, [][]api.Secret{{{Name: "A", Value: []byte("a")}}}, got)
}

// writeFileSecretSpec writes writeCheckSpec's workspace declaring A, read
// from the file a beside hvm.yaml, and that file, and returns hvm.yaml's
// path: a spec whose secrets resolve without the environment.
func writeFileSecretSpec(t *testing.T) string {
	t.Helper()
	dir := writeCheckSpec(t, "  - name: A\n    file: a\n")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a"), []byte("secret-a"), 0o600))
	return filepath.Join(dir, "hvm.yaml")
}

// hvm secrets --check runs before the endpoint is resolved: an unknown
// context, named by --context or by $HVM_CONTEXT, does not stop it, while
// hvm secrets itself fails on it.
func TestSecretsCheckIgnoresContext(t *testing.T) {
	noSSH(t)
	vars := map[string]string{}
	getenv, _ := remoteEnv(t, vars)
	yaml := writeFileSecretSpec(t)
	for _, tc := range []struct {
		name, env string
		global    []string
	}{
		{"flag", "", []string{"--context", "nosuch"}},
		{"variable", "nosuch", nil},
	} {
		vars["HVM_CONTEXT"] = tc.env
		code, out, errb := runHVM(getenv, slices.Concat(tc.global, []string{"secrets", "--check", "-f", yaml})...)
		assert.Equal(t, 0, code, tc.name)
		assert.Contains(t, out, "NAME", tc.name)
		assert.Empty(t, errb, tc.name)

		code, out, errb = runHVM(getenv, slices.Concat(tc.global, []string{"secrets", "-f", yaml})...)
		assert.Equal(t, 1, code, tc.name)
		assert.NotEmpty(t, errb, tc.name)
		assert.Empty(t, out, tc.name)
	}
}

// A flag secrets does not know is a usage error printed once, with --check
// as without it.
func TestSecretsCheckUsage(t *testing.T) {
	for _, args := range [][]string{
		{"secrets", "--check", "--bogus"},
		{"secrets", "--bogus"},
	} {
		var out, errb bytes.Buffer
		assert.Equal(t, 2, run(ctx, args, &out, &errb, noEnv), "%q", args)
		assert.Equal(t, 1, strings.Count(errb.String(), usage), "%q", args)
		assert.Empty(t, out.String(), "%q", args)
	}
}

// A build-only secret never reaches hvmd's secrets route, while --check
// still reports it.
func TestSecretsLeavesBuildOnlyOut(t *testing.T) {
	var got [][]api.Secret
	state := "stopped"
	sock := secretsStub(t, &got, &state)
	dir := writeCheckSpec(t, checkA+"  - name: K\n    build_only: true\n    file: k\n")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "k"), []byte("build"), 0o600))
	env := envWith(sock, map[string]string{"A": "a"})

	var out, errb bytes.Buffer
	code := run(ctx, []string{"secrets", "-f", filepath.Join(dir, "hvm.yaml")}, &out, &errb, env)
	require.Equal(t, 0, code, errb.String())
	assert.Equal(t, [][]api.Secret{{{Name: "A", Value: []byte("a")}}}, got)

	out.Reset()
	code = run(ctx, []string{"secrets", "--check", "-f", filepath.Join(dir, "hvm.yaml")}, &out, &errb, env)
	require.Equal(t, 0, code, errb.String())
	var names []string
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		names = append(names, strings.Fields(line)[0])
	}
	assert.Equal(t, []string{"NAME", "A", "K"}, names)
	assert.Empty(t, errb.String())
}

// TestSecretsInterruptAfterLostStreamExits130 is Ctrl-C on hvm secrets
// through a context: the interrupt reaches ssh too, which may exit, ending
// the stream, before hvm's own signal handling cancels ctx. The interrupt
// still wins.
func TestSecretsInterruptAfterLostStreamExits130(t *testing.T) {
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /v1/workspaces/demo/secrets", func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/x-ndjson")
		io.WriteString(w, "{\"log\":\"hvm: on_secrets 1/1: sleep 600\"}\n")
		w.(http.Flusher).Flush()
		conn, _, err := w.(http.Hijacker).Hijack()
		if assert.NoError(t, err) {
			conn.Close()
		}
		time.AfterFunc(50*time.Millisecond, cancel)
	})
	fakeSSH(t, "relay", stubServer(t, mux))
	getenv, path := remoteEnv(t, nil)
	writeContexts(t, path, "box")

	var out, errb bytes.Buffer
	assert.Equal(t, 130, run(cctx, []string{"secrets", "-f", writeFileSecretSpec(t)}, &out, &errb, getenv))
	assert.Equal(t, "hvm: on_secrets 1/1: sleep 600\n", out.String())
	assert.Empty(t, errb.String())
}

// TestSecretsCheckPassphrase pins the SOURCE column of a key with a
// passphrase source and the status of a wrong passphrase, never printed.
func TestSecretsCheckPassphrase(t *testing.T) {
	sock := stubServer(t, http.NewServeMux())
	dir := writeCheckSpec(t, "  - name: K\n    ssh_key: true\n    file: key\n    passphrase: {env: P}\n")
	key := filepath.Join(dir, "key")
	require.NoError(t, os.WriteFile(key, sshkeytest.Encrypted(t), 0o600))
	src := "file " + key + " + passphrase env P"
	args := []string{"secrets", "--check", "-f", filepath.Join(dir, "hvm.yaml")}

	want := fmt.Sprintf("%-6s%-*s%s\n", "NAME", len(src)+2, "SOURCE", "STATUS") +
		fmt.Sprintf("%-6s%-*s%s\n", "K", len(src)+2, src, "ok")
	var out, errb bytes.Buffer
	code := run(ctx, args, &out, &errb, envWith(sock, map[string]string{"P": "pass"}))
	assert.Equal(t, 0, code, errb.String())
	assert.Equal(t, want, out.String())
	assert.Empty(t, errb.String())

	want = fmt.Sprintf("%-6s%-*s%s\n", "NAME", len(src)+2, "SOURCE", "STATUS") +
		fmt.Sprintf("%-6s%-*s%s\n", "K", len(src)+2, src, "missing: wrong passphrase")
	out.Reset()
	code = run(ctx, args, &out, &errb, envWith(sock, map[string]string{"P": "nope-pass"}))
	assert.Equal(t, 1, code)
	assert.Equal(t, want, out.String())
	assert.Empty(t, errb.String())
	assert.NotContains(t, out.String(), "nope-pass")
}

// TestSecretsWrongPassphraseSendsNothing pins that hvm secrets fails on a
// wrong passphrase before it reaches hvmd, and sends the decrypted key on
// the right one.
func TestSecretsWrongPassphraseSendsNothing(t *testing.T) {
	var got [][]api.Secret
	state := "stopped"
	sock := secretsStub(t, &got, &state)
	dir := writeCheckSpec(t, "  - name: K\n    ssh_key: true\n    file: key\n    passphrase: {env: P}\n")
	encrypted := sshkeytest.Encrypted(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "key"), encrypted, 0o600))
	args := []string{"secrets", "-f", filepath.Join(dir, "hvm.yaml")}

	var out, errb bytes.Buffer
	code := run(ctx, args, &out, &errb, envWith(sock, map[string]string{"P": "nope-pass"}))
	assert.Equal(t, 1, code)
	assert.Equal(t, "hvm: secret K: wrong passphrase\n", errb.String())
	assert.Empty(t, got)

	errb.Reset()
	code = run(ctx, args, &out, &errb, envWith(sock, map[string]string{"P": "pass"}))
	require.Equal(t, 0, code, errb.String())
	require.Len(t, got, 1)
	require.Len(t, got[0], 1)
	assert.NotEqual(t, encrypted, got[0][0].Value)
	assert.True(t, bytes.HasPrefix(got[0][0].Value, []byte("-----BEGIN OPENSSH PRIVATE KEY-----\n")))
}
