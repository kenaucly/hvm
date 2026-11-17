package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kenaucly/hvm/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var ctx = context.Background()

// stub starts an http.Server on a Unix socket under t.TempDir() with h and
// returns New(socket).
func stub(t *testing.T, h http.Handler) *Client {
	t.Helper()
	return New(serve(t, h))
}

// serve starts an http.Server on a Unix socket under t.TempDir() with h and
// returns the socket's path.
func serve(t *testing.T, h http.Handler) string {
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

func TestVersionAndOwnerQuery(t *testing.T) {
	mux := http.NewServeMux()
	var gotOwner string
	var listHasOwner bool
	mux.HandleFunc("GET /v1/version", func(w http.ResponseWriter, r *http.Request) {
		listHasOwner = r.URL.Query().Has("owner")
		json.NewEncoder(w).Encode(api.VersionInfo{HVMD: "dev"})
	})
	mux.HandleFunc("GET /v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		gotOwner = r.URL.Query().Get("owner")
		w.Write([]byte("[]"))
	})
	c := stub(t, mux)
	v, err := c.Version(ctx)
	require.NoError(t, err)
	assert.Equal(t, "dev", v.HVMD)
	assert.False(t, listHasOwner, "no owner query without Owner")
	c.Owner = "1000"
	l, err := c.List(ctx)
	require.NoError(t, err)
	assert.Empty(t, l)
	assert.Equal(t, "1000", gotOwner)
}

func TestNewDialerCountsDials(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/version", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(api.VersionInfo{HVMD: "dev"})
	})
	path := serve(t, mux)
	var dials atomic.Int64
	c := NewDialer(func(ctx context.Context) (net.Conn, error) {
		dials.Add(1)
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	})
	defer c.Close()
	for range 2 {
		v, err := c.Version(ctx)
		require.NoError(t, err)
		assert.Equal(t, "dev", v.HVMD)
	}
	assert.Equal(t, int64(1), dials.Load(), "the second call reuses the connection")
	c.Close()
	_, err := c.Version(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(2), dials.Load(), "Close dropped the idle connection")
}

func TestGetEscapesName(t *testing.T) {
	mux := http.NewServeMux()
	var gotPath string
	mux.HandleFunc("GET /v1/workspaces/{name}", func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		json.NewEncoder(w).Encode(api.Workspace{Name: r.PathValue("name")})
	})
	w, err := stub(t, mux).Get(ctx, "a/b c")
	require.NoError(t, err)
	assert.Equal(t, "/v1/workspaces/a%2Fb%20c", gotPath)
	assert.Equal(t, "a/b c", w.Name)
}

func TestInspectAsksForMemory(t *testing.T) {
	mux := http.NewServeMux()
	var queries []string
	mux.HandleFunc("GET /v1/workspaces/{name}", func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		io.WriteString(w, `{"name":"demo","memory":{"host_mib":5,"balloon":false}}`)
	})
	c := stub(t, mux)
	w, err := c.Inspect(ctx, "demo")
	require.NoError(t, err)
	assert.Equal(t, &api.Memory{HostMiB: 5}, w.Memory)
	_, err = c.Get(ctx, "demo")
	require.NoError(t, err)
	c.Owner = "1000"
	_, err = c.Inspect(ctx, "demo")
	require.NoError(t, err)
	assert.Equal(t, []string{"memory=1", "", "memory=1&owner=1000"}, queries)
}

func TestGetDecodesHooks(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/workspaces/demo", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"name":"demo","hooks":{"on_create":["make deps"],"on_start":["make serve"]},"create_pending":true}`)
	})
	w, err := stub(t, mux).Get(ctx, "demo")
	require.NoError(t, err)
	assert.Equal(t, api.Hooks{OnCreate: []string{"make deps"}, OnStart: []string{"make serve"}}, w.Hooks)
	assert.True(t, w.CreatePending)
}

