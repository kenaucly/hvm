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
	"sync"
	"testing"
	"time"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/buildctx"
	"github.com/kenaucly/hvm/image"
	"github.com/kenaucly/hvm/internal/sshkey/sshkeytest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The requests applyStub serves, as it records them.
const (
	planReq    = "POST /v1/workspaces/demo/plan"
	createReq  = "POST /v1/workspaces"
	stopReq    = "POST /v1/workspaces/demo/stop"
	rebuildReq = "POST /v1/workspaces/demo/rebuild"
	resizeReq  = "POST /v1/workspaces/demo/resize"
	secretsReq = "PUT /v1/workspaces/demo/secrets"
	startReq   = "POST /v1/workspaces/demo/start"
)

// applyStub serves the routes hvm apply calls for demo, recording each
// request it serves as "METHOD PATH". The plan route answers plan; create
// and rebuild a build log line and demo; stop and resize demo; secrets demo
// stopped, unchanged when unchanged is set; start a hook's output and demo
// running. A handler in override serves the request it is keyed by instead.
type applyStub struct {
	t         *testing.T
	plan      api.Plan
	unchanged bool
	override  map[string]http.HandlerFunc

	mu      sync.Mutex
	served  []string
	planReq api.PlanRequest
	builds  []buildReq
	resize  map[string]any
	secrets [][]api.Secret
}

func (s *applyStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := r.Method + " " + r.URL.Path
	s.mu.Lock()
	s.served = append(s.served, key)
	s.mu.Unlock()
	if h := s.override[key]; h != nil {
		h(w, r)
		return
	}
	switch key {
	case planReq:
		var req api.PlanRequest
		assert.NoError(s.t, json.NewDecoder(r.Body).Decode(&req))
		s.mu.Lock()
		s.planReq = req
		s.mu.Unlock()
		json.NewEncoder(w).Encode(s.plan)
	case createReq, rebuildReq:
		req := readBuildReq(s.t, r)
		s.mu.Lock()
		s.builds = append(s.builds, req)
		s.mu.Unlock()
		io.WriteString(w, "{\"log\":\"#1 FROM ubuntu:24.04\"}\n{\"workspace\":{\"name\":\"demo\",\"id\":\"1a2b3c4d5e6f\"}}\n")
	case stopReq:
		json.NewEncoder(w).Encode(api.Workspace{Name: "demo", ID: "1a2b3c4d5e6f", State: "stopped"})
	case resizeReq:
		var body map[string]any
		assert.NoError(s.t, json.NewDecoder(r.Body).Decode(&body))
		s.mu.Lock()
		s.resize = body
		s.mu.Unlock()
		json.NewEncoder(w).Encode(api.Workspace{Name: "demo", ID: "1a2b3c4d5e6f", State: "stopped"})
	case secretsReq:
		var req api.SecretsRequest
		assert.NoError(s.t, json.NewDecoder(r.Body).Decode(&req))
		s.mu.Lock()
		s.secrets = append(s.secrets, req.Secrets)
		s.mu.Unlock()
		json.NewEncoder(w).Encode(api.CreateEvent{Workspace: &api.Workspace{Name: "demo", State: "stopped"}, Unchanged: s.unchanged})
	case startReq:
		io.WriteString(w, "{\"log\":\"hvm: on_create 1/1: echo one\"}\n{\"log\":\"one\"}\n{\"workspace\":{\"name\":\"demo\",\"state\":\"running\"}}\n")
	default:
		s.t.Errorf("unexpected request %s", key)
		http.NotFound(w, r)
	}
}

// requests returns the requests s has served.
func (s *applyStub) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.served...)
}

// newApplyStub serves s on a new socket and returns a getenv naming it, with
// TOKEN set so writeSecretsSpec's secrets resolve.
func newApplyStub(t *testing.T, s *applyStub) func(string) string {
	t.Helper()
	s.t = t
	return envWith(stubServer(t, s), map[string]string{"TOKEN": "t"})
}

// runApply runs hvm apply -f on dir's hvm.yaml with args under cctx and
// returns the exit status, stdout and stderr.
func runApply(cctx context.Context, env func(string) string, dir string, args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(cctx, append([]string{"apply", "-f", filepath.Join(dir, "hvm.yaml")}, args...), &out, &errb, env)
	return code, out.String(), errb.String()
}

