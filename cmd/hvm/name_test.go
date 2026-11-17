package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/kenaucly/hvm/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// namePattern is the pattern a workspace name must match, as the messages
// print it.
const namePattern = `^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$`

// specCommands are the commands that read an hvm.yaml and take --name, the
// secrets verb with and without --check.
var specCommands = [][]string{
	{"create"},
	{"apply"},
	{"rebuild"},
	{"resize"},
	{"secrets"},
	{"secrets", "--check"},
}

// runName runs hvm with args against the stub at sock, TOKEN set so
// writeSecretsSpec's secrets resolve, and returns the exit status, stdout
// and stderr.
func runName(sock string, args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(ctx, args, &out, &errb, envWith(sock, map[string]string{"TOKEN": "t"}))
	return code, out.String(), errb.String()
}

// writeNamelessSpec writes an hvm.yaml that has no name and its
// Dockerfile.hvm to a new directory, and returns the YAML's path.
func writeNamelessSpec(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "hvm.yaml"), []byte("resources:\n  vcpus: 1\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Dockerfile.hvm"), []byte("FROM ubuntu:24.04\n"), 0o644))
	return filepath.Join(dir, "hvm.yaml")
}

// resizeStub serves the resize route of name alone, answering name and
// storing the spec it received in *got.
func resizeStub(t *testing.T, name string, got *api.CreateSpec) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/"+name+"/resize", func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, json.NewDecoder(r.Body).Decode(got))
		json.NewEncoder(w).Encode(api.Workspace{Name: name, ID: "1a2b3c4d5e6f"})
	})
	return stubServer(t, mux)
}

func TestNameFlagCreate(t *testing.T) {
	path := filepath.Join(writeSecretsSpec(t), "hvm.yaml")
	var got []buildReq
	code, _, errb := runName(buildStub(t, "POST /v1/workspaces", &got), "create", "-f", path, "--name", "web-2")
	require.Equal(t, 0, code, errb)
	require.Len(t, got, 1)
	assert.Equal(t, "web-2", got[0].spec.Name)
}

func TestNameFlagRebuild(t *testing.T) {
	path := filepath.Join(writeSecretsSpec(t), "hvm.yaml")
	var got []buildReq
	code, _, errb := runName(buildStub(t, "POST /v1/workspaces/web-2/rebuild", &got), "rebuild", "-f", path, "--name", "web-2")
	require.Equal(t, 0, code, errb)
	require.Len(t, got, 1)
	assert.Equal(t, "web-2", got[0].spec.Name)
}

func TestNameFlagResize(t *testing.T) {
	path := filepath.Join(writeSecretsSpec(t), "hvm.yaml")
	var got api.CreateSpec
	code, out, errb := runName(resizeStub(t, "web-2", &got), "resize", "-f", path, "--name", "web-2")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "resized web-2 (1a2b3c4d5e6f)\n", out)
	assert.Equal(t, "web-2", got.Name)

	// The YAML's own name given as the flag is the YAML's workspace.
	got = api.CreateSpec{}
	code, out, errb = runName(resizeStub(t, "demo", &got), "resize", "-f", path, "--name", "demo")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "resized demo (1a2b3c4d5e6f)\n", out)
	assert.Equal(t, "demo", got.Name)
}

func TestNameFlagSecrets(t *testing.T) {
	path := filepath.Join(writeSecretsSpec(t), "hvm.yaml")
	var got [][]api.Secret
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /v1/workspaces/web-2/secrets", func(w http.ResponseWriter, r *http.Request) {
		var req api.SecretsRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		got = append(got, req.Secrets)
		json.NewEncoder(w).Encode(api.CreateEvent{Workspace: &api.Workspace{Name: "web-2", State: "stopped"}})
	})
	code, out, errb := runName(stubServer(t, mux), "secrets", "-f", path, "--name", "web-2")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "secrets of web-2 updated\n", out)
	assert.Equal(t, [][]api.Secret{resolvedSecrets()}, got)
}