func TestSuspendPostsAndDecodes(t *testing.T) {
	mux := http.NewServeMux()
	var gotName, gotOwner string
	mux.HandleFunc("POST /v1/workspaces/{name}/suspend", func(w http.ResponseWriter, r *http.Request) {
		gotName = r.PathValue("name")
		gotOwner = r.URL.Query().Get("owner")
		json.NewEncoder(w).Encode(api.Workspace{Name: gotName, State: "suspended"})
	})
	c := stub(t, mux)
	c.Owner = "1000"
	w, err := c.Suspend(ctx, "demo")
	require.NoError(t, err)
	assert.Equal(t, api.Workspace{Name: "demo", State: "suspended"}, w)
	assert.Equal(t, "demo", gotName)
	assert.Equal(t, "1000", gotOwner)
}

func TestReclaimPostsAndDecodes(t *testing.T) {
	mux := http.NewServeMux()
	var gotName, gotOwner string
	mux.HandleFunc("POST /v1/workspaces/{name}/reclaim", func(w http.ResponseWriter, r *http.Request) {
		gotName = r.PathValue("name")
		gotOwner = r.URL.Query().Get("owner")
		io.WriteString(w, `{"name":"demo","freed_mib":2174,"reclaimed":true}`)
	})
	c := stub(t, mux)
	c.Owner = "1000"
	got, err := c.Reclaim(ctx, "demo")
	require.NoError(t, err)
	assert.Equal(t, api.Reclaim{Name: "demo", FreedMiB: 2174, Reclaimed: true}, got)
	assert.Equal(t, "demo", gotName)
	assert.Equal(t, "1000", gotOwner)
}

func TestStartStreams(t *testing.T) {
	mux := http.NewServeMux()
	var gotOwner string
	mux.HandleFunc("POST /v1/workspaces/demo/start", func(w http.ResponseWriter, r *http.Request) {
		gotOwner = r.URL.Query().Get("owner")
		w.Header().Set("Content-Type", "application/x-ndjson")
		io.WriteString(w, "{\"log\":\"hvm: on_create 1/1: true\"}\n{\"log\":\"done\"}\n{\"workspace\":{\"name\":\"demo\",\"state\":\"running\"}}\n")
	})
	c := stub(t, mux)
	c.Owner = "1000"
	var log bytes.Buffer
	w, err := c.Start(ctx, "demo", &log)
	require.NoError(t, err)
	assert.Equal(t, api.Workspace{Name: "demo", State: "running"}, w)
	assert.Equal(t, "hvm: on_create 1/1: true\ndone\n", log.String())
	assert.Equal(t, "1000", gotOwner)
}

func TestStartErrorLine(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/demo/start", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		io.WriteString(w, "{\"log\":\"hvm: on_create 1/1: false\"}\n{\"error\":\"on_create 1/1 failed: exit status 1; workspace is running\"}\n")
	})
	var log bytes.Buffer
	w, err := stub(t, mux).Start(ctx, "demo", &log)
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, 200, e.Status)
	assert.EqualError(t, err, "on_create 1/1 failed: exit status 1; workspace is running")
	assert.Equal(t, "hvm: on_create 1/1: false\n", log.String())
	assert.Equal(t, api.Workspace{}, w)
}

func TestStartRejectedBeforeBody(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/{name}/start", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(409)
		json.NewEncoder(w).Encode(api.ErrorResponse{Error: "wrong workspace state: workspace is running"})
	})
	var log bytes.Buffer
	_, err := stub(t, mux).Start(ctx, "demo", &log)
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, 409, e.Status)
	assert.EqualError(t, err, "wrong workspace state: workspace is running")
	assert.Empty(t, log.String())
}

func TestStartStreamWithoutResult(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/demo/start", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		io.WriteString(w, "{\"log\":\"x\"}\n")
	})
	var log bytes.Buffer
	_, err := stub(t, mux).Start(ctx, "demo", &log)
	assert.EqualError(t, err, "start: stream ended without a result")
	assert.Equal(t, "x\n", log.String())
}