// strippedSecrets returns resolvedSecrets without their values, as the plan
// request carries them.
func strippedSecrets() []api.Secret {
	list := resolvedSecrets()
	for i := range list {
		list[i].Value = nil
	}
	return list
}

func TestApplyDryRunPrintsPlan(t *testing.T) {
	dir := writeSecretsSpec(t)
	for _, tc := range []struct {
		steps []api.PlanStep
		want  string
	}{
		{[]api.PlanStep{
			{Op: "stop", Reason: "workspace is running"},
			{Op: "rebuild", Reason: "build context changed"},
			{Op: "secrets", Reason: "2 declared"},
			{Op: "start"},
		}, "plan for demo:\n  stop: workspace is running\n  rebuild: build context changed\n  secrets: 2 declared\n  start\n"},
		// A change to env and workdir on a workspace whose on_data_create
		// is pending.
		{[]api.PlanStep{
			{Op: "stop", Reason: "on_data_create pending"},
			{Op: "resize", Reason: "env, workdir"},
			{Op: "start"},
		}, "plan for demo:\n  stop: on_data_create pending\n  resize: env, workdir\n  start\n"},
		// A YAML that dropped its secrets while two are stored.
		{[]api.PlanStep{
			{Op: "secrets", Reason: "none declared, 2 stored"},
			{Op: "start"},
		}, "plan for demo:\n  secrets: none declared, 2 stored\n  start\n"},
	} {
		s := &applyStub{plan: api.Plan{Steps: tc.steps}}
		code, out, errb := runApply(ctx, newApplyStub(t, s), dir, "--dry-run")
		require.Equal(t, 0, code, errb)
		assert.Equal(t, tc.want, out)
		assert.Empty(t, errb)
		assert.Equal(t, []string{planReq}, s.requests())
	}
}

func TestApplyDryRunNoChanges(t *testing.T) {
	dir := writeSecretsSpec(t)
	for _, tc := range []struct {
		steps []api.PlanStep
		want  string
	}{
		{[]api.PlanStep{{Op: "start"}}, "no changes for demo\n  start\n"},
		{nil, "no changes for demo\n"},
	} {
		s := &applyStub{plan: api.Plan{Steps: tc.steps}}
		code, out, errb := runApply(ctx, newApplyStub(t, s), dir, "--dry-run")
		require.Equal(t, 0, code, errb)
		assert.Equal(t, tc.want, out)
		assert.Empty(t, errb)
		assert.Equal(t, []string{planReq}, s.requests())
	}
}

func TestApplyRunsStepsInOrder(t *testing.T) {
	dir := writeSecretsSpec(t)
	s := &applyStub{plan: api.Plan{Steps: []api.PlanStep{
		{Op: "stop", Reason: "workspace is running"},
		{Op: "resize", Reason: "memory_mib 2048 to 3072"},
		{Op: "secrets", Reason: "2 declared"},
		{Op: "start"},
	}}}
	code, out, errb := runApply(ctx, newApplyStub(t, s), dir)
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "plan for demo:\n"+
		"  stop: workspace is running\n"+
		"  resize: memory_mib 2048 to 3072\n"+
		"  secrets: 2 declared\n"+
		"  start\n"+
		"apply: stop\n"+
		"stopped demo\n"+
		"apply: resize\n"+
		"resized demo (1a2b3c4d5e6f)\n"+
		"apply: secrets\n"+
		"secrets of demo updated\n"+
		"apply: start\n"+
		"hvm: on_create 1/1: echo one\n"+
		"one\n"+
		"started demo\n"+
		"applied demo\n", out)
	assert.Empty(t, errb)
	assert.Equal(t, []string{planReq, stopReq, resizeReq, secretsReq, startReq}, s.requests())
	// The resize sends the spec as resize does, never the secrets; the
	// secrets step sends the resolved values.
	require.NotNil(t, s.resize)
	assert.NotContains(t, s.resize, "secrets")
	assert.Equal(t, "demo", s.resize["name"])
	assert.Equal(t, [][]api.Secret{resolvedSecrets()}, s.secrets)
}