// Every step of an apply goes to the workspace --name gives: the stub
// serves no route of demo, the YAML's name, so a step aimed at it fails.
func TestApplyNameFlagAimsEveryStep(t *testing.T) {
	path := filepath.Join(writeSecretsSpec(t), "hvm.yaml")
	const base = "/v1/workspaces/web-2"
	var (
		mu     sync.Mutex
		served []string
		plan   api.PlanRequest
	)
	record := func(r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		served = append(served, r.Method+" "+r.URL.Path)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+base+"/plan", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&plan))
		json.NewEncoder(w).Encode(api.Plan{Steps: []api.PlanStep{
			{Op: "stop", Reason: "workspace is running"},
			{Op: "resize", Reason: "memory_mib 2048 to 4096"},
			{Op: "secrets", Reason: "2 declared"},
			{Op: "start"},
		}})
	})
	mux.HandleFunc("POST "+base+"/stop", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		json.NewEncoder(w).Encode(api.Workspace{Name: "web-2", ID: "1a2b3c4d5e6f", State: "stopped"})
	})
	mux.HandleFunc("POST "+base+"/resize", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		json.NewEncoder(w).Encode(api.Workspace{Name: "web-2", ID: "1a2b3c4d5e6f", State: "stopped"})
	})
	mux.HandleFunc("PUT "+base+"/secrets", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		json.NewEncoder(w).Encode(api.CreateEvent{Workspace: &api.Workspace{Name: "web-2", State: "stopped"}})
	})
	mux.HandleFunc("POST "+base+"/start", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		io.WriteString(w, "{\"workspace\":{\"name\":\"web-2\",\"state\":\"running\"}}\n")
	})
	code, out, errb := runName(stubServer(t, mux), "apply", "-f", path, "--name", "web-2")
	require.Equal(t, 0, code, errb)
	assert.Empty(t, errb)
	assert.Equal(t, []string{
		"POST " + base + "/plan",
		"POST " + base + "/stop",
		"POST " + base + "/resize",
		"PUT " + base + "/secrets",
		"POST " + base + "/start",
	}, served)
	assert.Equal(t, "web-2", plan.Spec.Name)
	assert.True(t, strings.HasPrefix(out, "plan for web-2:\n"), out)
	assert.True(t, strings.HasSuffix(out, "applied web-2\n"), out)
	assert.NotContains(t, out, "demo")
}

// A YAML without a name fails before anything is sent unless --name gives
// one.
func TestNamelessSpecNeedsFlag(t *testing.T) {
	path := writeNamelessSpec(t)
	sock := stubServer(t, http.NewServeMux())
	for _, cmd := range specCommands {
		code, out, errb := runName(sock, append(append([]string{}, cmd...), "-f", path)...)
		assert.Equal(t, 1, code, "%q", cmd)
		assert.Equal(t, "hvm: "+path+": name: must match "+namePattern+", got \"\"\n", errb, "%q", cmd)
		assert.Empty(t, out, "%q", cmd)
	}

	code, out, errb := runName(sock, "secrets", "--check", "-f", path, "--name", "web-2")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "NAME  SOURCE  STATUS\n", out)

	var got api.CreateSpec
	code, out, errb = runName(resizeStub(t, "web-2", &got), "resize", "-f", path, "--name", "web-2")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "resized web-2 (1a2b3c4d5e6f)\n", out)
	assert.Equal(t, "web-2", got.Name)
	if assert.NotNil(t, got.Resources.VCPUs) {
		assert.Equal(t, 1, *got.Resources.VCPUs)
	}
}