func TestSuspendErrorResponse(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/{name}/suspend", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(409)
		json.NewEncoder(w).Encode(api.ErrorResponse{Error: "wrong workspace state: workspace is stopped"})
	})
	w, err := stub(t, mux).Suspend(ctx, "demo")
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, 409, e.Status)
	assert.EqualError(t, err, "wrong workspace state: workspace is stopped")
	assert.Equal(t, api.Workspace{}, w)
}

func TestErrorResponseNotJSON(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/workspaces/{name}", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream exploded", http.StatusBadGateway)
	})
	_, err := stub(t, mux).Get(ctx, "demo")
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, 502, e.Status)
	assert.EqualError(t, err, "Bad Gateway")
}

// testBuildStreams checks that call, a create or rebuild of demo, sends the
// request route matches as a "spec" and a "context" part and reads the
// stream of build output that ends with the workspace.
func testBuildStreams(t *testing.T, route string, call func(c *Client, buildCtx io.Reader, log io.Writer) (api.Workspace, error)) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
		mr, err := r.MultipartReader()
		require.NoError(t, err)
		p, _ := mr.NextPart()
		assert.Equal(t, "spec", p.FormName())
		assert.Equal(t, "application/json", p.Header.Get("Content-Type"))
		var cs api.CreateSpec
		require.NoError(t, json.NewDecoder(p).Decode(&cs))
		assert.Equal(t, "demo", cs.Name)
		p, _ = mr.NextPart()
		assert.Equal(t, "context", p.FormName())
		assert.Equal(t, "application/x-tar", p.Header.Get("Content-Type"))
		b, _ := io.ReadAll(p)
		assert.Equal(t, "TAR", string(b))
		_, err = mr.NextPart()
		assert.ErrorIs(t, err, io.EOF)
		w.Header().Set("Content-Type", "application/x-ndjson")
		io.WriteString(w, "{\"log\":\"step 1\"}\n{\"log\":\"step 2\"}\n{\"workspace\":{\"name\":\"demo\",\"id\":\"1a2b3c4d5e6f\"}}\n")
	})
	var log bytes.Buffer
	w, err := call(stub(t, mux), strings.NewReader("TAR"), &log)
	require.NoError(t, err)
	assert.Equal(t, "1a2b3c4d5e6f", w.ID)
	assert.Equal(t, "step 1\nstep 2\n", log.String())
}

func TestCreateStreams(t *testing.T) {
	testBuildStreams(t, "POST /v1/workspaces", func(c *Client, buildCtx io.Reader, log io.Writer) (api.Workspace, error) {
		return c.Create(ctx, api.CreateSpec{Name: "demo"}, buildCtx, log)
	})
}

func TestRebuildStreams(t *testing.T) {
	testBuildStreams(t, "POST /v1/workspaces/demo/rebuild", func(c *Client, buildCtx io.Reader, log io.Writer) (api.Workspace, error) {
		return c.Rebuild(ctx, "demo", api.CreateSpec{Name: "demo"}, buildCtx, log, false)
	})
}

func TestRebuildErrorLine(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/demo/rebuild", func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/x-ndjson")
		io.WriteString(w, "{\"log\":\"x\"}\n{\"error\":\"build user image: exit status 1\"}\n")
	})
	var log bytes.Buffer
	_, err := stub(t, mux).Rebuild(ctx, "demo", api.CreateSpec{Name: "demo"}, strings.NewReader("TAR"), &log, false)
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, 200, e.Status)
	assert.EqualError(t, err, "build user image: exit status 1")
	assert.Equal(t, "x\n", log.String())
}