func TestApplyCreateStep(t *testing.T) {
	dir := writeSecretsSpec(t)
	s := &applyStub{plan: api.Plan{Steps: []api.PlanStep{
		{Op: "create", Reason: "no such workspace"},
		{Op: "start"},
	}}}
	code, out, errb := runApply(ctx, newApplyStub(t, s), dir)
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "plan for demo:\n"+
		"  create: no such workspace\n"+
		"  start\n"+
		"apply: create\n"+
		"#1 FROM ubuntu:24.04\n"+
		"created demo (1a2b3c4d5e6f)\n"+
		"apply: start\n"+
		"hvm: on_create 1/1: echo one\n"+
		"one\n"+
		"started demo\n"+
		"applied demo\n", out)
	assert.Empty(t, errb)
	assert.Equal(t, []string{planReq, createReq, startReq}, s.requests())
	require.Len(t, s.builds, 1)
	assert.Equal(t, resolvedSecrets(), s.builds[0].spec.Secrets)
	assert.Equal(t, "Dockerfile.hvm", s.builds[0].spec.Dockerfile)
	// Neither hvm.yaml nor the default secrets file is packed.
	assert.ElementsMatch(t, []string{"Dockerfile.hvm", "npmrc"}, s.builds[0].names)
}

func TestApplyRebuildSendsDigestAndDropData(t *testing.T) {
	dir := writeSecretsSpec(t)
	var buf bytes.Buffer
	require.NoError(t, buildctx.Pack(dir, &buf, filepath.Join(dir, "hvm.yaml"), filepath.Join(dir, "hvm.secrets.yaml")))
	digest, err := buildctx.Digest(&buf, "Dockerfile.hvm")
	require.NoError(t, err)

	s := &applyStub{plan: api.Plan{Steps: []api.PlanStep{{Op: "rebuild", Reason: "build context changed"}}}}
	code, out, errb := runApply(ctx, newApplyStub(t, s), dir)
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "plan for demo:\n  rebuild: build context changed\napply: rebuild\n#1 FROM ubuntu:24.04\nrebuilt demo (1a2b3c4d5e6f)\napplied demo\n", out)
	assert.Equal(t, []string{planReq, rebuildReq}, s.requests())
	assert.Equal(t, digest, s.planReq.ContextDigest)
	assert.Equal(t, "demo", s.planReq.Spec.Name)
	assert.Equal(t, "Dockerfile.hvm", s.planReq.Spec.Dockerfile)
	assert.Equal(t, strippedSecrets(), s.planReq.Spec.Secrets)
	assert.False(t, s.planReq.DropData)
	require.Len(t, s.builds, 1)
	assert.Empty(t, s.builds[0].dropData)
	assert.Equal(t, resolvedSecrets(), s.builds[0].spec.Secrets)

	s = &applyStub{plan: api.Plan{
		Steps:     []api.PlanStep{{Op: "rebuild", Reason: "data disk dropped; /home will be lost"}},
		DropsData: "/home",
	}}
	code, out, errb = runApply(ctx, newApplyStub(t, s), dir, "--drop-data")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "plan for demo:\n  rebuild: data disk dropped; /home will be lost\napply: rebuild\n#1 FROM ubuntu:24.04\nrebuilt demo (1a2b3c4d5e6f)\napplied demo\n", out)
	assert.Equal(t, []string{planReq, rebuildReq}, s.requests())
	assert.True(t, s.planReq.DropData)
	require.Len(t, s.builds, 1)
	assert.Equal(t, "true", s.builds[0].dropData)
}

// An edit of hvm.yaml leaves the plan request's digest alone, since the
// spec file is never packed; an edit of the Dockerfile changes it.
func TestApplyDigestIgnoresSpecFile(t *testing.T) {
	dir := writeSecretsSpec(t)
	digest := func() string {
		t.Helper()
		s := &applyStub{}
		code, _, errb := runApply(ctx, newApplyStub(t, s), dir, "--dry-run")
		require.Equal(t, 0, code, errb)
		require.Regexp(t, "^sha256:[0-9a-f]{64}$", s.planReq.ContextDigest)
		return s.planReq.ContextDigest
	}
	appendTo := func(name, text string) {
		t.Helper()
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_APPEND|os.O_WRONLY, 0)
		require.NoError(t, err)
		_, err = f.WriteString(text)
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}
	before := digest()
	appendTo("hvm.yaml", "resources:\n  memory_mib: 3072\n")
	assert.Equal(t, before, digest())
	appendTo("Dockerfile.hvm", "# a comment\n")
	assert.NotEqual(t, before, digest())
}