// A --name that does not fit, the empty one included, is a command-line
// mistake on every command that takes it: nothing is read or sent.
func TestNameFlagRefused(t *testing.T) {
	path := filepath.Join(writeSecretsSpec(t), "hvm.yaml")
	sock := stubServer(t, http.NewServeMux())
	for _, cmd := range specCommands {
		for _, tc := range []struct {
			args []string
			got  string
		}{
			{[]string{"--name", "Bad"}, "Bad"},
			{[]string{"--name", ""}, ""},
			{[]string{"--name="}, ""},
			{[]string{"--name", "web-"}, "web-"},
		} {
			args := append(append(append([]string{}, cmd...), "-f", path), tc.args...)
			code, out, errb := runName(sock, args...)
			assert.Equal(t, 2, code, "%q", args)
			assert.Equal(t, "hvm: --name: must match "+namePattern+", got \""+tc.got+"\"\n", errb, "%q", args)
			assert.Empty(t, out, "%q", args)
		}
	}

	// The flag is checked before -f is resolved: in a directory without an
	// hvm.yaml the --name error wins.
	t.Chdir(t.TempDir())
	for _, cmd := range specCommands {
		args := append(append([]string{}, cmd...), "--name", "Bad")
		code, out, errb := runName(sock, args...)
		assert.Equal(t, 2, code, "%q", args)
		assert.Equal(t, "hvm: --name: must match "+namePattern+", got \"Bad\"\n", errb, "%q", args)
		assert.Empty(t, out, "%q", args)
	}
}

// hvm secrets refuses a bad --name before it resolves the endpoint, so a
// context that does not exist does not hide the mistake.
func TestNameFlagRefusedBeforeContext(t *testing.T) {
	noSSH(t)
	getenv, _ := remoteEnv(t, map[string]string{})
	yaml := writeFileSecretSpec(t)
	code, out, errb := runHVM(getenv, "--context", "nosuch", "secrets", "-f", yaml, "--name", "Bad")
	assert.Equal(t, 2, code)
	assert.Equal(t, "hvm: --name: must match "+namePattern+", got \"Bad\"\n", errb)
	assert.Empty(t, out)
}

// The create and rebuild steps of an apply build the workspace --name
// gives: the spec they send carries it, and the rebuild goes to its route.
func TestApplyNameFlagBuildSteps(t *testing.T) {
	path := filepath.Join(writeSecretsSpec(t), "hvm.yaml")
	for _, tc := range []struct {
		step api.PlanStep
		want string
	}{
		{api.PlanStep{Op: "create", Reason: "no such workspace"}, "created web-2 (1a2b3c4d5e6f)\n"},
		{api.PlanStep{Op: "rebuild", Reason: "build context changed"}, "rebuilt web-2 (1a2b3c4d5e6f)\n"},
	} {
		var (
			mu     sync.Mutex
			builds []buildReq
		)
		build := func(w http.ResponseWriter, r *http.Request) {
			req := readBuildReq(t, r)
			mu.Lock()
			builds = append(builds, req)
			mu.Unlock()
			io.WriteString(w, "{\"workspace\":{\"name\":\"web-2\",\"id\":\"1a2b3c4d5e6f\"}}\n")
		}
		mux := http.NewServeMux()
		mux.HandleFunc("POST /v1/workspaces/web-2/plan", func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(api.Plan{Steps: []api.PlanStep{tc.step, {Op: "start"}}})
		})
		switch tc.step.Op {
		case "create":
			mux.HandleFunc("POST /v1/workspaces", build)
		case "rebuild":
			mux.HandleFunc("POST /v1/workspaces/web-2/rebuild", build)
		}
		mux.HandleFunc("POST /v1/workspaces/web-2/start", func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "{\"workspace\":{\"name\":\"web-2\",\"state\":\"running\"}}\n")
		})
		code, out, errb := runName(stubServer(t, mux), "apply", "-f", path, "--name", "web-2")
		require.Equal(t, 0, code, "%s: %s", tc.step.Op, errb)
		require.Len(t, builds, 1, tc.step.Op)
		assert.Equal(t, "web-2", builds[0].spec.Name, tc.step.Op)
		assert.Contains(t, out, tc.want, tc.step.Op)
		assert.True(t, strings.HasSuffix(out, "applied web-2\n"), out)
		assert.NotContains(t, out, "demo", tc.step.Op)
	}
}