func TestResizePostsJSON(t *testing.T) {
	mux := http.NewServeMux()
	var gotOwner string
	mux.HandleFunc("POST /v1/workspaces/demo/resize", func(w http.ResponseWriter, r *http.Request) {
		gotOwner = r.URL.Query().Get("owner")
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		var cs api.CreateSpec
		require.NoError(t, json.NewDecoder(r.Body).Decode(&cs))
		assert.Equal(t, "demo", cs.Name)
		require.NotNil(t, cs.Data)
		assert.Equal(t, 40, *cs.Data.SizeGiB)
		json.NewEncoder(w).Encode(api.Workspace{Name: "demo", ID: "1a2b3c4d5e6f", DataGiB: 40})
	})
	c := stub(t, mux)
	c.Owner = "1000"
	w, err := c.Resize(ctx, "demo", api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/data", SizeGiB: api.Int(40)}})
	require.NoError(t, err)
	assert.Equal(t, api.Workspace{Name: "demo", ID: "1a2b3c4d5e6f", DataGiB: 40}, w)
	assert.Equal(t, "1000", gotOwner)
}

func TestResizeError(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/demo/resize", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		json.NewEncoder(w).Encode(api.ErrorResponse{Error: "invalid request: data disk is 20 GiB; 10 GiB would shrink it"})
	})
	_, err := stub(t, mux).Resize(ctx, "demo", api.CreateSpec{Name: "demo"})
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, 400, e.Status)
	assert.EqualError(t, err, "invalid request: data disk is 20 GiB; 10 GiB would shrink it")
}

func TestSetSecretsPutsJSON(t *testing.T) {
	mux := http.NewServeMux()
	var gotOwner string
	mux.HandleFunc("PUT /v1/workspaces/demo/secrets", func(w http.ResponseWriter, r *http.Request) {
		gotOwner = r.URL.Query().Get("owner")
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		assert.JSONEq(t, `{"secrets":[{"name":"TOKEN","export":true,"value":"dA=="}]}`, string(body))
		w.Header().Set("Content-Type", "application/x-ndjson")
		json.NewEncoder(w).Encode(api.CreateEvent{Workspace: &api.Workspace{Name: "demo", State: "running", Secrets: []api.SecretInfo{{Name: "TOKEN", Export: true}}}})
	})
	c := stub(t, mux)
	c.Owner = "1000"
	var log bytes.Buffer
	w, _, err := c.SetSecrets(ctx, "demo", []api.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}, &log)
	require.NoError(t, err)
	assert.Equal(t, api.Workspace{Name: "demo", State: "running", Secrets: []api.SecretInfo{{Name: "TOKEN", Export: true}}}, w)
	assert.Equal(t, "1000", gotOwner)
	assert.Empty(t, log.String())
}

func TestSetSecretsStreams(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /v1/workspaces/demo/secrets", func(w http.ResponseWriter, r *http.Request) {
		var req api.SecretsRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, api.SecretsRequest{Secrets: []api.Secret{{Name: "KEY", Path: "~/.ssh/id_ed25519", Mode: "0600", Value: []byte("k")}}}, req)
		w.Header().Set("Content-Type", "application/x-ndjson")
		io.WriteString(w, "{\"log\":\"hvm: on_secrets 1/1: true\"}\n{\"log\":\"done\"}\n{\"workspace\":{\"name\":\"demo\",\"state\":\"running\"}}\n")
	})
	var log bytes.Buffer
	w, _, err := stub(t, mux).SetSecrets(ctx, "demo", []api.Secret{{Name: "KEY", Path: "~/.ssh/id_ed25519", Mode: "0600", Value: []byte("k")}}, &log)
	require.NoError(t, err)
	assert.Equal(t, api.Workspace{Name: "demo", State: "running"}, w)
	assert.Equal(t, "hvm: on_secrets 1/1: true\ndone\n", log.String())
}