func TestApplyRefusesDropWithoutFlag(t *testing.T) {
	dir := writeSecretsSpec(t)
	plan := api.Plan{
		Steps:     []api.PlanStep{{Op: "rebuild", Reason: "data disk dropped; /home will be lost"}},
		DropsData: "/home",
	}
	const printed = "plan for demo:\n  rebuild: data disk dropped; /home will be lost\n"

	s := &applyStub{plan: plan}
	code, out, errb := runApply(ctx, newApplyStub(t, s), dir)
	assert.Equal(t, 1, code)
	assert.Equal(t, printed, out)
	assert.Equal(t, "hvm: data disk would be dropped; run with --drop-data to lose /home\n", errb)
	assert.Equal(t, []string{planReq}, s.requests())

	s = &applyStub{plan: plan}
	code, out, errb = runApply(ctx, newApplyStub(t, s), dir, "--dry-run")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, printed, out)
	assert.Empty(t, errb)
	assert.Equal(t, []string{planReq}, s.requests())

	s = &applyStub{plan: plan}
	code, out, errb = runApply(ctx, newApplyStub(t, s), dir, "--drop-data", "--dry-run")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, printed, out)
	assert.Empty(t, errb)
	assert.Equal(t, []string{planReq}, s.requests())
	assert.True(t, s.planReq.DropData)
}

func TestApplyStopsAtFailedStep(t *testing.T) {
	dir := writeSecretsSpec(t)
	const stopped = "hvm: apply stopped at %s; run hvm apply again to continue\n"

	t.Run("resize refused", func(t *testing.T) {
		s := &applyStub{
			plan: api.Plan{Steps: []api.PlanStep{
				{Op: "stop", Reason: "workspace is running"},
				{Op: "resize", Reason: "data size_gib 10 to 5"},
				{Op: "start"},
			}},
			override: map[string]http.HandlerFunc{resizeReq: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(api.ErrorResponse{Error: "data disk is 10 GiB; 5 GiB would shrink it"})
			}},
		}
		code, out, errb := runApply(ctx, newApplyStub(t, s), dir)
		assert.Equal(t, 1, code)
		assert.Contains(t, out, "apply: resize\n")
		assert.NotContains(t, out, "apply: start")
		assert.Equal(t, "hvm: data disk is 10 GiB; 5 GiB would shrink it\n"+fmt.Sprintf(stopped, "resize"), errb)
		assert.Equal(t, []string{planReq, stopReq, resizeReq}, s.requests())
	})

	t.Run("start hook fails", func(t *testing.T) {
		s := &applyStub{
			plan: api.Plan{Steps: []api.PlanStep{{Op: "start"}}},
			override: map[string]http.HandlerFunc{startReq: func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, "{\"log\":\"hvm: on_create 1/1: false\"}\n{\"error\":\"on_create 1/1 failed: exit status 1; workspace is running\"}\n")
			}},
		}
		code, out, errb := runApply(ctx, newApplyStub(t, s), dir)
		assert.Equal(t, 1, code)
		assert.Equal(t, "no changes for demo\n  start\napply: start\nhvm: on_create 1/1: false\n", out)
		assert.Equal(t, "hvm: on_create 1/1 failed: exit status 1; workspace is running\n"+fmt.Sprintf(stopped, "start"), errb)
	})

	t.Run("start connection cut", func(t *testing.T) {
		s := &applyStub{
			plan: api.Plan{Steps: []api.PlanStep{{Op: "start"}}},
			override: map[string]http.HandlerFunc{startReq: func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, "{\"log\":\"hvm: on_create 1/1: sleep 600\"}\n")
				w.(http.Flusher).Flush()
				conn, _, err := w.(http.Hijacker).Hijack()
				if assert.NoError(t, err) {
					conn.Close()
				}
			}},
		}
		code, out, errb := runApply(ctx, newApplyStub(t, s), dir)
		assert.Equal(t, 125, code)
		assert.Equal(t, "no changes for demo\n  start\napply: start\nhvm: on_create 1/1: sleep 600\n", out)
		assert.Equal(t, "hvm: start: read stream: unexpected EOF\n"+fmt.Sprintf(stopped, "start"), errb)
	})

	t.Run("stop connection cut before an answer", func(t *testing.T) {
		s := &applyStub{
			plan: api.Plan{Steps: []api.PlanStep{{Op: "stop", Reason: "workspace is running"}, {Op: "start"}}},
			override: map[string]http.HandlerFunc{stopReq: func(w http.ResponseWriter, r *http.Request) {
				conn, _, err := w.(http.Hijacker).Hijack()
				if assert.NoError(t, err) {
					conn.Close()
				}
			}},
		}
		code, out, errb := runApply(ctx, newApplyStub(t, s), dir)
		assert.Equal(t, 125, code)
		assert.Equal(t, "plan for demo:\n  stop: workspace is running\n  start\napply: stop\n", out)
		assert.Equal(t, "hvm: Post \"http://hvmd/v1/workspaces/demo/stop\": EOF\n"+fmt.Sprintf(stopped, "stop"), errb)
		assert.Equal(t, []string{planReq, stopReq}, s.requests())
	})

	t.Run("interrupted during start", func(t *testing.T) {
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		s := &applyStub{
			plan: api.Plan{Steps: []api.PlanStep{{Op: "start"}}},
			override: map[string]http.HandlerFunc{startReq: func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, "{\"log\":\"hvm: on_create 1/1: sleep 600\"}\n")
				w.(http.Flusher).Flush()
				cancel()
				<-r.Context().Done()
			}},
		}
		code, out, errb := runApply(cctx, newApplyStub(t, s), dir)
		assert.Equal(t, 130, code)
		assert.Contains(t, out, "apply: start\n")
		assert.NotContains(t, out, "applied demo")
		assert.Empty(t, errb)
		assert.Equal(t, []string{planReq, startReq}, s.requests())
	})
}

func TestApplyNoStart(t *testing.T) {
	dir := writeSecretsSpec(t)
	s := &applyStub{plan: api.Plan{Steps: []api.PlanStep{{Op: "secrets", Reason: "2 declared"}}}}
	code, out, errb := runApply(ctx, newApplyStub(t, s), dir, "--no-start")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "plan for demo:\n  secrets: 2 declared\napply: secrets\nsecrets of demo updated\napplied demo\n", out)
	assert.Empty(t, errb)
	assert.True(t, s.planReq.NoStart)
	assert.Equal(t, []string{planReq, secretsReq}, s.requests())
}

func TestApplySecretsUnchanged(t *testing.T) {
	dir := writeSecretsSpec(t)
	s := &applyStub{plan: api.Plan{Steps: []api.PlanStep{{Op: "secrets", Reason: "2 declared"}}}, unchanged: true}
	code, out, errb := runApply(ctx, newApplyStub(t, s), dir)
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "plan for demo:\n  secrets: 2 declared\napply: secrets\nsecrets of demo unchanged\napplied demo\n", out)
	assert.Empty(t, errb)
}

// A secrets step planned for a YAML that declares none sends an empty list,
// which clears the stored rows.
func TestApplyClearsDroppedSecrets(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "hvm.yaml"), []byte("name: demo\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Dockerfile.hvm"), []byte("FROM ubuntu:24.04\n"), 0o644))
	s := &applyStub{plan: api.Plan{Steps: []api.PlanStep{{Op: "secrets", Reason: "none declared, 2 stored"}}}}
	code, out, errb := runApply(ctx, newApplyStub(t, s), dir)
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "plan for demo:\n  secrets: none declared, 2 stored\napply: secrets\nsecrets of demo updated\napplied demo\n", out)
	assert.Empty(t, errb)
	assert.Empty(t, s.planReq.Spec.Secrets)
	assert.Equal(t, []string{planReq, secretsReq}, s.requests())
	require.Len(t, s.secrets, 1)
	assert.Empty(t, s.secrets[0])
}

// An op this CLI does not know stops apply before any step runs.
func TestApplyUnknownStep(t *testing.T) {
	dir := writeSecretsSpec(t)
	s := &applyStub{plan: api.Plan{Steps: []api.PlanStep{{Op: "stop", Reason: "workspace is running"}, {Op: "reboot"}}}}
	code, out, errb := runApply(ctx, newApplyStub(t, s), dir)
	assert.Equal(t, 1, code)
	assert.Equal(t, "plan for demo:\n  stop: workspace is running\n  reboot\n", out)
	assert.Equal(t, "hvm: unknown plan step: reboot\n", errb)
	assert.Equal(t, []string{planReq}, s.requests())
}