func TestSetSecretsErrorLine(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /v1/workspaces/demo/secrets", func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/x-ndjson")
		io.WriteString(w, "{\"log\":\"hvm: on_secrets 1/1: false\"}\n{\"error\":\"on_secrets 1/1 failed: exit status 1; secrets delivered\"}\n")
	})
	var log bytes.Buffer
	_, _, err := stub(t, mux).SetSecrets(ctx, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t")}}, &log)
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, 200, e.Status)
	assert.EqualError(t, err, "on_secrets 1/1 failed: exit status 1; secrets delivered")
	assert.Equal(t, "hvm: on_secrets 1/1: false\n", log.String())
}

func TestSetSecretsError(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /v1/workspaces/demo/secrets", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		json.NewEncoder(w).Encode(api.ErrorResponse{Error: "invalid request: secrets[0].name: PATH is reserved"})
	})
	var log bytes.Buffer
	_, _, err := stub(t, mux).SetSecrets(ctx, "demo", []api.Secret{{Name: "PATH", Value: []byte("x")}}, &log)
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, 400, e.Status)
	assert.EqualError(t, err, "invalid request: secrets[0].name: PATH is reserved")
	assert.Empty(t, log.String())
}

func TestSetSecretsReturnsUnchanged(t *testing.T) {
	for _, tc := range []struct {
		final string
		want  bool
	}{
		{`{"workspace":{"name":"demo","state":"running"},"unchanged":true}`, true},
		{`{"workspace":{"name":"demo","state":"running"}}`, false},
	} {
		mux := http.NewServeMux()
		mux.HandleFunc("PUT /v1/workspaces/demo/secrets", func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/x-ndjson")
			io.WriteString(w, "{\"log\":\"x\"}\n"+tc.final+"\n")
		})
		var log bytes.Buffer
		w, unchanged, err := stub(t, mux).SetSecrets(ctx, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t")}}, &log)
		require.NoError(t, err, tc.final)
		assert.Equal(t, api.Workspace{Name: "demo", State: "running"}, w, tc.final)
		assert.Equal(t, tc.want, unchanged, tc.final)
		assert.Equal(t, "x\n", log.String(), tc.final)
	}
}