// A required secret that does not resolve fails before any request.
func TestApplyUnresolvedSecretSendsNothing(t *testing.T) {
	dir := writeSecretsSpec(t)
	s := &applyStub{t: t, plan: api.Plan{Steps: []api.PlanStep{{Op: "start"}}}}
	code, out, errb := runApply(ctx, envWith(stubServer(t, s), nil), dir)
	assert.Equal(t, 1, code)
	assert.Empty(t, out)
	assert.Equal(t, "hvm: secret TOKEN: variable TOKEN is not set\n", errb)
	assert.Empty(t, s.requests())
}

func TestApplyUsage(t *testing.T) {
	dir := writeSecretsSpec(t)
	s := &applyStub{}
	code, out, errb := runApply(ctx, newApplyStub(t, s), dir, "--dry-run", "x")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, usage)
	assert.Empty(t, out)
	assert.Empty(t, s.requests())
}

// writeBuildSecretsSpec returns writeSecretsSpec's workspace with
// GITHUB_TOKEN and an optional MISSING declared and dockerfile as its
// Dockerfile.hvm.
func writeBuildSecretsSpec(t *testing.T, dockerfile string) string {
	t.Helper()
	dir := writeSecretsSpec(t)
	f, err := os.OpenFile(filepath.Join(dir, "hvm.yaml"), os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString("  - name: GITHUB_TOKEN\n  - name: MISSING\n    optional: true\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Dockerfile.hvm"), []byte(dockerfile), 0o644))
	return dir
}

// buildSecretsDigest runs hvm apply --dry-run on dir with TOKEN=t and
// GITHUB_TOKEN=x and returns the build-secrets digest the plan request
// carried.
func buildSecretsDigest(t *testing.T, dir string) string {
	t.Helper()
	s := &applyStub{t: t}
	env := envWith(stubServer(t, s), map[string]string{"TOKEN": "t", "GITHUB_TOKEN": "x"})
	code, _, errb := runApply(ctx, env, dir, "--dry-run")
	require.Equal(t, 0, code, errb)
	require.Equal(t, []string{planReq}, s.requests())
	return s.planReq.BuildSecretsDigest
}

// The plan request carries the digest of the values of the secrets the
// Dockerfile mounts, and none when it mounts none.
func TestApplySendsBuildSecretsDigest(t *testing.T) {
	dir := writeBuildSecretsSpec(t, "FROM ubuntu:24.04\nRUN --mount=type=secret,id=GITHUB_TOKEN true\n")
	want := image.SecretsDigest([]string{"GITHUB_TOKEN"}, map[string][]byte{"GITHUB_TOKEN": []byte("x")})
	require.NotEmpty(t, want)
	assert.Equal(t, want, buildSecretsDigest(t, dir))

	// An ssh mount's id is covered as a secret mount's is.
	dir = writeBuildSecretsSpec(t, "FROM ubuntu:24.04\nRUN --mount=type=ssh,id=TOKEN ssh-add -l\n")
	want = image.SecretsDigest([]string{"TOKEN"}, map[string][]byte{"TOKEN": []byte("t")})
	require.NotEmpty(t, want)
	assert.Equal(t, want, buildSecretsDigest(t, dir))

	dir = writeSecretsSpec(t)
	s := &applyStub{}
	code, _, errb := runApply(ctx, newApplyStub(t, s), dir, "--dry-run")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "", s.planReq.BuildSecretsDigest)
}

// An optional secret the Dockerfile mounts that does not resolve is left
// out of the digest, which is then the one without its mount.
func TestApplySkippedOptionalSecretIsNoChange(t *testing.T) {
	with := writeBuildSecretsSpec(t, "FROM ubuntu:24.04\n"+
		"RUN --mount=type=secret,id=GITHUB_TOKEN --mount=type=secret,id=MISSING true\n")
	without := writeBuildSecretsSpec(t, "FROM ubuntu:24.04\nRUN --mount=type=secret,id=GITHUB_TOKEN true\n")
	want := image.SecretsDigest([]string{"GITHUB_TOKEN"}, map[string][]byte{"GITHUB_TOKEN": []byte("x")})
	assert.Equal(t, want, buildSecretsDigest(t, with))
	assert.Equal(t, want, buildSecretsDigest(t, without))
}

func TestApplyPrintsBuildSecretReason(t *testing.T) {
	dir := writeSecretsSpec(t)
	s := &applyStub{plan: api.Plan{Steps: []api.PlanStep{
		{Op: "stop", Reason: "workspace is running"},
		{Op: "rebuild", Reason: "build secret changed"},
		{Op: "start"},
	}}}
	code, out, errb := runApply(ctx, newApplyStub(t, s), dir, "--dry-run")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "plan for demo:\n  stop: workspace is running\n  rebuild: build secret changed\n  start\n", out)
	assert.Equal(t, []string{planReq}, s.requests())
}

// A Dockerfile buildSpec resolves but apply cannot read, here a directory,
// fails before any request.
func TestApplyUnreadableDockerfile(t *testing.T) {
	dir := writeSecretsSpec(t)
	require.NoError(t, os.Remove(filepath.Join(dir, "Dockerfile.hvm")))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "Dockerfile.hvm"), 0o755))
	s := &applyStub{plan: api.Plan{Steps: []api.PlanStep{{Op: "start"}}}}
	code, out, errb := runApply(ctx, newApplyStub(t, s), dir)
	assert.Equal(t, 1, code)
	assert.Empty(t, out)
	assert.Regexp(t, "^hvm: build.dockerfile: ", errb)
	assert.Empty(t, s.requests())
}

// TestApplyInterruptAfterLostStreamExits130 is Ctrl-C on apply through a
// context: the interrupt reaches ssh too, which may exit, ending the start
// step's stream, before hvm's own signal handling cancels ctx. The
// interrupt still wins over the lost connection's 125.
func TestApplyInterruptAfterLostStreamExits130(t *testing.T) {
	dir := writeSecretsSpec(t)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s := &applyStub{
		t:    t,
		plan: api.Plan{Steps: []api.PlanStep{{Op: "start"}}},
		override: map[string]http.HandlerFunc{startReq: func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "{\"log\":\"hvm: on_create 1/1: sleep 600\"}\n")
			w.(http.Flusher).Flush()
			conn, _, err := w.(http.Hijacker).Hijack()
			if assert.NoError(t, err) {
				conn.Close()
			}
			time.AfterFunc(50*time.Millisecond, cancel)
		}},
	}
	fakeSSH(t, "relay", stubServer(t, s))
	getenv, path := remoteEnv(t, nil)
	writeContexts(t, path, "box")
	env := func(k string) string {
		if k == "TOKEN" {
			return "t"
		}
		return getenv(k)
	}

	code, out, errb := runApply(cctx, env, dir)
	assert.Equal(t, 130, code)
	assert.Equal(t, "no changes for demo\n  start\napply: start\nhvm: on_create 1/1: sleep 600\n", out)
	assert.Empty(t, errb)
	assert.Equal(t, []string{planReq, startReq}, s.requests())
}

// A build-only secret rides only in the build: the plan request and the
// secrets step leave it out, while a flagged runtime key keeps its flag in
// both, and the create step's body carries all three.
func TestApplyLeavesBuildOnlyOut(t *testing.T) {
	key, _ := sshkeytest.Ed25519(t)
	dir := writeCheckSpec(t, "  - name: TOKEN\n"+
		"  - name: work_key\n    ssh_key: true\n    file: work_key\n"+
		"  - name: K\n    build_only: true\n    file: k\n")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "work_key"), key, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "k"), []byte("build"), 0o600))
	s := &applyStub{plan: api.Plan{Steps: []api.PlanStep{{Op: "create"}, {Op: "secrets", Reason: "2 declared"}}}}
	code, _, errb := runApply(ctx, newApplyStub(t, s), dir, "--no-start")
	require.Equal(t, 0, code, errb)

	assert.Equal(t, []api.Secret{{Name: "TOKEN"}, {Name: "work_key", SSHKey: true}}, s.planReq.Spec.Secrets)
	runtime := []api.Secret{
		{Name: "TOKEN", Value: []byte("t")},
		{Name: "work_key", SSHKey: true, Value: key},
	}
	assert.Equal(t, [][]api.Secret{runtime}, s.secrets)
	require.Len(t, s.builds, 1)
	assert.Equal(t, append(runtime, api.Secret{Name: "K", BuildOnly: true, Value: []byte("build")}), s.builds[0].spec.Secrets)
}