func TestPlanPostsRequest(t *testing.T) {
	sent := api.PlanRequest{
		Spec:          api.CreateSpec{Name: "demo", Dockerfile: "Dockerfile"},
		ContextDigest: "sha256:abc",
		DropData:      true,
		NoStart:       true,
	}
	mux := http.NewServeMux()
	var gotMethod, gotPath, gotOwner string
	var got api.PlanRequest
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		gotOwner = r.URL.Query().Get("owner")
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"steps":[{"op":"start"}],"drops_data":"/home"}`)
	})
	c := stub(t, mux)
	c.Owner = "1000"
	p, err := c.Plan(ctx, "demo", sent)
	require.NoError(t, err)
	assert.Equal(t, http.MethodPost, gotMethod)
	assert.Equal(t, "/v1/workspaces/demo/plan", gotPath)
	assert.Equal(t, "1000", gotOwner)
	assert.Equal(t, sent, got)
	assert.Equal(t, api.Plan{Steps: []api.PlanStep{{Op: "start"}}, DropsData: "/home"}, p)
}

func TestPlanError(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/demo/plan", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(404)
		json.NewEncoder(w).Encode(api.ErrorResponse{Error: "workspace demo not found"})
	})
	_, err := stub(t, mux).Plan(ctx, "demo", api.PlanRequest{Spec: api.CreateSpec{Name: "demo"}})
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, 404, e.Status)
	assert.EqualError(t, err, "workspace demo not found")
}

func TestRebuildSendsDropData(t *testing.T) {
	for _, dropData := range []bool{true, false} {
		mux := http.NewServeMux()
		var gotQuery string
		var hasDropData bool
		mux.HandleFunc("POST /v1/workspaces/demo/rebuild", func(w http.ResponseWriter, r *http.Request) {
			gotQuery = r.URL.RawQuery
			hasDropData = r.URL.Query().Has("drop_data")
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/x-ndjson")
			io.WriteString(w, "{\"workspace\":{\"name\":\"demo\"}}\n")
		})
		var log bytes.Buffer
		w, err := stub(t, mux).Rebuild(ctx, "demo", api.CreateSpec{Name: "demo"}, strings.NewReader("TAR"), &log, dropData)
		require.NoError(t, err)
		assert.Equal(t, "demo", w.Name)
		if dropData {
			assert.Equal(t, "drop_data=true", gotQuery)
		} else {
			assert.False(t, hasDropData, "no drop_data key without dropData")
			assert.Empty(t, gotQuery)
		}
	}
}

func TestCreateErrorLine(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/x-ndjson")
		io.WriteString(w, "{\"log\":\"x\"}\n{\"error\":\"build user image: exit status 1\"}\n")
	})
	var log bytes.Buffer
	_, err := stub(t, mux).Create(ctx, api.CreateSpec{Name: "demo"}, strings.NewReader("TAR"), &log)
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, 200, e.Status)
	assert.EqualError(t, err, "build user image: exit status 1")
	assert.Equal(t, "x\n", log.String())
}

func TestCreateStreamWithoutResult(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/x-ndjson")
		io.WriteString(w, "{\"log\":\"x\"}\n")
	})
	var log bytes.Buffer
	_, err := stub(t, mux).Create(ctx, api.CreateSpec{Name: "demo"}, strings.NewReader("TAR"), &log)
	assert.EqualError(t, err, "create: stream ended without a result")
	assert.Equal(t, "x\n", log.String())
}

// endless is a build context that never ends. It counts its reads.
type endless struct{ reads atomic.Int64 }

func (e *endless) Read(p []byte) (int, error) {
	e.reads.Add(1)
	clear(p)
	return len(p), nil
}

func TestCreateRejectedBeforeBody(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		json.NewEncoder(w).Encode(api.ErrorResponse{Error: "request body too large"})
	})
	c := stub(t, mux)
	buildCtx := &endless{}
	done := make(chan error, 1)
	go func() {
		_, err := c.Create(ctx, api.CreateSpec{Name: "demo"}, buildCtx, io.Discard)
		done <- err
	}()
	select {
	case err := <-done:
		var e *Error
		require.ErrorAs(t, err, &e)
		assert.Equal(t, 413, e.Status)
		assert.EqualError(t, err, "request body too large")
		// The body writer stops reading the build context.
		last := int64(-1)
		assert.Eventually(t, func() bool {
			n := buildCtx.reads.Load()
			stopped := n == last
			last = n
			return stopped
		}, 5*time.Second, 50*time.Millisecond)
	case <-time.After(10 * time.Second):
		t.Fatal("Create did not return after the server rejected the request")
	}
}

func TestCreateContextReadError(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
	})
	boom := errors.New("tar: boom")
	_, err := stub(t, mux).Create(ctx, api.CreateSpec{Name: "demo"}, io.MultiReader(strings.NewReader("TAR"), &failReader{boom}), io.Discard)
	assert.ErrorIs(t, err, boom)
}

type failReader struct{ err error }

func (f *failReader) Read([]byte) (int, error) { return 0, f.err }

func TestStopRemoveLogs(t *testing.T) {
	mux := http.NewServeMux()
	var gotGrace, gotForce, gotFollow string
	var stopHasGrace bool
	mux.HandleFunc("POST /v1/workspaces/{name}/stop", func(w http.ResponseWriter, r *http.Request) {
		gotGrace = r.URL.Query().Get("grace")
		stopHasGrace = r.URL.Query().Has("grace")
		json.NewEncoder(w).Encode(api.Workspace{State: "stopped"})
	})
	mux.HandleFunc("DELETE /v1/workspaces/{name}", func(w http.ResponseWriter, r *http.Request) {
		gotForce = r.URL.Query().Get("force")
		w.WriteHeader(204)
	})
	mux.HandleFunc("GET /v1/workspaces/{name}/logs", func(w http.ResponseWriter, r *http.Request) {
		gotFollow = r.URL.Query().Get("follow")
		io.WriteString(w, "boot\n")
	})
	c := stub(t, mux)
	w, err := c.Stop(ctx, "demo", 3*time.Second)
	require.NoError(t, err)
	assert.Equal(t, "stopped", w.State)
	assert.Equal(t, "3s", gotGrace)
	_, err = c.Stop(ctx, "demo", 0)
	require.NoError(t, err)
	assert.False(t, stopHasGrace, "no grace query for a zero grace")
	require.NoError(t, c.Remove(ctx, "demo", true))
	assert.Equal(t, "1", gotForce)
	require.NoError(t, c.Remove(ctx, "demo", false))
	assert.Equal(t, "", gotForce)
	var buf bytes.Buffer
	require.NoError(t, c.Logs(ctx, "demo", true, &buf))
	assert.Equal(t, "1", gotFollow)
	assert.Equal(t, "boot\n", buf.String())
}

func TestLogsStreams(t *testing.T) {
	mux := http.NewServeMux()
	release := make(chan struct{})
	mux.HandleFunc("GET /v1/workspaces/{name}/logs", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "boot\n")
		w.(http.Flusher).Flush()
		<-release
		io.WriteString(w, "login:\n")
	})
	c := stub(t, mux)
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- c.Logs(ctx, "demo", true, pw); pw.Close() }()
	line := make([]byte, len("boot\n"))
	_, err := io.ReadFull(pr, line)
	require.NoError(t, err)
	assert.Equal(t, "boot\n", string(line), "output arrives before the response ends")
	close(release)
	rest, err := io.ReadAll(pr)
	require.NoError(t, err)
	assert.Equal(t, "login:\n", string(rest))
	require.NoError(t, <-done)
}

func TestLogsError(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/workspaces/{name}/logs", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		json.NewEncoder(w).Encode(api.ErrorResponse{Error: "workspace not found"})
	})
	var buf bytes.Buffer
	err := stub(t, mux).Logs(ctx, "demo", false, &buf)
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, 404, e.Status)
	assert.EqualError(t, err, "workspace not found")
	assert.Empty(t, buf.String())
}

func TestTakeSnapshotPostsAndDecodes(t *testing.T) {
	mux := http.NewServeMux()
	var gotOwner string
	mux.HandleFunc("POST /v1/snapshots", func(w http.ResponseWriter, r *http.Request) {
		gotOwner = r.URL.Query().Get("owner")
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		assert.JSONEq(t, `{"workspace":"demo","label":"clean"}`, string(body))
		json.NewEncoder(w).Encode(api.Snapshot{Label: "clean", Source: "demo", State: "ready", SizeGiB: 13})
	})
	c := stub(t, mux)
	c.Owner = "1000"
	sn, err := c.TakeSnapshot(ctx, "demo", "clean")
	require.NoError(t, err)
	assert.Equal(t, api.Snapshot{Label: "clean", Source: "demo", State: "ready", SizeGiB: 13}, sn)
	assert.Equal(t, "1000", gotOwner)
}

func TestTakeSnapshotError(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/snapshots", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(409)
		json.NewEncoder(w).Encode(api.ErrorResponse{Error: "snapshot already exists: clean"})
	})
	_, err := stub(t, mux).TakeSnapshot(ctx, "demo", "clean")
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, 409, e.Status)
	assert.EqualError(t, err, "snapshot already exists: clean")
}

func TestListSnapshotsDecodes(t *testing.T) {
	mux := http.NewServeMux()
	var gotOwner string
	mux.HandleFunc("GET /v1/snapshots", func(w http.ResponseWriter, r *http.Request) {
		gotOwner = r.URL.Query().Get("owner")
		json.NewEncoder(w).Encode([]api.Snapshot{{Label: "clean", Source: "demo"}, {Label: "next", Source: "demo"}})
	})
	c := stub(t, mux)
	c.Owner = "1000"
	list, err := c.ListSnapshots(ctx)
	require.NoError(t, err)
	assert.Equal(t, []api.Snapshot{{Label: "clean", Source: "demo"}, {Label: "next", Source: "demo"}}, list)
	assert.Equal(t, "1000", gotOwner)
}

func TestRemoveSnapshotDeletes(t *testing.T) {
	mux := http.NewServeMux()
	var gotLabel, gotOwner string
	mux.HandleFunc("DELETE /v1/snapshots/{label}", func(w http.ResponseWriter, r *http.Request) {
		gotLabel = r.PathValue("label")
		gotOwner = r.URL.Query().Get("owner")
		w.WriteHeader(204)
	})
	c := stub(t, mux)
	c.Owner = "1000"
	require.NoError(t, c.RemoveSnapshot(ctx, "clean"))
	assert.Equal(t, "clean", gotLabel)
	assert.Equal(t, "1000", gotOwner)
}

func TestClonePostsAndDecodes(t *testing.T) {
	mux := http.NewServeMux()
	var gotLabel, gotOwner string
	mux.HandleFunc("POST /v1/snapshots/{label}/clone", func(w http.ResponseWriter, r *http.Request) {
		gotLabel = r.PathValue("label")
		gotOwner = r.URL.Query().Get("owner")
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		assert.JSONEq(t, `{"name":"demo2"}`, string(body))
		json.NewEncoder(w).Encode(api.Workspace{Name: "demo2", State: "stopped"})
	})
	c := stub(t, mux)
	c.Owner = "1000"
	w, err := c.Clone(ctx, "clean", "demo2")
	require.NoError(t, err)
	assert.Equal(t, api.Workspace{Name: "demo2", State: "stopped"}, w)
	assert.Equal(t, "clean", gotLabel)
	assert.Equal(t, "1000", gotOwner)
}

func TestRestorePostsAndDecodes(t *testing.T) {
	mux := http.NewServeMux()
	var gotName, gotOwner string
	mux.HandleFunc("POST /v1/workspaces/{name}/restore", func(w http.ResponseWriter, r *http.Request) {
		gotName = r.PathValue("name")
		gotOwner = r.URL.Query().Get("owner")
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		assert.JSONEq(t, `{"label":"clean"}`, string(body))
		json.NewEncoder(w).Encode(api.Workspace{Name: "demo", State: "stopped"})
	})
	c := stub(t, mux)
	c.Owner = "1000"
	w, err := c.Restore(ctx, "demo", "clean")
	require.NoError(t, err)
	assert.Equal(t, api.Workspace{Name: "demo", State: "stopped"}, w)
	assert.Equal(t, "demo", gotName)
	assert.Equal(t, "1000", gotOwner)
}

// A JSON answer that json.Decoder finishes before reading its trailing
// newline, 512 bytes and the newline, is still read to its end, so the
// connection is reused rather than a second one dialed.
func TestDecodedAnswerKeepsTheConnection(t *testing.T) {
	body := `{"hvmd":"` + strings.Repeat("x", 512-len(`{"hvmd":""}`)) + `"}` + "\n"
	require.Len(t, body, 513)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/version", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(body)) })
	mux.HandleFunc("POST /v1/workspaces/demo/resize", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"name":"demo","hvmd":"` + strings.Repeat("x", 512-len(`{"name":"demo","hvmd":""}`)) + `"}` + "\n"))
	})
	path := serve(t, mux)
	var dials atomic.Int64
	c := NewDialer(func(ctx context.Context) (net.Conn, error) {
		dials.Add(1)
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	})
	defer c.Close()
	for range 2 {
		_, err := c.Version(ctx)
		require.NoError(t, err)
		_, err = c.Resize(ctx, "demo", api.CreateSpec{})
		require.NoError(t, err)
	}
	assert.Equal(t, int64(1), dials.Load(), "every call reuses the connection")
}
